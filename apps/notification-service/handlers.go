package main

// Channel API (approved scope §5): POST /v1/notification-channels,
// POST /v1/notification-channels/{id}/verify and
// DELETE /v1/notification-channels/{id} (and since Task 44
// GET /v1/notification-channels, list.go), behind the shared OIDC
// middleware and the RBAC resource notification_channel (OD-4 = C: Owner
// and Admin only).
//
// Order in every handler: principal (401) → RBAC (403, before any SQL) →
// path UUID (400) → body validation (400) → repository. The tenant comes
// only from the verified OIDC principal. Not-found and other-tenant
// resources give the identical 404. No network I/O ever happens inside a
// database transaction: verification sends run between Tx V1/E1 and
// Tx V2/E2.

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"strings"
	"time"
	"unicode/utf8"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const (
	// authMethodOIDC is the AuthMethod set by OIDCAuthenticator; API keys
	// ("api_key") are not accepted (approved scope §4.2).
	authMethodOIDC = "oidc"

	actionCreate = "create"
	actionUpdate = "update"
	actionDelete = "delete"

	maxBodyBytes int64 = 8 << 10

	msgNotFound       = "notification channel not found"
	msgInternal       = "internal error"
	msgNotImplemented = "channel type not implemented in this phase"
	msgDisabled       = "notification channel is disabled"
	msgTooSoon        = "a verification code was sent less than 60 seconds ago"
)

// authorizer is satisfied by *rbacpolicy.Policy.
type authorizer interface {
	Authorize(role, resource, action string) bool
}

type webhookSender interface {
	Send(ctx context.Context, req delivery.WebhookRequest) delivery.Result
}

type mailSender interface {
	Send(ctx context.Context, msg delivery.EmailMessage) delivery.Result
}

// slackSender sends the one Slack verification message (Task 21).
type slackSender interface {
	Send(ctx context.Context, webhookURL, text string) delivery.Result
}

type handlers struct {
	repo    *repository
	rbac    authorizer
	keys    *delivery.Keyring
	egress  delivery.EgressPolicy
	webhook webhookSender
	mail    mailSender
	slack   slackSender
	log     *slog.Logger
	now     func() time.Time
}

// ---- JSON bodies ----

type fieldError struct {
	Field   string `json:"field"`
	Message string `json:"message"`
}

func writeJSON(w http.ResponseWriter, status int, body any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(body)
}

func writeValidation(w http.ResponseWriter, errs ...fieldError) {
	writeJSON(w, http.StatusBadRequest, map[string][]fieldError{"errors": errs})
}

func writeError(w http.ResponseWriter, status int, msg string) {
	writeJSON(w, status, map[string]string{"error": msg})
}

// writeVerificationFailed: 422 with a coarse class only. Blocked and
// unreachable destinations are deliberately merged so the response is not
// an internal-address oracle.
func writeVerificationFailed(w http.ResponseWriter, reason string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": "verification_failed", "reason": reason})
}

func writeCodeError(w http.ResponseWriter, code string) {
	writeJSON(w, http.StatusUnprocessableEntity, map[string]string{"error": code})
}

// ---- common steps ----

func (h *handlers) begin(w http.ResponseWriter, r *http.Request, action string, withID bool) (*authmiddleware.Principal, string, bool) {
	p, ok := authmiddleware.FromContext(r.Context())
	if !ok || p == nil || p.AuthMethod != authMethodOIDC {
		writeError(w, http.StatusUnauthorized, "unauthorized")
		return nil, "", false
	}
	if !h.rbac.Authorize(p.Role, channelResource, action) {
		writeError(w, http.StatusForbidden, "forbidden")
		return nil, "", false
	}
	id := ""
	if withID {
		id = strings.ToLower(r.PathValue("id"))
		if !delivery.IsUUID(id) {
			writeValidation(w, fieldError{Field: "id", Message: "id must be a valid UUID"})
			return nil, "", false
		}
	}
	if !delivery.IsUUID(p.TenantID) {
		h.log.Error("request rejected: malformed tenant claim", "event", "api_error", "error", "malformed tenant claim")
		writeError(w, http.StatusInternalServerError, msgInternal)
		return nil, "", false
	}
	return p, id, true
}

func (h *handlers) fail(w http.ResponseWriter, op string, err error) {
	switch {
	case errors.Is(err, errChannelNotFound):
		writeError(w, http.StatusNotFound, msgNotFound)
	case errors.Is(err, errChannelDisabled):
		writeError(w, http.StatusConflict, "channel_disabled")
	default:
		h.log.Error("request failed", "event", "api_error", "operation", op, "error", errorClass(err))
		writeError(w, http.StatusInternalServerError, msgInternal)
	}
}

// readJSON reads at most 8 KiB of UTF-8 and decodes exactly one object
// with no unknown fields. An empty body decodes to the zero value when
// allowEmpty is set.
func readJSON(w http.ResponseWriter, r *http.Request, dst any, allowEmpty bool) *fieldError {
	raw, err := io.ReadAll(http.MaxBytesReader(w, r.Body, maxBodyBytes))
	if err != nil {
		var mb *http.MaxBytesError
		if errors.As(err, &mb) {
			return &fieldError{Field: "body", Message: "request body is too large"}
		}
		return &fieldError{Field: "body", Message: "request body must be a JSON object"}
	}
	if !utf8.Valid(raw) {
		return &fieldError{Field: "body", Message: "request body must be valid UTF-8"}
	}
	t := bytes.TrimSpace(raw)
	if len(t) == 0 {
		if allowEmpty {
			return nil
		}
		return &fieldError{Field: "body", Message: "request body is required"}
	}
	if t[0] != '{' {
		return &fieldError{Field: "body", Message: "request body must be a JSON object"}
	}
	// A client-supplied tenant is never used; reject it explicitly.
	var probe map[string]json.RawMessage
	if err := json.Unmarshal(t, &probe); err != nil {
		return &fieldError{Field: "body", Message: "request body must be a JSON object"}
	}
	if _, ok := probe["tenant_id"]; ok {
		return &fieldError{Field: "tenant_id", Message: "tenant_id must not be supplied; the tenant comes from the authenticated principal"}
	}
	dec := json.NewDecoder(bytes.NewReader(t))
	dec.DisallowUnknownFields()
	if err := dec.Decode(dst); err != nil {
		return &fieldError{Field: "body", Message: "request body has an unknown field or a value of the wrong type"}
	}
	if dec.More() {
		return &fieldError{Field: "body", Message: "request body must contain exactly one JSON object"}
	}
	return nil
}

func newUUIDv4() (string, error) {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		return "", err
	}
	b[6] = b[6]&0x0f | 0x40
	b[8] = b[8]&0x3f | 0x80
	return fmt.Sprintf("%x-%x-%x-%x-%x", b[0:4], b[4:6], b[6:8], b[8:10], b[10:16]), nil
}

// ---- POST /v1/notification-channels ----

type createRequest struct {
	Type   *string         `json:"type"`
	Config json.RawMessage `json:"config"`
}

type createdView struct {
	channelView
	SigningSecret string `json:"signing_secret,omitempty"`
}

func (h *handlers) Create(w http.ResponseWriter, r *http.Request) {
	p, _, ok := h.begin(w, r, actionCreate, false)
	if !ok {
		return
	}
	var req createRequest
	if fe := readJSON(w, r, &req, false); fe != nil {
		writeValidation(w, *fe)
		return
	}
	if req.Type == nil {
		writeValidation(w, fieldError{Field: "type", Message: "type is required"})
		return
	}
	switch *req.Type {
	case typeEmail, typeWebhook, typeSlack, typePagerDuty:
	default:
		writeValidation(w, fieldError{Field: "type", Message: "type must be one of email, webhook, slack, pagerduty"})
		return
	}
	cfg, credential, fe := h.validateConfig(*req.Type, req.Config)
	if fe != nil {
		writeValidation(w, *fe)
		return
	}
	id, err := newUUIDv4()
	if err != nil {
		h.fail(w, "create", err)
		return
	}
	c := &channel{ID: id, TenantID: strings.ToLower(p.TenantID), Type: *req.Type, Config: cfg}
	var secret string
	switch c.Type {
	case typeWebhook:
		if secret, err = delivery.NewSigningSecret(); err != nil {
			h.fail(w, "create", err)
			return
		}
		if c.SecretCiphertext, c.SecretKeyID, err = h.keys.Seal(c.TenantID, c.ID, []byte(secret)); err != nil {
			h.fail(w, "create", err)
			return
		}
	case typeSlack, typePagerDuty:
		// Task 21: the Slack URL / PagerDuty routing key is the credential.
		// It is sealed like the webhook secret and never returned.
		if c.SecretCiphertext, c.SecretKeyID, err = h.keys.Seal(c.TenantID, c.ID, []byte(credential)); err != nil {
			h.fail(w, "create", err)
			return
		}
	}
	// Tx C. The secret is disclosed only after COMMIT; on any failure it is
	// discarded and never returned.
	if err := h.repo.Create(r.Context(), p, c); err != nil {
		h.fail(w, "create", err)
		return
	}
	h.log.Info("notification channel created", "event", "channel_created", "tenant_id", c.TenantID, "channel_id", c.ID, "channel_type", c.Type)
	w.Header().Set("Cache-Control", "no-store")
	writeJSON(w, http.StatusCreated, createdView{channelView: c.view(), SigningSecret: secret})
}

// validateConfig checks the per-type config and returns the stored config
// and, for slack and pagerduty, the credential to seal (never stored in
// config, never echoed in an error message).
func (h *handlers) validateConfig(typ string, raw json.RawMessage) (channelConfig, string, *fieldError) {
	if len(bytes.TrimSpace(raw)) == 0 || bytes.Equal(bytes.TrimSpace(raw), []byte("null")) {
		return channelConfig{}, "", &fieldError{Field: "config", Message: "config is required"}
	}
	var m map[string]json.RawMessage
	if err := json.Unmarshal(raw, &m); err != nil {
		return channelConfig{}, "", &fieldError{Field: "config", Message: "config must be a JSON object"}
	}
	key := "recipient"
	switch typ {
	case typeWebhook:
		key = "url"
	case typeSlack:
		key = "webhook_url"
	case typePagerDuty:
		key = "routing_key"
	}
	if len(m) != 1 {
		return channelConfig{}, "", &fieldError{Field: "config", Message: "config must contain exactly the key " + key}
	}
	v, ok := m[key]
	var s string
	if !ok || json.Unmarshal(v, &s) != nil {
		return channelConfig{}, "", &fieldError{Field: "config." + key, Message: key + " must be a string"}
	}
	switch typ {
	case typeEmail:
		if !delivery.ValidateRecipient(s) {
			return channelConfig{}, "", &fieldError{Field: "config.recipient", Message: "recipient must be exactly one email address of at most 254 characters"}
		}
		return channelConfig{Recipient: s}, "", nil
	case typeSlack:
		if _, err := h.egress.ValidateSlackURL(s); err != nil {
			return channelConfig{}, "", &fieldError{Field: "config.webhook_url", Message: "webhook_url must be a Slack incoming-webhook URL: https://hooks.slack.com/services/..., without port, user information, query or fragment, at most 2048 characters"}
		}
		return channelConfig{URLHost: delivery.SlackURLHost(s)}, s, nil
	case typePagerDuty:
		if !delivery.ValidateRoutingKey(s) {
			return channelConfig{}, "", &fieldError{Field: "config.routing_key", Message: "routing_key must be a PagerDuty Events API v2 integration key: exactly 32 printable ASCII characters without whitespace"}
		}
		return channelConfig{}, s, nil
	}
	if _, err := h.egress.ValidateURL(s); err != nil {
		return channelConfig{}, "", &fieldError{Field: "config.url", Message: "url must be an https URL on an allowed port, without user information or fragment, at most 2048 characters, to a public host"}
	}
	return channelConfig{URL: s}, "", nil
}

// ---- POST /v1/notification-channels/{id}/verify ----

type verifyRequest struct {
	Code *string `json:"code"`
	// Task 21: the deliberate per-type verify bodies (§8.1). Each is
	// accepted only for its own type and only with the value true.
	SendTestMessage            *bool `json:"send_test_message"`
	AdministrativeConfirmation *bool `json:"administrative_confirmation"`
}

// msgUnknownField is Task 20's body error text, reused unchanged when an
// email or webhook verify carries a Task 21 key.
const msgUnknownField = "request body has an unknown field or a value of the wrong type"

func (h *handlers) Verify(w http.ResponseWriter, r *http.Request) {
	p, id, ok := h.begin(w, r, actionUpdate, true)
	if !ok {
		return
	}
	var req verifyRequest
	if fe := readJSON(w, r, &req, true); fe != nil {
		writeValidation(w, *fe)
		return
	}
	// Tx V1.
	c, err := h.repo.Load(r.Context(), p, id)
	if err != nil {
		h.fail(w, "verify", err)
		return
	}
	if c.DisabledAt != nil {
		writeError(w, http.StatusConflict, "channel_disabled")
		return
	}
	if (c.Type == typeEmail || c.Type == typeWebhook) && (req.SendTestMessage != nil || req.AdministrativeConfirmation != nil) {
		writeValidation(w, fieldError{Field: "body", Message: msgUnknownField})
		return
	}
	switch c.Type {
	case typeWebhook:
		if req.Code != nil {
			writeValidation(w, fieldError{Field: "code", Message: "code applies to email channels only"})
			return
		}
		if c.Verified {
			writeJSON(w, http.StatusOK, c.view())
			return
		}
		h.verifyWebhook(w, r, p, c)
	case typeEmail:
		if c.Verified {
			writeJSON(w, http.StatusOK, c.view())
			return
		}
		if req.Code == nil {
			h.sendEmailCode(w, r, p, c)
			return
		}
		h.confirmEmailCode(w, r, p, c, *req.Code)
	case typeSlack:
		if req.Code != nil || req.AdministrativeConfirmation != nil || req.SendTestMessage == nil || !*req.SendTestMessage {
			writeValidation(w, fieldError{Field: "send_test_message", Message: `slack channels are verified only with the body {"send_test_message": true}`})
			return
		}
		if c.Verified {
			writeJSON(w, http.StatusOK, c.view())
			return
		}
		h.verifySlack(w, r, p, c)
	case typePagerDuty:
		if req.Code != nil || req.SendTestMessage != nil || req.AdministrativeConfirmation == nil || !*req.AdministrativeConfirmation {
			writeValidation(w, fieldError{Field: "administrative_confirmation", Message: `pagerduty channels are verified only with the body {"administrative_confirmation": true}`})
			return
		}
		if c.Verified {
			writeJSON(w, http.StatusOK, c.view())
			return
		}
		h.confirmPagerDuty(w, r, p, c)
	default:
		writeError(w, http.StatusNotImplemented, msgNotImplemented)
	}
}

// verifySlack sends exactly one fixed test message (OD-5 S A) with no
// transaction open, then records the result in a separate transaction
// (Tx V2). It is never retried: one request causes at most one message.
func (h *handlers) verifySlack(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel) {
	secret, err := h.keys.Open(c.SecretKeyID, c.SecretCiphertext, c.TenantID, c.ID)
	if err != nil {
		h.log.Error("slack webhook URL unavailable", "event", "notification_secret_error", "tenant_id", c.TenantID, "channel_id", c.ID, "channel_type", c.Type)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}
	res := h.slack.Send(r.Context(), string(secret), delivery.SlackVerificationText)
	if res.Outcome != delivery.Delivered {
		h.log.Info("slack verification failed", "event", "channel_verification_failed", "tenant_id", c.TenantID, "channel_id", c.ID,
			"channel_type", c.Type, "result_code", res.Code)
		writeVerificationFailed(w, verificationClass(res))
		return
	}
	h.markVerified(w, r, p, c)
}

// confirmPagerDuty records the administrative confirmation (OD-5 P1).
// PagerDuty channel verification is an administrative confirmation by a
// tenant Owner or Admin. FDDP sends nothing to PagerDuty when the channel
// is verified, and does not check that the routing key is valid or that the
// PagerDuty service exists or notifies anyone.
func (h *handlers) confirmPagerDuty(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel) {
	h.markVerified(w, r, p, c)
}

func (h *handlers) markVerified(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel) {
	nc, changed, err := h.repo.MarkVerified(r.Context(), p, c.ID)
	if err != nil {
		h.fail(w, "verify", err)
		return
	}
	if nc.DisabledAt != nil {
		writeError(w, http.StatusConflict, "channel_disabled")
		return
	}
	if changed {
		h.log.Info("notification channel verified", "event", "channel_verified", "tenant_id", c.TenantID, "channel_id", c.ID, "channel_type", c.Type)
	}
	writeJSON(w, http.StatusOK, nc.view())
}

// verificationBody is the §5.4 webhook body of a verification delivery.
type verificationBody struct {
	SchemaVersion          int      `json:"schema_version"`
	NotificationID         string   `json:"notification_id"`
	EventID                string   `json:"event_id"`
	AlertID                *string  `json:"alert_id"`
	AlertRuleID            *string  `json:"alert_rule_id"`
	ModelID                *string  `json:"model_id"`
	ModelVersionID         *string  `json:"model_version_id"`
	FeatureName            *string  `json:"feature_name"`
	MetricType             *string  `json:"metric_type"`
	Threshold              *float64 `json:"threshold"`
	ObservedValue          *float64 `json:"observed_value"`
	ConsecutiveBreachCount *int     `json:"consecutive_breach_count"`
	Severity               *string  `json:"severity"`
	Status                 *string  `json:"status"`
	OccurredAt             string   `json:"occurred_at"`
	Test                   bool     `json:"test"`
}

func verificationClass(res delivery.Result) string {
	switch res.Code {
	case "timeout":
		return "timeout"
	case "http_3xx_redirect", "http_4xx", "http_408", "http_429", "http_5xx":
		return "rejected"
	default:
		return "unreachable_or_blocked"
	}
}

func (h *handlers) verifyWebhook(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel) {
	secret, err := h.keys.Open(c.SecretKeyID, c.SecretCiphertext, c.TenantID, c.ID)
	if err != nil {
		h.log.Error("signing secret unavailable", "event", "notification_secret_error", "tenant_id", c.TenantID, "channel_id", c.ID)
		writeError(w, http.StatusInternalServerError, msgInternal)
		return
	}
	nid, _ := newUUIDv4()
	eid, _ := newUUIDv4()
	// The §5.4 body with every key present: alert fields are null in a
	// test delivery, so receivers can parse one schema.
	body, _ := json.Marshal(verificationBody{SchemaVersion: 1, NotificationID: nid, EventID: eid,
		OccurredAt: h.now().UTC().Format(time.RFC3339), Test: true})
	// No transaction is open here.
	res := h.webhook.Send(r.Context(), delivery.WebhookRequest{URL: c.Config.URL, Secret: secret, Body: body,
		NotificationID: nid, EventID: eid, Attempt: 1})
	if res.Outcome != delivery.Delivered {
		h.log.Info("webhook verification failed", "event", "channel_verification_failed", "tenant_id", c.TenantID, "channel_id", c.ID, "result_code", res.Code)
		writeVerificationFailed(w, verificationClass(res))
		return
	}
	// Tx V2.
	nc, changed, err := h.repo.MarkVerified(r.Context(), p, c.ID)
	if err != nil {
		h.fail(w, "verify", err)
		return
	}
	if nc.DisabledAt != nil {
		writeError(w, http.StatusConflict, "channel_disabled")
		return
	}
	if changed {
		h.log.Info("notification channel verified", "event", "channel_verified", "tenant_id", c.TenantID, "channel_id", c.ID)
	}
	writeJSON(w, http.StatusOK, nc.view())
}

func (h *handlers) sendEmailCode(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel) {
	code, err := delivery.NewVerificationCode()
	if err != nil {
		h.fail(w, "verify", err)
		return
	}
	// Tx E1: only the keyed hash is stored.
	nc, err := h.repo.StartEmailCode(r.Context(), p, c.ID, func(ch *channel) []byte { return h.keys.HashCode(ch.TenantID, ch.ID, code) })
	switch {
	case errors.Is(err, errResendTooSoon):
		writeError(w, http.StatusTooManyRequests, msgTooSoon)
		return
	case err != nil:
		h.fail(w, "verify", err)
		return
	case nc.Verified:
		writeJSON(w, http.StatusOK, nc.view())
		return
	}
	nid, _ := newUUIDv4()
	// No transaction is open here.
	res := h.mail.Send(r.Context(), delivery.EmailMessage{
		To:             c.Config.Recipient,
		Subject:        "[FDDP] Notification channel verification code",
		Body:           "Your FDDP notification channel verification code is: " + code + "\nIt expires in 15 minutes.\nChannel: " + c.ID + "\n",
		MessageIDLocal: nid, Date: h.now(),
	})
	if res.Outcome != delivery.Delivered {
		// §7.1: any failed code send answers unreachable_or_blocked; the
		// stored code becomes unusable when it expires.
		h.log.Info("verification code not sent", "event", "channel_verification_failed", "tenant_id", c.TenantID, "channel_id", c.ID, "result_code", res.Code)
		writeVerificationFailed(w, "unreachable_or_blocked")
		return
	}
	h.log.Info("verification code sent", "event", "channel_code_sent", "tenant_id", c.TenantID, "channel_id", c.ID)
	writeJSON(w, http.StatusAccepted, map[string]string{"status": "code_sent"})
}

func (h *handlers) confirmEmailCode(w http.ResponseWriter, r *http.Request, p *authmiddleware.Principal, c *channel, raw string) {
	code := delivery.NormalizeCode(raw)
	nc, err := h.repo.ConfirmEmailCode(r.Context(), p, c.ID, func(ch *channel) bool {
		return h.keys.CheckCode(ch.CodeHash, ch.TenantID, ch.ID, code)
	})
	switch {
	case errors.Is(err, errInvalidCode):
		writeCodeError(w, "invalid_code")
	case errors.Is(err, errCodeExhausted):
		writeCodeError(w, "code_exhausted")
	case errors.Is(err, errCodeExpired):
		writeCodeError(w, "code_expired")
	case errors.Is(err, errNoPendingCode):
		writeCodeError(w, "no_pending_code")
	case err != nil:
		h.fail(w, "verify", err)
	default:
		if nc.Verified {
			h.log.Info("notification channel verified", "event", "channel_verified", "tenant_id", c.TenantID, "channel_id", c.ID)
		}
		writeJSON(w, http.StatusOK, nc.view())
	}
}

// ---- DELETE /v1/notification-channels/{id} ----

func (h *handlers) Disable(w http.ResponseWriter, r *http.Request) {
	p, id, ok := h.begin(w, r, actionDelete, true)
	if !ok {
		return
	}
	changed, err := h.repo.Disable(r.Context(), p, id)
	if err != nil {
		h.fail(w, "disable", err)
		return
	}
	if changed {
		h.log.Info("notification channel disabled", "event", "channel_disabled", "tenant_id", strings.ToLower(p.TenantID), "channel_id", id)
	}
	w.WriteHeader(http.StatusNoContent)
}

// newServer registers exactly the four channel operations behind the
// shared auth middleware.
func newServer(h *handlers, auth authmiddleware.Authenticator) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /v1/notification-channels", h.List)
	mux.HandleFunc("POST /v1/notification-channels", h.Create)
	mux.HandleFunc("POST /v1/notification-channels/{id}/verify", h.Verify)
	mux.HandleFunc("DELETE /v1/notification-channels/{id}", h.Disable)
	return authmiddleware.Middleware(auth)(mux)
}
