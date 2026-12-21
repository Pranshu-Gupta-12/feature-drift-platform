package main

import (
	"encoding/json"
	"net/http"
)

// fieldError mirrors one entry of openapi.yaml's ValidationError.errors
// array shape exactly ({field, message}).
type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

// validationErrorBody mirrors openapi.yaml's ValidationError schema
// exactly — the only error schema the contract defines, used here for
// every 400 response this service returns.
type validationErrorBody struct {
	Errors []fieldError `json:"errors"`
}

// maxBodyBytes caps every request body (r7: bodies used to be decoded
// without a limit). 1 MiB leaves room for large feature schemas.
const maxBodyBytes int64 = 1 << 20

// decodeBody decodes the JSON request body into dst, reading at most
// maxBodyBytes. A larger body is an error like malformed JSON (400).
func decodeBody(w http.ResponseWriter, r *http.Request, dst interface{}) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)
	return json.NewDecoder(r.Body).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, body interface{}) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

// writeValidationError writes a 400 response in openapi.yaml's
// ValidationError shape.
func writeValidationError(w http.ResponseWriter, errs ...fieldError) {
	writeJSON(w, http.StatusBadRequest, validationErrorBody{Errors: errs})
}

// simpleErrorBody is used for error responses openapi.yaml does not
// itself define a schema for (401/403/404/409/500) — the contract
// only fixes ValidationError's shape for 400s. A small, consistent
// {"error": "..."} envelope is used for all of these instead of plain
// text, so every error response from this service is valid JSON.
type simpleErrorBody struct {
	Error string `json:"error"`
}

func writeError(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, simpleErrorBody{Error: message})
}
