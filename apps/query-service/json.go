package main

import (
	"encoding/json"
	"net/http"
)

// Error bodies follow the other services (Tasks 11/14): 400 uses
// openapi.yaml's ValidationError shape, every other error status uses
// the Error shape {"error": "..."}. Messages are fixed strings: they
// never echo submitted values, SQL errors, tenant ids or tokens.

type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type validationErrorBody struct {
	Errors []fieldError `json:"errors"`
}

type simpleErrorBody struct {
	Error string `json:"error"`
}

const (
	msgForbidden       = "forbidden"
	msgUnauthorized    = "unauthorized"
	msgVersionNotFound = "model version not found"
	msgInternal        = "internal error"
	msgDistributionNYI = "feature distribution is not implemented"
	msgTooManyPoints   = "query matches more than 10000 points; narrow the window or add feature_name/metric_type filters"
	msgMalformedQuery  = "malformed query string"
	msgInvalidUUID     = "must be a valid UUID"
	msgInvalidWindow   = "must be 1h-168h or 1d-7d (up to 90d with resolution=1d) and appear at most once"
	msgFeatureCount    = "at most 100 occurrences and 50 distinct values are allowed"
	msgFeatureValue    = "each value must be 1-256 bytes of valid UTF-8 without NUL"
	msgMetricCount     = "at most 8 occurrences are allowed"
	msgMetricValue     = "each value must be one of psi, ks, chi_squared, js_divergence, or (with resolution=1d) a concept-drift metric"
	// Task 26 (ADR-0016): the resolution parameter.
	msgInvalidResolution = "must be 5m, 1h or 1d and appear at most once"
	// Task 27 (ADR-0017): concept-drift metrics are daily values.
	msgConceptNeedsDaily = "concept-drift metrics (accuracy, f1, auc, brier, ece, macro_f1, mae, rmse, bias, label_count, cusum_*) need resolution=1d"
	// Task 28 (ADR-0018).
	msgInvalidReprocessJob = "must be a valid UUID and appear at most once"
	msgWindowWithJob       = "window cannot be combined with reprocess_job_id (the job's days are the range)"
	msgConceptWithJob      = "reprocess results hold psi, ks, chi_squared and js_divergence only"
	msgJobNotFound         = "reprocess job not found"
)

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeValidationError(w http.ResponseWriter, errs ...fieldError) {
	writeJSON(w, http.StatusBadRequest, validationErrorBody{Errors: errs})
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, simpleErrorBody{Error: message})
}
