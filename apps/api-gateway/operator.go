package main

// The operator's Health page (Task 42, ADR-0040): GET /auth/operator/health.
//
// The operator runs the platform and is no role of a workspace: it is whoever
// signed in with a verified e-mail address on the list OPERATOR_EMAILS. The
// page only shows; what the operator may change stays a command on the server
// (ADR-0039). The answer names workspaces, so it is not part of the /v1
// contract, takes no API key or bearer token, and comes from platform-health,
// which nobody else can reach. No address is logged.

import (
	"errors"
	"io"
	"log"
	"net/http"
	"strings"
	"time"
)

const maxHealthAnswer = 1 << 20

type operatorPage struct {
	url    string // origin of platform-health
	token  string
	emails map[string]bool // lower case
	httpc  *http.Client
}

// newOperatorPage is nil (off) without HEALTH_URL.
func newOperatorPage(lc loginConfig) *operatorPage {
	if lc.HealthURL == "" {
		return nil
	}
	o := &operatorPage{url: lc.HealthURL, token: lc.HealthToken, emails: map[string]bool{}, httpc: &http.Client{Timeout: 5 * time.Second}}
	for _, e := range lc.OperatorEmails {
		o.emails[asciiLower(e)] = true
	}
	return o
}

// asciiLower leaves every other letter alone: no foreign letter may turn into
// one of the list's.
func asciiLower(s string) string {
	return strings.Map(func(r rune) rune {
		if r >= 'A' && r <= 'Z' {
			return r + 'a' - 'A'
		}
		return r
	}, s)
}

func (o *operatorPage) is(d *sessionData) bool {
	return o != nil && d.Email != "" && o.emails[asciiLower(d.Email)]
}

// health answers the page's question.
func (l *loginFlow) health(w http.ResponseWriter, r *http.Request) {
	if l.operator == nil {
		writeError(w, http.StatusNotFound, "not found")
		return
	}
	if r.Method != http.MethodGet {
		writeError(w, http.StatusMethodNotAllowed, "method not allowed")
		return
	}
	id, ok := sessionCookie(r)
	if !ok {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	d, err := l.current(l.ctx(r), id)
	if err != nil {
		writeError(w, http.StatusUnauthorized, "not signed in")
		return
	}
	if !l.operator.is(d) {
		writeError(w, http.StatusForbidden, "forbidden")
		return
	}
	body, err := l.operator.ask(r)
	if err != nil {
		log.Printf("api-gateway: the health service gave no answer")
		writeError(w, http.StatusServiceUnavailable, "health unavailable")
		return
	}
	w.Header().Set("Content-Type", "application/json")
	_, _ = w.Write(body)
}

func (o *operatorPage) ask(r *http.Request) ([]byte, error) {
	req, err := http.NewRequestWithContext(r.Context(), http.MethodGet, o.url+"/internal/v1/health", nil)
	if err != nil {
		return nil, err
	}
	req.Header.Set(headerAuthorization, "Bearer "+o.token)
	resp, err := o.httpc.Do(req)
	if err != nil {
		return nil, err
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return nil, errors.New("health service: status " + resp.Status)
	}
	return io.ReadAll(io.LimitReader(resp.Body, maxHealthAnswer))
}
