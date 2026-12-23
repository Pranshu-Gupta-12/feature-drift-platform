package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"strings"
	"unicode"
	"unicode/utf8"
)

// uuidPattern: canonical 8-4-4-4-12 hex UUID text — identical to
// apps/model-registry-service. It also gates the SET LOCAL value.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(s string) bool { return uuidPattern.MatchString(s) }

// maxBodyBytes bounds a create request. A static registration is a type
// plus a pointer of at most maxReferencePointerLen bytes; 64 KiB is
// ample for both types.
const maxBodyBytes int64 = 64 << 10

// ---------------------------------------------------------------------
// Create request (openapi.yaml BaselineCreateRequest)
// ---------------------------------------------------------------------

// createRequest is BaselineCreateRequest exactly. Decoding rejects any
// other top-level field, so server-managed fields — computed_stats, id,
// model_version_id, tenant_id, created_at — can never be supplied by a
// client, let alone stored.
type createRequest struct {
	Type                *string         `json:"type"`
	ReferencePointer    *string         `json:"reference_pointer"`
	RollingWindowConfig json.RawMessage `json:"rolling_window_config"`
}

// requestOutcome is what the handler should do with a decoded request.
type requestOutcome int

const (
	outcomeInvalid requestOutcome = iota // 400 with the field errors
	outcomeStatic                        // register a static baseline
	outcomeRolling                       // register a rolling baseline (Task 39B)
)

// createInput is a valid request: the pointer of a static baseline or the
// window of a rolling one.
type createInput struct {
	Pointer     string
	RollingDays int
}

var serverManagedFields = map[string]bool{
	"computed_stats": true, "id": true, "model_version_id": true, "tenant_id": true, "created_at": true,
	// r8 (migration 0022): the statistics lifecycle is the stats worker's.
	"stats_status": true, "stats_error": true, "stats_skipped": true,
	// Task 39B (migration 0040): so is a rolling baseline's window.
	"window": true, "refreshed_at": true, "refresh_error": true,
}

// decodeCreateRequest parses and validates a create body. Order:
// well-formed single JSON object with only contract fields → type
// present and valid → rolling ⇒ rolling_window_config valid, no
// reference_pointer → static ⇒ reference_pointer valid, no
// rolling_window_config.
func decodeCreateRequest(body io.Reader) (requestOutcome, createInput, []fieldError) {
	var none createInput
	dec := json.NewDecoder(body)
	dec.DisallowUnknownFields()
	var req createRequest
	if err := dec.Decode(&req); err != nil {
		return outcomeInvalid, none, []fieldError{decodeErrorToFieldError(err)}
	}
	if dec.More() {
		return outcomeInvalid, none, []fieldError{{Field: "body", Message: "request body must contain a single JSON object"}}
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return outcomeInvalid, none, []fieldError{decodeErrorToFieldError(err)}
		}
		return outcomeInvalid, none, []fieldError{{Field: "body", Message: "request body must contain a single JSON object"}}
	}

	if req.Type == nil {
		return outcomeInvalid, none, []fieldError{{Field: "type", Message: "type is required"}}
	}
	switch *req.Type {
	case "rolling":
		return decodeRolling(req)
	case "static":
	default:
		return outcomeInvalid, none, []fieldError{{Field: "type", Message: `type must be "static" or "rolling"`}}
	}

	var errs []fieldError
	// Presence, not value: encoding/json leaves a json.RawMessage empty
	// only when the field is absent; an explicit null arrives as the
	// bytes "null". So `"rolling_window_config": null` is rejected too.
	if len(bytes.TrimSpace(req.RollingWindowConfig)) > 0 {
		errs = append(errs, fieldError{Field: "rolling_window_config", Message: "rolling_window_config is only valid for type=rolling"})
	}
	if req.ReferencePointer == nil || *req.ReferencePointer == "" {
		errs = append(errs, fieldError{Field: "reference_pointer", Message: "reference_pointer is required for type=static"})
	} else if err := validateReferencePointer(*req.ReferencePointer); err != nil {
		errs = append(errs, fieldError{Field: "reference_pointer", Message: err.Error()})
	}
	if len(errs) > 0 {
		return outcomeInvalid, none, errs
	}
	return outcomeStatic, createInput{Pointer: *req.ReferencePointer}, nil
}

// A rolling window's length in whole UTC days (Task 39B, ADR-0030; the
// CHECK of migration 0040).
const (
	minRollingDays = 7
	maxRollingDays = 90
)

const msgRollingConfig = `rolling_window_config must be {"days": N}, N a whole number from 7 to 90`

func decodeRolling(req createRequest) (requestOutcome, createInput, []fieldError) {
	var errs []fieldError
	if req.ReferencePointer != nil {
		errs = append(errs, fieldError{Field: "reference_pointer", Message: "reference_pointer is only valid for type=static"})
	}
	var cfg struct {
		Days *int `json:"days"`
	}
	raw := bytes.TrimSpace(req.RollingWindowConfig)
	if len(raw) == 0 {
		errs = append(errs, fieldError{Field: "rolling_window_config", Message: "rolling_window_config is required for type=rolling"})
	} else {
		dec := json.NewDecoder(bytes.NewReader(raw))
		dec.DisallowUnknownFields()
		if err := dec.Decode(&cfg); err != nil || cfg.Days == nil || *cfg.Days < minRollingDays || *cfg.Days > maxRollingDays {
			errs = append(errs, fieldError{Field: "rolling_window_config", Message: msgRollingConfig})
		}
	}
	if len(errs) > 0 {
		return outcomeInvalid, createInput{}, errs
	}
	return outcomeRolling, createInput{RollingDays: *cfg.Days}, nil
}

func decodeErrorToFieldError(err error) fieldError {
	var maxErr *http.MaxBytesError
	var typeErr *json.UnmarshalTypeError
	switch {
	case errors.As(err, &maxErr):
		return fieldError{Field: "body", Message: fmt.Sprintf("request body exceeds the %d-byte limit", maxErr.Limit)}
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		if serverManagedFields[name] {
			return fieldError{Field: name, Message: name + " is managed by the server and must not be supplied"}
		}
		return fieldError{Field: name, Message: "unknown field (allowed: type, reference_pointer, rolling_window_config)"}
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return fieldError{Field: "body", Message: "request body must be a JSON object"}
		}
		return fieldError{Field: typeErr.Field, Message: typeErr.Field + " has the wrong JSON type"}
	case errors.Is(err, io.EOF):
		return fieldError{Field: "body", Message: "request body is required"}
	default:
		return fieldError{Field: "body", Message: "request body must be valid JSON"}
	}
}

// ---------------------------------------------------------------------
// reference_pointer (approved decision D3)
// ---------------------------------------------------------------------

// maxReferencePointerLen caps the whole URI in bytes. S3 object keys are
// at most 1,024 bytes, so this bounds the stored value while allowing
// any realistic pointer.
const maxReferencePointerLen = 1024

// s3BucketPattern: S3 bucket-naming rules — 3–63 chars of lowercase
// letters, digits, '.' and '-', beginning and ending with a letter or
// digit (no ':' port, no '@' credentials, no uppercase).
var s3BucketPattern = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{1,61}[a-z0-9]$`)
var ipv4LikePattern = regexp.MustCompile(`^\d+\.\d+\.\d+\.\d+$`)

// forbiddenKeyChars are rejected anywhere in the pointer: '?' (query),
// '#' (fragment), '%' (percent-encoding could smuggle "%2e%2e"
// traversal or control characters past these checks), '\' (alternate
// path separator), and characters S3 documents as "to avoid".
const forbiddenKeyChars = "?#%\\{}^`|<>\"[]"

// validateReferencePointer accepts only s3://<bucket>/<key>. The pointer
// is metadata: it is never dereferenced, fetched, or used as a path.
// pointerTenantProblem rejects a reference_pointer whose object key has a
// Hive-style "tenant_id=<uuid>" segment naming a tenant other than the
// caller's (r7). The archival worker (Task 13) writes raw predictions
// under tenant_id=<tenant>/date=.../, so without this check a tenant could
// register another tenant's archive as its baseline source. A key with
// no tenant_id= segment is the tenant's own layout and is allowed.
func pointerTenantProblem(pointer, tenantID string) error {
	rest := strings.TrimPrefix(pointer, "s3://")
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return nil
	}
	for _, seg := range strings.Split(rest[slash+1:], "/") {
		name, value, ok := strings.Cut(seg, "=")
		if ok && strings.EqualFold(name, "tenant_id") && !strings.EqualFold(value, tenantID) {
			return errors.New("reference_pointer must not point at another tenant's data (tenant_id= segment)")
		}
	}
	return nil
}

func validateReferencePointer(p string) error {
	if len(p) > maxReferencePointerLen {
		return fmt.Errorf("reference_pointer exceeds %d bytes", maxReferencePointerLen)
	}
	if !utf8.ValidString(p) {
		return errors.New("reference_pointer must be valid UTF-8")
	}
	for _, r := range p {
		if unicode.IsSpace(r) {
			return errors.New("reference_pointer must not contain whitespace")
		}
		// Cc (control) and Cf (format: zero-width characters, bidi
		// overrides such as U+202E) — the latter can make a pointer
		// display differently from what is stored.
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || r == utf8.RuneError {
			return errors.New("reference_pointer must not contain control or invisible formatting characters")
		}
	}
	if !strings.HasPrefix(p, "s3://") {
		return errors.New(`reference_pointer must be an S3 URI of the form s3://bucket/key`)
	}
	rest := strings.TrimPrefix(p, "s3://")
	if i := strings.IndexAny(rest, forbiddenKeyChars); i >= 0 {
		switch rest[i] {
		case '?':
			return errors.New("reference_pointer must not contain a query string")
		case '#':
			return errors.New("reference_pointer must not contain a fragment")
		default:
			return fmt.Errorf("reference_pointer must not contain %q", rest[i])
		}
	}
	slash := strings.IndexByte(rest, '/')
	if slash < 0 {
		return errors.New("reference_pointer must include an object key: s3://bucket/key")
	}
	bucket, key := rest[:slash], rest[slash+1:]
	if bucket == "" {
		return errors.New("reference_pointer is missing the bucket name")
	}
	if strings.ContainsAny(bucket, "@:") {
		return errors.New("reference_pointer must not contain credentials or a port")
	}
	if !s3BucketPattern.MatchString(bucket) || strings.Contains(bucket, "..") || ipv4LikePattern.MatchString(bucket) {
		return errors.New("reference_pointer has an invalid S3 bucket name")
	}
	if key == "" {
		return errors.New("reference_pointer is missing the object key")
	}
	// Key segments: no empty segments (leading '/', '//'), no '.' or '..'.
	// A single trailing '/' is allowed so a pointer can name a dataset
	// prefix (e.g. a directory of Parquet files).
	segs := strings.Split(strings.TrimSuffix(key, "/"), "/")
	for _, s := range segs {
		switch s {
		case "":
			return errors.New("reference_pointer must not contain empty path segments")
		case ".", "..":
			return errors.New("reference_pointer must not contain '.' or '..' path segments")
		}
	}
	return nil
}
