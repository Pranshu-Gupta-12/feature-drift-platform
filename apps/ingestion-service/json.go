package main

import (
	"encoding/json"
	"net/http"
)

// fieldError / validationErrorBody mirror openapi.yaml's ValidationError
// schema ({"errors":[{"field":...,"message":...}]}) — the documented 400
// body for POST /v1/predictions. Same shape and helper names as
// apps/model-registry-service/json.go (Task 11 convention).
type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

type validationErrorBody struct {
	Errors []fieldError `json:"errors"`
}

// ingestAcceptedBody mirrors openapi.yaml's PredictionIngestAccepted.
type ingestAcceptedBody struct {
	EventID string `json:"event_id"`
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
