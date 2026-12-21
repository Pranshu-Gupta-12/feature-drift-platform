package main

import (
	"encoding/json"
	"net/http"
)

// Error bodies follow apps/model-registry-service and apps/baseline-service:
// 400 uses openapi.yaml's ValidationError shape
// ({"errors":[{"field","message"}]}); every other error status uses
// {"error":"<fixed message>"}. Messages never contain submitted values,
// SQL errors, tenant ids or token contents.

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
