package main

// Task 38 (ADR-0028): reading an uploaded file row by row. One row is one
// prediction; columns are named features.<name>, prediction.<name> and,
// optionally, ground_truth.<name>. The file's columns are checked against
// the model version's schemas before any row is sent; each row is then
// checked with validateEvent, the same rules as POST /v1/predictions.
// Messages name columns, never values.

import (
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"os"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/parquet-go/parquet-go"
)

// batchRow is one row: a request ready for validation, or why it is not.
type batchRow struct {
	req  ingestRequest
	errs []fieldError
}

// rowReader reads a checked file. Next returns io.EOF after the last row;
// any other error means the rest of the file cannot be read.
type rowReader interface {
	NumRows() int64
	Next() (batchRow, error)
}

// fileError is a problem with the file as a whole.
type fileError struct {
	code string // batch_upload_jobs.error_code
	errs []fieldError
}

func (e *fileError) Error() string { return e.code }

func unreadable(message string) *fileError {
	return &fileError{code: "unreadable_file", errs: []fieldError{{Field: "file", Message: message}}}
}

type batchColumn struct {
	group string // features, prediction or ground_truth
	name  string
	kind  valueKind // declared type; 0 when the version declares no prediction schema
}

func (c batchColumn) field() string { return c.group + "." + c.name }

// planColumns matches the file's column names with the schemas.
func planColumns(names []string, feat, pred schemaSpec) ([]batchColumn, *fileError) {
	var errs []fieldError
	seen := map[string]bool{}
	predictions := 0
	cols := make([]batchColumn, len(names))
	for i, full := range names {
		group, name, _ := strings.Cut(full, ".")
		spec := pred
		switch group {
		case "features":
			spec = feat
		case "prediction", "ground_truth":
		default:
			name = ""
		}
		if name == "" {
			errs = append(errs, fieldError{Field: full, Message: "unknown column: columns are named features.<name>, prediction.<name> or ground_truth.<name>"})
			continue
		}
		if seen[full] {
			errs = append(errs, fieldError{Field: full, Message: "appears more than once"})
			continue
		}
		seen[full] = true
		cols[i] = batchColumn{group: group, name: name}
		if spec != nil {
			fs, ok := spec[name]
			if !ok {
				errs = append(errs, fieldError{Field: full, Message: "is not declared in the model version's schema"})
				continue
			}
			cols[i].kind = fs.kind
		}
		if group == "prediction" {
			predictions++
		}
	}
	missing := func(group string, spec schemaSpec) {
		for _, name := range sortedKeys(spec) {
			if !seen[group+"."+name] {
				errs = append(errs, fieldError{Field: group + "." + name, Message: "column is required by the model version's schema"})
			}
		}
	}
	missing("features", feat)
	missing("prediction", pred)
	if predictions == 0 && len(errs) == 0 {
		errs = append(errs, fieldError{Field: "prediction", Message: "at least one prediction column is required"})
	}
	if len(errs) > 0 {
		return nil, &fileError{code: "invalid_columns", errs: errs}
	}
	return cols, nil
}

func (r *batchRow) set(c batchColumn, v featureValue) {
	m := &r.req.Features
	switch c.group {
	case "prediction":
		m = &r.req.Prediction
	case "ground_truth":
		m = &r.req.GroundTruth
	}
	if *m == nil {
		*m = map[string]featureValue{}
	}
	(*m)[c.name] = v
}

func (r *batchRow) fail(field, message string) {
	r.errs = append(r.errs, fieldError{Field: field, Message: message})
}

// openRows checks the whole file's shape and returns its reader.
func openRows(f *os.File, format string, feat, pred schemaSpec, maxUnpacked int64) (rowReader, error) {
	if format == formatParquet {
		return openParquet(f, feat, pred, maxUnpacked)
	}
	return openCSV(f, feat, pred)
}

// ---- CSV ----

type csvRows struct {
	r    *csv.Reader
	cols []batchColumn
	n    int64
}

func newCSVReader(f *os.File) (*csv.Reader, []string, error) {
	if _, err := f.Seek(0, io.SeekStart); err != nil {
		return nil, nil, err
	}
	r := csv.NewReader(f)
	r.ReuseRecord = true
	header, err := r.Read()
	if err != nil {
		var pe *csv.ParseError
		if errors.Is(err, io.EOF) || errors.As(err, &pe) {
			return nil, nil, unreadable("the file has no valid CSV header line")
		}
		return nil, nil, err
	}
	names := append([]string(nil), header...)
	names[0] = strings.TrimPrefix(names[0], "\ufeff")
	for _, n := range names {
		if !utf8.ValidString(n) {
			return nil, nil, unreadable("the header is not UTF-8")
		}
	}
	return r, names, nil
}

func openCSV(f *os.File, feat, pred schemaSpec) (rowReader, error) {
	r, names, err := newCSVReader(f)
	if err != nil {
		return nil, err
	}
	cols, ferr := planColumns(names, feat, pred)
	if ferr != nil {
		return nil, ferr
	}
	// Count first, so that a file over the row limit sends nothing.
	c := &csvRows{r: r, cols: cols}
	for {
		if _, _, err := c.record(); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			return nil, err
		}
		c.n++
	}
	if c.r, _, err = newCSVReader(f); err != nil {
		return nil, err
	}
	return c, nil
}

// record returns the next record, or why that line is not one.
func (c *csvRows) record() (rec []string, problem string, err error) {
	rec, err = c.r.Read()
	var pe *csv.ParseError
	if errors.As(err, &pe) {
		if errors.Is(pe.Err, csv.ErrFieldCount) {
			return nil, "the row does not have the same number of columns as the header", nil
		}
		return nil, "the row is not valid CSV", nil
	}
	return rec, "", err
}

func (c *csvRows) NumRows() int64 { return c.n }

func (c *csvRows) Next() (batchRow, error) {
	var row batchRow
	rec, problem, err := c.record()
	if err != nil {
		return row, err
	}
	if problem != "" {
		row.fail("row", problem)
		return row, nil
	}
	for i, cell := range rec {
		if cell == "" {
			continue // an empty cell is a missing value
		}
		v, msg := parseCell(cell, c.cols[i].kind)
		if msg != "" {
			row.fail(c.cols[i].field(), msg)
			continue
		}
		row.set(c.cols[i], v)
	}
	return row, nil
}

// parseCell reads a CSV cell as the declared type. With no declared type
// (kind 0) a cell that reads as a number, boolean or number array is one,
// and anything else is a string.
func parseCell(cell string, kind valueKind) (featureValue, string) {
	if !utf8.ValidString(cell) {
		return featureValue{}, "is not UTF-8 text"
	}
	if kind == kindString {
		return featureValue{kind: kindString, str: cell}, ""
	}
	text := strings.TrimSpace(cell)
	if strings.EqualFold(text, "true") || strings.EqualFold(text, "false") {
		text = strings.ToLower(text) // True / False, as pandas writes them
	}
	if text != "" && text[0] != '"' && json.Valid([]byte(text)) {
		v, err := parseFeatureValue(json.RawMessage(text))
		if err == nil {
			return v, ""
		}
		if kind != 0 {
			return featureValue{}, err.Error()
		}
	}
	if kind == 0 {
		return featureValue{kind: kindString, str: cell}, ""
	}
	return featureValue{}, "expected " + kind.String()
}

// ---- Parquet ----

type parquetRows struct {
	r      *parquet.Reader
	cols   []batchColumn // by leaf column index
	leaves []parquetLeaf
	n      int64
	buf    []parquet.Row
	have   int
	at     int
	eof    bool
}

type parquetLeaf struct {
	array    bool
	unsigned bool
}

// guard turns a panic of the Parquet library on a malformed file into an
// ordinary "cannot be read" answer.
func guard(err *error) {
	if p := recover(); p != nil {
		*err = unreadable("the file is not a readable Parquet file")
	}
}

func openParquet(f *os.File, feat, pred schemaSpec, maxUnpacked int64) (rows rowReader, err error) {
	defer guard(&err)
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	pf, err := parquet.OpenFile(f, info.Size(), parquet.SkipPageIndex(true), parquet.SkipBloomFilters(true))
	if err != nil {
		return nil, unreadable("the file is not a readable Parquet file")
	}
	var unpacked int64
	for _, g := range pf.Metadata().RowGroups {
		for _, c := range g.Columns {
			if c.MetaData.TotalUncompressedSize < 0 {
				return nil, unreadable("the file is not a readable Parquet file")
			}
			if unpacked += c.MetaData.TotalUncompressedSize; unpacked > maxUnpacked {
				return nil, unreadable("the file's data is too large when unpacked")
			}
		}
	}
	paths := pf.Schema().Columns()
	names := make([]string, len(paths))
	leaves := make([]parquetLeaf, len(paths))
	var errs []fieldError
	for _, path := range paths {
		leaf, ok := pf.Schema().Lookup(path...)
		if !ok || leaf.ColumnIndex < 0 || leaf.ColumnIndex >= len(paths) {
			return nil, unreadable("the file is not a readable Parquet file")
		}
		name := path
		if leaf.MaxRepetitionLevel > 0 && len(path) > 2 {
			name = path[:len(path)-2] // <column>.list.element
		}
		names[leaf.ColumnIndex] = strings.Join(name, ".")
		l, message := parquetLeafOf(leaf)
		if message != "" {
			errs = append(errs, fieldError{Field: names[leaf.ColumnIndex], Message: message})
		}
		leaves[leaf.ColumnIndex] = l
	}
	for _, n := range names {
		if !utf8.ValidString(n) {
			return nil, unreadable("a column name is not UTF-8")
		}
	}
	cols, ferr := planColumns(names, feat, pred)
	if ferr != nil {
		return nil, ferr
	}
	if len(errs) > 0 {
		return nil, &fileError{code: "invalid_columns", errs: errs}
	}
	return &parquetRows{r: parquet.NewReader(pf), cols: cols, leaves: leaves, n: pf.NumRows(), buf: make([]parquet.Row, 64)}, nil
}

func parquetLeafOf(leaf parquet.LeafColumn) (parquetLeaf, string) {
	l := parquetLeaf{array: leaf.MaxRepetitionLevel == 1}
	const unsupported = "unsupported Parquet type: use numbers, text, booleans or lists of numbers"
	if leaf.MaxRepetitionLevel > 1 {
		return l, unsupported
	}
	t := leaf.Node.Type()
	if lt := t.LogicalType(); lt != nil {
		if lt.Decimal != nil || lt.Date != nil || lt.Time != nil || lt.Timestamp != nil || lt.UUID != nil || lt.Bson != nil || lt.Map != nil || lt.List != nil {
			return l, unsupported
		}
		l.unsigned = lt.Integer != nil && !lt.Integer.IsSigned
	}
	switch t.Kind() {
	case parquet.Boolean, parquet.Int32, parquet.Int64, parquet.Float, parquet.Double, parquet.ByteArray:
		return l, ""
	}
	return l, unsupported
}

func (p *parquetRows) NumRows() int64 { return p.n }

func (p *parquetRows) Next() (row batchRow, err error) {
	defer guard(&err)
	for p.at == p.have {
		if p.eof {
			return row, io.EOF
		}
		p.at = 0
		p.have, err = p.r.ReadRows(p.buf)
		if errors.Is(err, io.EOF) {
			p.eof, err = true, nil
		}
		if err != nil {
			return row, unreadable("the file is damaged")
		}
	}
	values := p.buf[p.at]
	p.at++
	for i := 0; i < len(values); {
		col := values[i].Column()
		end := i + 1
		for end < len(values) && values[end].Column() == col {
			end++
		}
		if col < 0 || col >= len(p.cols) {
			return row, unreadable("the file is damaged")
		}
		v, present, msg := p.leaves[col].value(values[i:end])
		switch {
		case msg != "":
			row.fail(p.cols[col].field(), msg)
		case present:
			row.set(p.cols[col], v)
		}
		i = end
	}
	return row, nil
}

// value converts one row's values of one column; a null, an empty list and
// a null list are missing values.
func (l parquetLeaf) value(vs []parquet.Value) (featureValue, bool, string) {
	if len(vs) == 1 && vs[0].IsNull() {
		return featureValue{}, false, ""
	}
	if !l.array {
		v, msg := l.scalar(vs[0])
		return v, msg == "", msg
	}
	arr := make([]float64, len(vs))
	for i, e := range vs {
		if e.IsNull() {
			return featureValue{}, false, "a list must not contain null"
		}
		v, msg := l.scalar(e)
		if msg == "" && v.kind != kindNumber {
			msg = "a list must contain only numbers"
		}
		if msg != "" {
			return featureValue{}, false, msg
		}
		arr[i] = v.num
	}
	return featureValue{kind: kindNumberArray, arr: arr}, true, ""
}

func (l parquetLeaf) scalar(v parquet.Value) (featureValue, string) {
	num := func(n float64) (featureValue, string) {
		if math.IsNaN(n) || math.IsInf(n, 0) {
			return featureValue{}, "number is not finite"
		}
		return featureValue{kind: kindNumber, num: n}, ""
	}
	switch v.Kind() {
	case parquet.Boolean:
		return featureValue{kind: kindBoolean, b: v.Boolean()}, ""
	case parquet.Int32:
		if l.unsigned {
			return num(float64(v.Uint32()))
		}
		return num(float64(v.Int32()))
	case parquet.Int64:
		if l.unsigned {
			return num(float64(v.Uint64()))
		}
		return num(float64(v.Int64()))
	case parquet.Float:
		return num(float64(v.Float()))
	case parquet.Double:
		return num(v.Double())
	case parquet.ByteArray:
		s := string(v.ByteArray())
		if !utf8.ValidString(s) {
			return featureValue{}, "is not UTF-8 text"
		}
		return featureValue{kind: kindString, str: s}, ""
	}
	return featureValue{}, "unsupported Parquet type"
}

// checkRow applies the rules of POST /v1/predictions to one row.
func checkRow(row *batchRow, s *ModelVersionSchema) ([]fieldError, error) {
	if len(row.errs) > 0 {
		return row.errs, nil
	}
	if len(row.req.Prediction) == 0 {
		return []fieldError{{Field: "prediction", Message: "must contain at least one value"}}, nil
	}
	errs, err := validateEvent(&row.req, s)
	for i := range errs {
		errs[i].Field = strings.TrimPrefix(errs[i].Field, "events[0].")
	}
	return errs, err
}

// storedError is an entry of batch_upload_jobs.errors. Row counts from 1,
// without the header; null for a problem of the whole file.
type storedError struct {
	Row     *int64 `json:"row"`
	Field   string `json:"field"`
	Message string `json:"message"`
}

func newStoredError(row *int64, e fieldError) storedError {
	return storedError{Row: row, Field: printable(e.Field), Message: printable(e.Message)}
}

// printable bounds text taken from a file and removes what JSONB cannot
// store or a terminal should not print.
func printable(s string) string {
	s = strings.Map(func(r rune) rune {
		if r == utf8.RuneError || !unicode.IsPrint(r) {
			return '?'
		}
		return r
	}, s)
	if r := []rune(s); len(r) > 200 {
		return string(r[:200]) + "…"
	}
	return s
}

func formatOf(objectKey string) string {
	if strings.HasSuffix(objectKey, "."+formatParquet) {
		return formatParquet
	}
	return formatCSV
}

func tooManyRows(n, limit int64) *fileError {
	return &fileError{code: "too_many_rows", errs: []fieldError{{Field: "file", Message: fmt.Sprintf("the file has %d rows; the limit is %d", n, limit)}}}
}
