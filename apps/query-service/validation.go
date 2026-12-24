package main

import (
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode/utf8"
)

// uuidPattern is identical to the other services' (Tasks 11/14). It is
// also what makes the tenant id safe to interpolate into SET LOCAL.
var uuidPattern = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

func isValidUUID(s string) bool { return uuidPattern.MatchString(s) }

// Query limits (Task 17 contract, ADR-0004).
const (
	defaultWindow         = 24 * time.Hour
	maxFeatureOccurrences = 100
	maxDistinctFeatures   = 50
	maxFeatureNameBytes   = 256
	maxMetricOccurrences  = 8
	maxPoints             = 10_000
)

// windowPattern: 1h–168h or 1d–7d. No leading zeros, signs, decimals,
// other units or upper case.
var windowPattern = regexp.MustCompile(`^(([1-9]|[1-9][0-9]|1[0-5][0-9]|16[0-8])h|[1-7]d)$`)

// dailyWindowPattern (Task 39D, ADR-0032): 8d–90d, with resolution=1d only.
var dailyWindowPattern = regexp.MustCompile(`^([89]|[1-8][0-9]|90)d$`)

var allowedMetricTypes = map[string]bool{"psi": true, "ks": true, "chi_squared": true, "js_divergence": true}

// conceptMetricTypes (Task 27, ADR-0017) are the daily concept-drift
// metrics of the nightly batch job and their CUSUM statistics; they are
// accepted only with resolution=1d (feature_name is then the label name).
var conceptMetricTypes = map[string]bool{
	"accuracy": true, "f1": true, "auc": true, "brier": true, "ece": true, "macro_f1": true, "label_count": true,
	"cusum_accuracy": true, "cusum_f1": true, "cusum_auc": true, "cusum_brier": true, "cusum_ece": true, "cusum_macro_f1": true,
	// Task 39B (ADR-0030): regression targets.
	"mae": true, "rmse": true, "bias": true, "cusum_mae": true, "cusum_rmse": true,
}

const (
	paramWindow     = "window"
	paramFeature    = "feature_name"
	paramMetricType = "metric_type"
	// Task 26 (ADR-0016): 5m reads the 5-minute series (stream and batch),
	// 1h and 1d read the batch rollups.
	paramResolution = "resolution"
	// Task 28 (ADR-0018): the results of one reprocess job instead.
	paramReprocessJob = "reprocess_job_id"
)

// resolutions are the accepted resolution values; the default is 5m.
var resolutions = map[string]bool{"5m": true, "1h": true, "1d": true}

// driftQuery is a validated drift request.
type driftQuery struct {
	Resolution string // 5m (default), 1h or 1d
	Window     time.Duration
	Features   []string // distinct, in first-seen order; empty = no filter
	Metrics    []string // distinct, in first-seen order; empty = no filter
	// ReprocessJob (Task 28): a reprocess job's results over its days; ""
	// = the live series. Window is then unused.
	ReprocessJob string
}

// parseDailyWindow is parseWindow plus 8d–90d, for daily results.
func parseDailyWindow(s string) (time.Duration, bool) {
	if !dailyWindowPattern.MatchString(s) {
		return parseWindow(s)
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	return time.Duration(n) * 24 * time.Hour, err == nil
}

// parseWindow parses an already-decoded window value.
func parseWindow(s string) (time.Duration, bool) {
	if !windowPattern.MatchString(s) {
		return 0, false
	}
	n, err := strconv.Atoi(s[:len(s)-1])
	if err != nil {
		return 0, false
	}
	if s[len(s)-1] == 'd' {
		return time.Duration(n) * 24 * time.Hour, true
	}
	return time.Duration(n) * time.Hour, true
}

// countRawOccurrences is step 4 of the request sequence: it counts the
// occurrences of each parameter by splitting the raw query on '&' and
// decoding only the KEYS (so a percent-encoded key such as
// "feature%5Fname" is still counted as feature_name). Values are not
// decoded, and an encoded delimiter inside a value ("%26") is part of
// that value, exactly as url.ParseQuery will treat it. A key that cannot
// be decoded makes the whole query malformed.
func countRawOccurrences(rawQuery string) (map[string]int, bool) {
	counts := map[string]int{}
	for _, seg := range strings.Split(rawQuery, "&") {
		if seg == "" {
			continue
		}
		key := seg
		if i := strings.IndexByte(seg, '='); i >= 0 {
			key = seg[:i]
		}
		k, err := url.QueryUnescape(key)
		if err != nil {
			return nil, false
		}
		counts[k]++
	}
	return counts, true
}

// parseDriftQuery implements steps 4–6 of the drift request sequence:
//
//  4. count raw feature_name / metric_type occurrences (values not decoded);
//  5. parse the complete query with url.ParseQuery — any malformed
//     percent-encoding or invalid syntax (e.g. a raw ';') is a 400,
//     never a silently dropped parameter;
//  6. validate the decoded values.
//
// Unknown parameters are ignored. Errors are fixed messages in a fixed
// order and never contain submitted values.
func parseDriftQuery(rawQuery string) (driftQuery, []fieldError) {
	counts, ok := countRawOccurrences(rawQuery)
	if !ok {
		return driftQuery{}, []fieldError{{Field: "query", Message: msgMalformedQuery}}
	}
	var countErrs []fieldError
	if counts[paramFeature] > maxFeatureOccurrences {
		countErrs = append(countErrs, fieldError{Field: paramFeature, Message: msgFeatureCount})
	}
	if counts[paramMetricType] > maxMetricOccurrences {
		countErrs = append(countErrs, fieldError{Field: paramMetricType, Message: msgMetricCount})
	}
	if len(countErrs) > 0 {
		return driftQuery{}, countErrs
	}

	values, err := url.ParseQuery(rawQuery)
	if err != nil {
		return driftQuery{}, []fieldError{{Field: "query", Message: msgMalformedQuery}}
	}

	var q driftQuery
	var errs []fieldError

	switch ws := values[paramWindow]; len(ws) {
	case 0:
		q.Window = defaultWindow
	case 1:
		parse := parseWindow
		if rs := values[paramResolution]; len(rs) == 1 && rs[0] == "1d" {
			parse = parseDailyWindow
		}
		d, ok := parse(ws[0])
		if !ok {
			errs = append(errs, fieldError{Field: paramWindow, Message: msgInvalidWindow})
		}
		q.Window = d
	default:
		errs = append(errs, fieldError{Field: paramWindow, Message: msgInvalidWindow})
	}

	features, featureOK := distinct(values[paramFeature], validFeatureName)
	switch {
	case !featureOK:
		errs = append(errs, fieldError{Field: paramFeature, Message: msgFeatureValue})
	case len(features) > maxDistinctFeatures:
		errs = append(errs, fieldError{Field: paramFeature, Message: msgFeatureCount})
	default:
		q.Features = features
	}

	metrics, metricOK := distinct(values[paramMetricType], func(s string) bool { return allowedMetricTypes[s] || conceptMetricTypes[s] })
	if !metricOK {
		errs = append(errs, fieldError{Field: paramMetricType, Message: msgMetricValue})
	} else {
		q.Metrics = metrics
	}

	switch rs := values[paramResolution]; len(rs) {
	case 0:
		q.Resolution = "5m"
	case 1:
		if !resolutions[rs[0]] {
			errs = append(errs, fieldError{Field: paramResolution, Message: msgInvalidResolution})
		}
		q.Resolution = rs[0]
	default:
		errs = append(errs, fieldError{Field: paramResolution, Message: msgInvalidResolution})
	}

	switch js := values[paramReprocessJob]; len(js) {
	case 0:
	case 1:
		if !isValidUUID(js[0]) {
			errs = append(errs, fieldError{Field: paramReprocessJob, Message: msgInvalidReprocessJob})
		}
		q.ReprocessJob = strings.ToLower(js[0])
	default:
		errs = append(errs, fieldError{Field: paramReprocessJob, Message: msgInvalidReprocessJob})
	}
	if len(errs) == 0 && q.ReprocessJob != "" {
		if len(values[paramWindow]) > 0 {
			errs = append(errs, fieldError{Field: paramWindow, Message: msgWindowWithJob})
		}
		for _, m := range q.Metrics {
			if conceptMetricTypes[m] {
				errs = append(errs, fieldError{Field: paramMetricType, Message: msgConceptWithJob})
				break
			}
		}
	}

	if len(errs) == 0 && q.Resolution != "1d" {
		for _, m := range q.Metrics {
			if conceptMetricTypes[m] {
				errs = append(errs, fieldError{Field: paramMetricType, Message: msgConceptNeedsDaily})
				break
			}
		}
	}

	if len(errs) > 0 {
		return driftQuery{}, errs
	}
	return q, nil
}

func validFeatureName(s string) bool {
	return len(s) >= 1 && len(s) <= maxFeatureNameBytes && utf8.ValidString(s) && !strings.ContainsRune(s, 0)
}

// distinct validates every value and returns the distinct ones in
// first-seen order.
func distinct(vals []string, valid func(string) bool) ([]string, bool) {
	seen := make(map[string]bool, len(vals))
	var out []string
	for _, v := range vals {
		if !valid(v) {
			return nil, false
		}
		if !seen[v] {
			seen[v] = true
			out = append(out, v)
		}
	}
	return out, true
}
