package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"math"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"unicode/utf8"
)

// uuidPattern: canonical 8-4-4-4-12 hex UUID text, identical to
// apps/model-registry-service and apps/baseline-service. It also gates the
// SET LOCAL value in withTenantTx.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(s string) bool { return uuidPattern.MatchString(s) }

// maxBodyBytes bounds a create or update body (16 KiB).
const maxBodyBytes int64 = 16 << 10

// maxFeatureNameBytes bounds feature_name in UTF-8 bytes.
const maxFeatureNameBytes = 256

// ---------------------------------------------------------------------
// Validation vocabulary (decision D-4) — the one place it is defined.
//
// The metrics are the four the drift engine computes (see
// packages/drift-engine/README.md and workers/stream-worker/README.md):
// PSI and KS for numeric features, chi-squared and JS divergence for
// categorical (string) and boolean features. Embedding features
// ("number-array") have no alertable metric yet.
// ---------------------------------------------------------------------

const (
	metricPSI        = "psi"
	metricKS         = "ks"
	metricChiSquared = "chi_squared"
	metricJS         = "js_divergence"
)

// metricsForFeatureType maps a feature_schema type to the metrics that
// suit it. Any other type (including "number-array") is not alertable.
var metricsForFeatureType = map[string]map[string]bool{
	"number":  {metricPSI: true, metricKS: true},
	"string":  {metricChiSquared: true, metricJS: true},
	"boolean": {metricChiSquared: true, metricJS: true},
}

// thresholdDomain is the closed range a metric's threshold must lie in.
type thresholdDomain struct {
	min, max float64
}

var metricDomains = map[string]thresholdDomain{
	metricPSI:        {0, math.Inf(1)},
	metricChiSquared: {0, math.Inf(1)},
	metricKS:         {0, 1},
	metricJS:         {0, 1},
	// Task 29 (ADR-0019, owner decision M3): the daily concept-drift
	// metrics of the batch worker (Task 27) and their CUSUM statistics.
	"accuracy": {0, 1}, "f1": {0, 1}, "auc": {0, 1}, "brier": {0, 1}, "ece": {0, 1}, "macro_f1": {0, 1},
	"label_count":    {0, math.Inf(1)},
	"cusum_accuracy": {0, math.Inf(1)}, "cusum_f1": {0, math.Inf(1)}, "cusum_auc": {0, math.Inf(1)},
	"cusum_brier": {0, math.Inf(1)}, "cusum_ece": {0, math.Inf(1)}, "cusum_macro_f1": {0, math.Inf(1)},
	// Task 39B (ADR-0030): regression targets, in the label's own unit.
	"mae": {0, math.Inf(1)}, "rmse": {0, math.Inf(1)}, "bias": {math.Inf(-1), math.Inf(1)},
	"cusum_mae": {0, math.Inf(1)}, "cusum_rmse": {0, math.Inf(1)},
}

// conceptMetric reports whether m is a concept-drift metric (Task 29): its
// rule names a performance_spec target label, not a feature.
func conceptMetric(m string) bool {
	_, ok := metricDomains[m]
	return ok && m != metricPSI && m != metricKS && m != metricChiSquared && m != metricJS
}

// conceptSuppressionPattern: concept rules take whole days, 1d-30d
// (owner decision M5); stream rules keep minutes and hours.
var conceptSuppressionPattern = regexp.MustCompile(`^([1-9][0-9]?)d$`)

func validConceptSuppression(s string) bool {
	m := conceptSuppressionPattern.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	n, err := strconv.Atoi(m[1])
	return err == nil && n >= 1 && n <= 30
}

// suppressionFits: a stored or requested window suits the rule's metric.
func suppressionFits(metric string, w *string) bool {
	if w == nil {
		return true
	}
	if conceptMetric(metric) {
		return validConceptSuppression(*w)
	}
	return validSuppressionWindow(*w)
}

var comparisons = map[string]bool{"gt": true, "gte": true, "lt": true, "lte": true}

// suppressionPattern: a positive integer without leading zeros followed
// by m or h. Ranges are checked numerically in validSuppressionWindow.
var suppressionPattern = regexp.MustCompile(`^([1-9][0-9]{0,4})(m|h)$`)

func validSuppressionWindow(s string) bool {
	m := suppressionPattern.FindStringSubmatch(s)
	if m == nil {
		return false
	}
	n, err := strconv.Atoi(m[1])
	if err != nil {
		return false
	}
	if m[2] == "m" {
		return n >= 5 && n <= 10080 && n%5 == 0
	}
	return n >= 1 && n <= 168
}

func knownMetric(m string) bool {
	_, ok := metricDomains[m]
	return ok
}

func thresholdInDomain(metric string, t float64) bool {
	d, ok := metricDomains[metric]
	return ok && !math.IsNaN(t) && !math.IsInf(t, 0) && t >= d.min && t <= d.max
}

// Bounds of critical_after (migration 0039 enforces the same ones).
const minCriticalAfter, maxCriticalAfter = 2, 10000

// criticalThresholdFits reports whether critical lies in the metric's
// domain and strictly beyond threshold in the rule's direction, so an alert
// is always a warning before (or at the same time as) it is critical.
func criticalThresholdFits(metric, comparison string, threshold, critical float64) bool {
	if !thresholdInDomain(metric, critical) {
		return false
	}
	switch comparison {
	case "gt", "gte":
		return critical > threshold
	case "lt", "lte":
		return critical < threshold
	}
	return false
}

// Fixed messages: they never echo a submitted value.
const (
	msgBodyUTF8          = "request body must be valid UTF-8"
	msgBodySingleObject  = "request body must contain a single JSON object"
	msgBodyNotObject     = "request body must be a JSON object"
	msgBodyInvalidJSON   = "request body must be valid JSON"
	msgBodyRequired      = "request body is required"
	msgBodyTooLarge      = "request body exceeds the 16384-byte limit"
	msgUnknownField      = "unknown field"
	msgFeatureNotFound   = "feature_name is not a feature of this model version"
	msgFeatureType       = "feature_name has a type that alert rules do not support"
	msgMetricUnsuited    = "metric_type does not suit the feature's type"
	msgThresholdDomain   = "threshold is outside the domain of the metric"
	msgSuppression       = "suppression_window must be minutes such as 30m (5-10080, a multiple of 5) or hours such as 2h (1-168), without leading zeros"
	msgUpdateEmpty       = "at least one of threshold, comparison, suppression_window, critical_threshold, critical_after, enabled is required"
	msgImmutableField    = "is immutable and cannot be changed"
	msgServerManaged     = "is managed by the server and must not be supplied"
	msgPageTooLarge      = "page is too large"
	msgPageInvalid       = "page must be a decimal integer of at least 1, given at most once"
	msgPageSizeInvalid   = "page_size must be a decimal integer between 1 and 200, given at most once"
	msgFeatureNameLength = "feature_name must be 1-256 bytes without NUL characters"
	msgMetricEnum        = "metric_type must be one of psi, ks, chi_squared, js_divergence, or a concept-drift metric (accuracy, f1, auc, brier, ece, macro_f1, mae, rmse, bias, label_count, cusum_<metric>)"
	// Task 29 (ADR-0019).
	msgLabelNotTarget     = "feature_name must be a target label of the version's performance_spec for a concept-drift metric"
	msgConceptUnsuited    = "metric_type does not suit the target (binary: accuracy, f1, label_count, and auc, brier, ece with a score; multiclass: accuracy, macro_f1, label_count; regression: mae, rmse, bias, label_count; cusum_ of an allowed metric but label_count and bias)"
	msgConceptSuppression = "suppression_window must be days such as 7d (1-30) for a concept-drift metric"
	msgComparisonEnum     = "comparison must be one of gt, gte, lt, lte"
	// Task 39A (ADR-0029).
	msgCriticalThreshold = "critical_threshold must be a number in the metric's domain beyond threshold (above it for gt and gte, below it for lt and lte), or null"
	msgCriticalAfter     = "critical_after must be a whole number of breaches in a row between 2 and 10000, or null"
)

var serverManagedFields = map[string]bool{"id": true, "tenant_id": true, "model_version_id": true}

// ---------------------------------------------------------------------
// Body reading and decoding
// ---------------------------------------------------------------------

// readBody reads at most maxBodyBytes and requires valid UTF-8 BEFORE any
// JSON decoding: encoding/json silently replaces invalid UTF-8 inside
// strings with U+FFFD instead of failing.
func readBody(w http.ResponseWriter, r *http.Request) ([]byte, *fieldError) {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var maxErr *http.MaxBytesError
		if errors.As(err, &maxErr) {
			return nil, &fieldError{Field: "body", Message: msgBodyTooLarge}
		}
		return nil, &fieldError{Field: "body", Message: msgBodyInvalidJSON}
	}
	if !utf8.Valid(raw) {
		return nil, &fieldError{Field: "body", Message: msgBodyUTF8}
	}
	return raw, nil
}

// decodeStrict decodes exactly one JSON object with no unknown fields.
// immutable names fields a client may know but must not change.
func decodeStrict(raw []byte, dst any, immutable map[string]bool) *fieldError {
	if len(bytes.TrimSpace(raw)) == 0 {
		return &fieldError{Field: "body", Message: msgBodyRequired}
	}
	if t := bytes.TrimSpace(raw); t[0] != '{' {
		if json.Valid(t) {
			return &fieldError{Field: "body", Message: msgBodyNotObject}
		}
	}
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return decodeErrorToFieldError(err, immutable)
	}
	if _, err := dec.Token(); !errors.Is(err, io.EOF) {
		return &fieldError{Field: "body", Message: msgBodySingleObject}
	}
	return nil
}

func decodeErrorToFieldError(err error, immutable map[string]bool) *fieldError {
	var typeErr *json.UnmarshalTypeError
	switch {
	case strings.HasPrefix(err.Error(), "json: unknown field "):
		name := strings.Trim(strings.TrimPrefix(err.Error(), "json: unknown field "), `"`)
		switch {
		case serverManagedFields[name]:
			return &fieldError{Field: name, Message: name + " " + msgServerManaged}
		case immutable[name]:
			return &fieldError{Field: name, Message: name + " " + msgImmutableField}
		}
		// An arbitrary client-chosen name is never echoed back.
		return &fieldError{Field: "body", Message: msgUnknownField}
	case errors.As(err, &typeErr):
		if typeErr.Field == "" {
			return &fieldError{Field: "body", Message: msgBodyNotObject}
		}
		// Field is a struct field name from this file, never client text.
		return &fieldError{Field: typeErr.Field, Message: typeErr.Field + " has the wrong JSON type or is out of range"}
	case errors.Is(err, io.EOF), errors.Is(err, io.ErrUnexpectedEOF):
		return &fieldError{Field: "body", Message: msgBodyInvalidJSON}
	default:
		return &fieldError{Field: "body", Message: msgBodyInvalidJSON}
	}
}

// ---------------------------------------------------------------------
// Create (AlertRuleCreateRequest)
// ---------------------------------------------------------------------

type createRequest struct {
	FeatureName       *string         `json:"feature_name"`
	MetricType        *string         `json:"metric_type"`
	Threshold         *float64        `json:"threshold"`
	Comparison        *string         `json:"comparison"`
	SuppressionWindow json.RawMessage `json:"suppression_window"`
	CriticalThreshold *float64        `json:"critical_threshold"`
	CriticalAfter     *int            `json:"critical_after"`
	Enabled           *bool           `json:"enabled"`
}

// NewRule is a statically valid create request.
type NewRule struct {
	FeatureName       string
	MetricType        string
	Threshold         float64
	Comparison        string
	SuppressionWindow *string
	CriticalThreshold *float64
	CriticalAfter     *int
	Enabled           bool
}

func validFeatureName(s string) bool {
	return s != "" && len(s) <= maxFeatureNameBytes && !strings.ContainsRune(s, 0)
}

// parseSuppression interprets a raw suppression_window: absent or null →
// nil; a valid string → the string; anything else → error.
func parseSuppression(raw json.RawMessage) (*string, *fieldError) {
	if len(raw) == 0 || string(bytes.TrimSpace(raw)) == "null" {
		return nil, nil
	}
	var s string
	if err := json.Unmarshal(raw, &s); err != nil || !(validSuppressionWindow(s) || validConceptSuppression(s)) {
		return nil, &fieldError{Field: "suppression_window", Message: msgSuppression}
	}
	return &s, nil
}

// validateCreate decodes and statically validates a create body. Feature
// membership and metric suitability need the version's feature_schema and
// are checked later (checkFeature), inside the tenant transaction.
func validateCreate(raw []byte) (NewRule, []fieldError) {
	var req createRequest
	if fe := decodeStrict(raw, &req, nil); fe != nil {
		return NewRule{}, []fieldError{*fe}
	}
	var errs []fieldError
	var out NewRule
	switch {
	case req.FeatureName == nil:
		errs = append(errs, fieldError{Field: "feature_name", Message: "feature_name is required"})
	case !validFeatureName(*req.FeatureName):
		errs = append(errs, fieldError{Field: "feature_name", Message: msgFeatureNameLength})
	default:
		out.FeatureName = *req.FeatureName
	}
	switch {
	case req.MetricType == nil:
		errs = append(errs, fieldError{Field: "metric_type", Message: "metric_type is required"})
	case !knownMetric(*req.MetricType):
		errs = append(errs, fieldError{Field: "metric_type", Message: msgMetricEnum})
	default:
		out.MetricType = *req.MetricType
	}
	switch {
	case req.Threshold == nil:
		errs = append(errs, fieldError{Field: "threshold", Message: "threshold is required"})
	case out.MetricType != "" && !thresholdInDomain(out.MetricType, *req.Threshold):
		errs = append(errs, fieldError{Field: "threshold", Message: msgThresholdDomain})
	default:
		out.Threshold = *req.Threshold
	}
	switch {
	case req.Comparison == nil:
		errs = append(errs, fieldError{Field: "comparison", Message: "comparison is required"})
	case !comparisons[*req.Comparison]:
		errs = append(errs, fieldError{Field: "comparison", Message: msgComparisonEnum})
	default:
		out.Comparison = *req.Comparison
	}
	sw, fe := parseSuppression(req.SuppressionWindow)
	switch {
	case fe != nil:
		errs = append(errs, *fe)
	case out.MetricType != "" && !suppressionFits(out.MetricType, sw):
		msg := msgSuppression
		if conceptMetric(out.MetricType) {
			msg = msgConceptSuppression
		}
		errs = append(errs, fieldError{Field: "suppression_window", Message: msg})
	}
	out.SuppressionWindow = sw
	// Judged only against a valid metric, threshold and comparison: their
	// own errors are reported first.
	if len(errs) == 0 && req.CriticalThreshold != nil &&
		!criticalThresholdFits(out.MetricType, out.Comparison, out.Threshold, *req.CriticalThreshold) {
		errs = append(errs, fieldError{Field: "critical_threshold", Message: msgCriticalThreshold})
	}
	if req.CriticalAfter != nil && !criticalAfterValid(*req.CriticalAfter) {
		errs = append(errs, fieldError{Field: "critical_after", Message: msgCriticalAfter})
	}
	out.CriticalThreshold, out.CriticalAfter = req.CriticalThreshold, req.CriticalAfter
	out.Enabled = true
	if req.Enabled != nil {
		out.Enabled = *req.Enabled
	}
	if len(errs) > 0 {
		return NewRule{}, errs
	}
	return out, nil
}

// checkRuleTarget dispatches the version-dependent check: a concept-drift
// metric names a performance_spec target (Task 29), any other metric a
// feature of the feature_schema.
func checkRuleTarget(featureSchema, performanceSpec []byte, name, metric string) *fieldError {
	if conceptMetric(metric) {
		return checkConceptTarget(performanceSpec, name, metric)
	}
	return checkFeature(featureSchema, name, metric)
}

// checkConceptTarget: label must be a target of the stored (registry-
// normalized) performance_spec and the metric must suit its task (M3).
func checkConceptTarget(performanceSpec []byte, label, metric string) *fieldError {
	var spec struct {
		Targets []struct {
			Label string  `json:"label"`
			Task  string  `json:"task"`
			Score *string `json:"score"`
		} `json:"targets"`
	}
	if len(performanceSpec) == 0 || json.Unmarshal(performanceSpec, &spec) != nil {
		return &fieldError{Field: "feature_name", Message: msgLabelNotTarget}
	}
	for _, t := range spec.Targets {
		if t.Label != label {
			continue
		}
		allowed := map[string]bool{"accuracy": true, "label_count": true}
		switch t.Task {
		case "binary":
			allowed["f1"] = true
			if t.Score != nil && *t.Score != "" {
				allowed["auc"], allowed["brier"], allowed["ece"] = true, true, true
			}
		case "multiclass":
			allowed["macro_f1"] = true
		case "regression":
			allowed = map[string]bool{"mae": true, "rmse": true, "bias": true, "label_count": true}
		default:
			return &fieldError{Field: "metric_type", Message: msgConceptUnsuited}
		}
		base := strings.TrimPrefix(metric, "cusum_")
		if !allowed[base] || (base != metric && (base == "label_count" || base == "bias")) {
			return &fieldError{Field: "metric_type", Message: msgConceptUnsuited}
		}
		return nil
	}
	return &fieldError{Field: "feature_name", Message: msgLabelNotTarget}
}

// checkFeature is the schema-dependent check: featureName must be a key
// of the version's feature_schema ({"<name>": "<type>"}) whose type
// suits metric.
func checkFeature(featureSchema []byte, featureName, metric string) *fieldError {
	var schema map[string]json.RawMessage
	if err := json.Unmarshal(featureSchema, &schema); err != nil {
		return &fieldError{Field: "feature_name", Message: msgFeatureNotFound}
	}
	rawType, ok := schema[featureName]
	if !ok {
		return &fieldError{Field: "feature_name", Message: msgFeatureNotFound}
	}
	var typ string
	if err := json.Unmarshal(rawType, &typ); err != nil {
		return &fieldError{Field: "feature_name", Message: msgFeatureType}
	}
	allowed, ok := metricsForFeatureType[typ]
	if !ok {
		return &fieldError{Field: "feature_name", Message: msgFeatureType}
	}
	if !allowed[metric] {
		return &fieldError{Field: "metric_type", Message: msgMetricUnsuited}
	}
	return nil
}

// ---------------------------------------------------------------------
// Update (AlertRuleUpdateRequest)
// ---------------------------------------------------------------------

func criticalAfterValid(n int) bool { return n >= minCriticalAfter && n <= maxCriticalAfter }

// updateRequest keeps raw values so an absent field and an explicit null
// can be told apart.
type updateRequest struct {
	Threshold         json.RawMessage `json:"threshold"`
	Comparison        json.RawMessage `json:"comparison"`
	SuppressionWindow json.RawMessage `json:"suppression_window"`
	CriticalThreshold json.RawMessage `json:"critical_threshold"`
	CriticalAfter     json.RawMessage `json:"critical_after"`
	Enabled           json.RawMessage `json:"enabled"`
}

// RulePatch is a statically valid update. A nil pointer means "not
// supplied"; a ...Set flag with a nil value means "clear".
type RulePatch struct {
	Threshold            *float64
	Comparison           *string
	SuppressionSet       bool
	SuppressionWindow    *string
	CriticalThresholdSet bool
	CriticalThreshold    *float64
	CriticalAfterSet     bool
	CriticalAfter        *int
	Enabled              *bool
}

// checkCritical: the critical threshold the rule will have after the patch
// must suit the metric, comparison and threshold it will have (Task 39A).
func (p RulePatch) checkCritical(old *AlertRule) *fieldError {
	critical, threshold, comparison := old.CriticalThreshold, old.Threshold, old.Comparison
	if p.CriticalThresholdSet {
		critical = p.CriticalThreshold
	}
	if p.Threshold != nil {
		threshold = *p.Threshold
	}
	if p.Comparison != nil {
		comparison = *p.Comparison
	}
	if critical != nil && !criticalThresholdFits(old.MetricType, comparison, threshold, *critical) {
		return &fieldError{Field: "critical_threshold", Message: msgCriticalThreshold}
	}
	return nil
}

var immutableFields = map[string]bool{"feature_name": true, "metric_type": true}

func isNull(raw json.RawMessage) bool { return string(bytes.TrimSpace(raw)) == "null" }

// validateUpdate decodes and statically validates an update body. The
// threshold's domain depends on the stored metric_type and is checked in
// the transaction.
func validateUpdate(raw []byte) (RulePatch, []fieldError) {
	var req updateRequest
	if fe := decodeStrict(raw, &req, immutableFields); fe != nil {
		return RulePatch{}, []fieldError{*fe}
	}
	var p RulePatch
	var errs []fieldError
	if len(req.Threshold) > 0 {
		var t float64
		if isNull(req.Threshold) || json.Unmarshal(req.Threshold, &t) != nil {
			errs = append(errs, fieldError{Field: "threshold", Message: "threshold must be a finite JSON number"})
		} else {
			p.Threshold = &t
		}
	}
	if len(req.Comparison) > 0 {
		var c string
		if isNull(req.Comparison) || json.Unmarshal(req.Comparison, &c) != nil || !comparisons[c] {
			errs = append(errs, fieldError{Field: "comparison", Message: msgComparisonEnum})
		} else {
			p.Comparison = &c
		}
	}
	if len(req.SuppressionWindow) > 0 {
		sw, fe := parseSuppression(req.SuppressionWindow)
		if fe != nil {
			errs = append(errs, *fe)
		} else {
			p.SuppressionSet, p.SuppressionWindow = true, sw
		}
	}
	if len(req.CriticalThreshold) > 0 {
		p.CriticalThresholdSet = true
		if json.Unmarshal(req.CriticalThreshold, &p.CriticalThreshold) != nil {
			errs = append(errs, fieldError{Field: "critical_threshold", Message: msgCriticalThreshold})
		}
	}
	if len(req.CriticalAfter) > 0 {
		p.CriticalAfterSet = true
		if json.Unmarshal(req.CriticalAfter, &p.CriticalAfter) != nil || (p.CriticalAfter != nil && !criticalAfterValid(*p.CriticalAfter)) {
			errs = append(errs, fieldError{Field: "critical_after", Message: msgCriticalAfter})
		}
	}
	if len(req.Enabled) > 0 {
		var e bool
		if isNull(req.Enabled) || json.Unmarshal(req.Enabled, &e) != nil {
			errs = append(errs, fieldError{Field: "enabled", Message: "enabled must be a boolean"})
		} else {
			p.Enabled = &e
		}
	}
	if len(errs) > 0 {
		return RulePatch{}, errs
	}
	if p.Threshold == nil && p.Comparison == nil && !p.SuppressionSet && !p.CriticalThresholdSet && !p.CriticalAfterSet && p.Enabled == nil {
		return RulePatch{}, []fieldError{{Field: "body", Message: msgUpdateEmpty}}
	}
	return p, nil
}

// ---------------------------------------------------------------------
// List query parameters (decision D-6)
// ---------------------------------------------------------------------

const (
	defaultPageSize = 50
	maxPageSize     = 200
)

var decimalPattern = regexp.MustCompile(`^[0-9]{1,19}$`)

// parseListParams validates page_size first, then page, and computes an
// overflow-safe offset: (page-1)*page_size is computed only when it is
// known to fit in an int64.
func parseListParams(q url.Values) (limit, offset int64, fe *fieldError) {
	limit = defaultPageSize
	if vs, ok := q["page_size"]; ok {
		if len(vs) != 1 || !decimalPattern.MatchString(vs[0]) {
			return 0, 0, &fieldError{Field: "page_size", Message: msgPageSizeInvalid}
		}
		n, err := strconv.ParseInt(vs[0], 10, 64)
		if err != nil || n < 1 || n > maxPageSize {
			return 0, 0, &fieldError{Field: "page_size", Message: msgPageSizeInvalid}
		}
		limit = n
	}
	page := int64(1)
	if vs, ok := q["page"]; ok {
		if len(vs) != 1 || !decimalPattern.MatchString(vs[0]) {
			return 0, 0, &fieldError{Field: "page", Message: msgPageInvalid}
		}
		n, err := strconv.ParseInt(vs[0], 10, 64)
		if err != nil || n < 1 {
			return 0, 0, &fieldError{Field: "page", Message: msgPageInvalid}
		}
		page = n
	}
	if page-1 > math.MaxInt64/limit {
		return 0, 0, &fieldError{Field: "page", Message: msgPageTooLarge}
	}
	return limit, (page - 1) * limit, nil
}
