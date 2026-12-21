package main

// Task 33 (ADR-0023): the alerts inbox. GET /v1/alerts lists the tenant's
// alerts newest first with their rule's context and the alert engine's
// evidence; PATCH /v1/alerts/{id} acknowledges or resolves one. RBAC uses
// the alert_rule resource (owner decision A3): read to list, update to
// change. Human credentials only (the API Gateway's routes).

import (
	"encoding/base64"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"strings"
	"time"
)

var (
	// ErrAlertNotFound covers a missing alert and another tenant's (invisible
	// under row-level security): one 404 body.
	ErrAlertNotFound = errors.New("alert-rule-service: alert not found")
	// ErrAlertResolved: a resolved alert cannot change (409).
	ErrAlertResolved = errors.New("alert-rule-service: alert already resolved")
)

const (
	msgAlertNotFound = "alert not found"
	msgAlertResolved = "alert already resolved"

	alertsDefaultLimit = 20
	alertsMaxLimit     = 100
)

// Alert is openapi.yaml's Alert: the row, its rule's context and the
// engine's evidence (0019). Nullable values are null for alerts that
// predate 0019.
type Alert struct {
	ID                  string     `json:"id"`
	AlertRuleID         string     `json:"alert_rule_id"`
	TriggeredAt         time.Time  `json:"triggered_at"`
	ResolvedAt          *time.Time `json:"resolved_at"`
	Severity            string     `json:"severity"`
	Status              string     `json:"status"`
	ModelID             string     `json:"model_id"`
	ModelVersionID      string     `json:"model_version_id"`
	FeatureName         string     `json:"feature_name"`
	MetricType          string     `json:"metric_type"`
	ThresholdAtTrigger  *float64   `json:"threshold_at_trigger"`
	ComparisonAtTrigger *string    `json:"comparison_at_trigger"`
	LastObservedValue   *float64   `json:"last_observed_value"`
	BreachCount         int        `json:"breach_count"`
	FirstWindowStart    *time.Time `json:"first_window_start"`
	LastWindowStart     *time.Time `json:"last_window_start"`
}

// AlertList is openapi.yaml's AlertList.
type AlertList struct {
	Alerts     []Alert `json:"alerts"`
	NextCursor string  `json:"next_cursor,omitempty"`
}

// AlertFilter is the validated query of GET /v1/alerts. Empty strings and
// nil times mean "no filter".
type AlertFilter struct {
	ModelID, ModelVersionID, Severity, Status string
	From, To                                  *time.Time
	Limit                                     int
	After                                     *alertCursor
}

// alertCursor is the position after the last alert of a page: (triggered_at,
// id) in the newest-first order.
type alertCursor struct {
	TriggeredAt time.Time
	ID          string
}

func (c alertCursor) encode() string {
	return base64.RawURLEncoding.EncodeToString([]byte(strconv.FormatInt(c.TriggeredAt.UnixNano(), 10) + "." + c.ID))
}

func decodeAlertCursor(s string) (*alertCursor, bool) {
	if s == "" {
		return nil, true
	}
	if len(s) > 128 {
		return nil, false
	}
	raw, err := base64.RawURLEncoding.DecodeString(s)
	if err != nil {
		return nil, false
	}
	ns, id, ok := strings.Cut(string(raw), ".")
	if !ok || !isValidUUID(id) {
		return nil, false
	}
	n, err := strconv.ParseInt(ns, 10, 64)
	if err != nil || n <= 0 {
		return nil, false
	}
	return &alertCursor{TriggeredAt: time.Unix(0, n).UTC(), ID: id}, true
}

var (
	alertSeverities = map[string]bool{"warning": true, "critical": true}
	alertStatuses   = map[string]bool{"new": true, "escalated": true, "acknowledged": true, "resolved": true}
)

// parseAlertFilter validates the query; every parameter may appear at most
// once. Unknown parameters are ignored, as on the other list operations.
func parseAlertFilter(q url.Values) (AlertFilter, *fieldError) {
	f := AlertFilter{Limit: alertsDefaultLimit}
	one := func(name string) (string, bool, *fieldError) {
		vs, ok := q[name]
		if !ok {
			return "", false, nil
		}
		if len(vs) != 1 {
			return "", false, &fieldError{Field: name, Message: name + " may appear at most once"}
		}
		return vs[0], true, nil
	}
	for _, name := range []string{"model_id", "model_version_id"} {
		v, ok, fe := one(name)
		if fe != nil {
			return f, fe
		}
		if ok && !isValidUUID(v) {
			return f, &fieldError{Field: name, Message: name + " must be a valid UUID"}
		}
		if name == "model_id" {
			f.ModelID = v
		} else {
			f.ModelVersionID = v
		}
	}
	if v, ok, fe := one("severity"); fe != nil {
		return f, fe
	} else if ok {
		if !alertSeverities[v] {
			return f, &fieldError{Field: "severity", Message: "severity must be warning or critical"}
		}
		f.Severity = v
	}
	if v, ok, fe := one("status"); fe != nil {
		return f, fe
	} else if ok {
		if !alertStatuses[v] {
			return f, &fieldError{Field: "status", Message: "status must be new, escalated, acknowledged or resolved"}
		}
		f.Status = v
	}
	for _, name := range []string{"from", "to"} {
		v, ok, fe := one(name)
		if fe != nil {
			return f, fe
		}
		if !ok {
			continue
		}
		ts, err := time.Parse(time.RFC3339Nano, v)
		if err != nil {
			return f, &fieldError{Field: name, Message: name + " must be an RFC 3339 date-time"}
		}
		ts = ts.UTC()
		if name == "from" {
			f.From = &ts
		} else {
			f.To = &ts
		}
	}
	if f.From != nil && f.To != nil && !f.From.Before(*f.To) {
		return f, &fieldError{Field: "to", Message: "to must be after from"}
	}
	if v, ok, fe := one("limit"); fe != nil {
		return f, &fieldError{Field: "limit", Message: "limit must be an integer 1-100, at most once"}
	} else if ok {
		n, err := strconv.Atoi(v)
		if err != nil || n < 1 || n > alertsMaxLimit || !decimalPattern.MatchString(v) {
			return f, &fieldError{Field: "limit", Message: "limit must be an integer 1-100, at most once"}
		}
		f.Limit = n
	}
	if v, _, fe := one("cursor"); fe != nil {
		return f, &fieldError{Field: "cursor", Message: "cursor is not valid"}
	} else {
		c, ok := decodeAlertCursor(v)
		if !ok {
			return f, &fieldError{Field: "cursor", Message: "cursor is not valid"}
		}
		f.After = c
	}
	return f, nil
}

// alertUpdateBody is openapi.yaml's AlertUpdateRequest.
type alertUpdateBody struct {
	Status *string `json:"status"`
}

func validateAlertUpdate(raw []byte) (string, []fieldError) {
	var b alertUpdateBody
	if fe := decodeStrict(raw, &b, nil); fe != nil {
		return "", []fieldError{*fe}
	}
	if b.Status == nil || (*b.Status != "acknowledged" && *b.Status != "resolved") {
		return "", []fieldError{{Field: "status", Message: "status must be acknowledged or resolved"}}
	}
	return *b.Status, nil
}

// ListAlerts handles GET /v1/alerts.
func (h *handlers) ListAlerts(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.begin(w, r, actionRead)
	if !ok {
		return
	}
	f, fe := parseAlertFilter(r.URL.Query())
	if fe != nil {
		writeValidationError(w, *fe)
		return
	}
	if !h.tenantOK(w, p, "list alerts") {
		return
	}
	alerts, next, err := h.repo.ListAlerts(r.Context(), p.TenantID, f)
	if err != nil {
		h.fail(w, "list alerts", err, msgAlertNotFound)
		return
	}
	out := AlertList{Alerts: alerts}
	if out.Alerts == nil {
		out.Alerts = []Alert{}
	}
	if next != nil {
		out.NextCursor = next.encode()
	}
	writeJSON(w, http.StatusOK, out)
}

// UpdateAlert handles PATCH /v1/alerts/{id}.
func (h *handlers) UpdateAlert(w http.ResponseWriter, r *http.Request) {
	p, ids, ok := h.begin(w, r, actionUpdate, "id")
	if !ok {
		return
	}
	raw, fe := readBody(w, r)
	if fe != nil {
		writeValidationError(w, *fe)
		return
	}
	status, errs := validateAlertUpdate(raw)
	if len(errs) > 0 {
		writeValidationError(w, errs...)
		return
	}
	if !h.tenantOK(w, p, "update alert") {
		return
	}
	a, err := h.repo.UpdateAlert(r.Context(), p, ids[0], status)
	switch {
	case errors.Is(err, ErrAlertNotFound):
		writeError(w, http.StatusNotFound, msgAlertNotFound)
	case errors.Is(err, ErrAlertResolved):
		writeError(w, http.StatusConflict, msgAlertResolved)
	case err != nil:
		h.fail(w, "update alert", err, msgAlertNotFound)
	default:
		writeJSON(w, http.StatusOK, a)
	}
}
