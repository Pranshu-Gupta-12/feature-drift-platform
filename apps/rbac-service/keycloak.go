package main

// The Keycloak admin client (Task 34, ADR-0024, U2). Keycloak keeps the
// login and the password; tenant_id and role are admin-only user
// attributes (ADR-0014 L3) that its mappers put into every token. This
// client, a confidential client with a service account allowed only to
// view and manage users, copies the users table's tenant and role into
// those attributes, clears them on removal and ends the person's Keycloak
// sessions. No token, secret or attribute value is logged.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"strings"
	"sync"
	"time"
)

const (
	attrTenant = "tenant_id"
	attrRole   = "role"
	// maxKeycloakBody bounds every Keycloak response read.
	maxKeycloakBody = 1 << 20
)

// identityAdmin is what the handlers need from the identity provider.
type identityAdmin interface {
	// SetMembership sets the person's tenant and role attributes.
	SetMembership(ctx context.Context, subject, tenantID, role string) error
	// UpdateRoleIfCurrent sets the role only while the person's tenant
	// attribute is tenantID (they may be signed in to another tenant).
	UpdateRoleIfCurrent(ctx context.Context, subject, tenantID, role string) error
	// RevokeIfCurrent clears tenant and role and ends the person's
	// sessions, only while their tenant attribute is tenantID.
	RevokeIfCurrent(ctx context.Context, subject, tenantID string) error
}

type keycloakAdmin struct {
	base         string // http(s)://host[:port], no trailing slash
	realm        string
	clientID     string
	clientSecret string
	httpc        *http.Client
	now          func() time.Time

	mu      sync.Mutex
	token   string
	expires time.Time
}

func keycloakFromEnv() (*keycloakAdmin, error) {
	base := strings.TrimRight(os.Getenv("KEYCLOAK_URL"), "/")
	realm := os.Getenv("KEYCLOAK_REALM")
	id, secret := os.Getenv("KEYCLOAK_CLIENT_ID"), os.Getenv("KEYCLOAK_CLIENT_SECRET")
	if base == "" || realm == "" || id == "" || secret == "" {
		return nil, errors.New("KEYCLOAK_URL, KEYCLOAK_REALM, KEYCLOAK_CLIENT_ID and KEYCLOAK_CLIENT_SECRET are required")
	}
	u, err := url.Parse(base)
	if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || u.RawQuery != "" {
		return nil, errors.New("KEYCLOAK_URL must be an http(s) URL without a query")
	}
	return newKeycloakAdmin(base, realm, id, secret, &http.Client{Timeout: 10 * time.Second}), nil
}

func newKeycloakAdmin(base, realm, clientID, secret string, httpc *http.Client) *keycloakAdmin {
	return &keycloakAdmin{base: base, realm: realm, clientID: clientID, clientSecret: secret, httpc: httpc, now: time.Now}
}

var errKCNotFound = errors.New("keycloak: user not found")

// accessToken returns a cached service-account token (client credentials),
// renewed 30 s before it expires.
func (k *keycloakAdmin) accessToken(ctx context.Context) (string, error) {
	k.mu.Lock()
	defer k.mu.Unlock()
	if k.token != "" && k.now().Before(k.expires) {
		return k.token, nil
	}
	form := url.Values{"grant_type": {"client_credentials"}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost,
		k.base+"/realms/"+url.PathEscape(k.realm)+"/protocol/openid-connect/token", strings.NewReader(form.Encode()))
	if err != nil {
		return "", err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(url.QueryEscape(k.clientID), url.QueryEscape(k.clientSecret))
	resp, err := k.httpc.Do(req)
	if err != nil {
		return "", fmt.Errorf("%w: token request failed (unreachable)", ErrIdentity)
	}
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("%w: token request answered %d%s", ErrIdentity, resp.StatusCode, kcErrorCode(resp.Body))
	}
	var t struct {
		AccessToken string `json:"access_token"`
		ExpiresIn   int    `json:"expires_in"`
	}
	if err := json.NewDecoder(io.LimitReader(resp.Body, maxKeycloakBody)).Decode(&t); err != nil || t.AccessToken == "" {
		return "", fmt.Errorf("%w: malformed token response", ErrIdentity)
	}
	k.token = t.AccessToken
	k.expires = k.now().Add(time.Duration(t.ExpiresIn)*time.Second - 30*time.Second)
	return k.token, nil
}

func (k *keycloakAdmin) userURL(subject string) (string, error) {
	if !subjectPattern.MatchString(subject) {
		return "", fmt.Errorf("%w: malformed subject", ErrIdentity)
	}
	return k.base + "/admin/realms/" + url.PathEscape(k.realm) + "/users/" + url.PathEscape(subject), nil
}

// kcErrorCode is Keycloak's error code from an error body ("error" or
// "errorMessage"), reduced to letters, digits and . _ - : and at most 80
// characters, as " (<code>)"; empty when there is none. Keycloak's codes
// name the failure (for example "unauthorized_client" or
// "error-user-attribute-read-only"), never a value, secret or token.
func kcErrorCode(body io.Reader) string {
	var e struct {
		Error        string `json:"error"`
		ErrorMessage string `json:"errorMessage"`
	}
	if json.NewDecoder(io.LimitReader(body, 8<<10)).Decode(&e) != nil {
		return ""
	}
	code := e.Error
	if code == "" {
		code = e.ErrorMessage
	}
	var b strings.Builder
	for _, r := range code {
		if b.Len() >= 80 {
			break
		}
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || strings.ContainsRune("._-: ", r) {
			b.WriteRune(r)
		}
	}
	if b.Len() == 0 {
		return ""
	}
	return " (" + b.String() + ")"
}

// call sends one admin request; out (if not nil) receives the JSON body.
// op names the step in errors ("get user", "update user", "sign out").
func (k *keycloakAdmin) call(ctx context.Context, op, method, u string, in, out any) error {
	tok, err := k.accessToken(ctx)
	if err != nil {
		return err
	}
	var body io.Reader
	if in != nil {
		b, err := json.Marshal(in)
		if err != nil {
			return err
		}
		body = strings.NewReader(string(b))
	}
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return err
	}
	req.Header.Set("Authorization", "Bearer "+tok)
	if in != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := k.httpc.Do(req)
	if err != nil {
		return fmt.Errorf("%w: %s: %s request failed", ErrIdentity, op, method)
	}
	defer resp.Body.Close()
	switch {
	case resp.StatusCode == http.StatusNotFound:
		return errKCNotFound
	case resp.StatusCode < 200 || resp.StatusCode > 299:
		return fmt.Errorf("%w: %s: %s answered %d%s", ErrIdentity, op, method, resp.StatusCode, kcErrorCode(resp.Body))
	}
	if out != nil {
		if err := json.NewDecoder(io.LimitReader(resp.Body, maxKeycloakBody)).Decode(out); err != nil {
			return fmt.Errorf("%w: %s: malformed response", ErrIdentity, op)
		}
	}
	return nil
}

// getUser reads the full user representation (kept as raw JSON fields so
// a PUT sends back everything Keycloak returned, changed attributes only).
func (k *keycloakAdmin) getUser(ctx context.Context, subject string) (string, map[string]json.RawMessage, map[string][]string, error) {
	u, err := k.userURL(subject)
	if err != nil {
		return "", nil, nil, err
	}
	rep := map[string]json.RawMessage{}
	if err := k.call(ctx, "get user", http.MethodGet, u, nil, &rep); err != nil {
		return "", nil, nil, err
	}
	attrs := map[string][]string{}
	if raw, ok := rep["attributes"]; ok && len(raw) > 0 && string(raw) != "null" {
		if err := json.Unmarshal(raw, &attrs); err != nil {
			return "", nil, nil, fmt.Errorf("%w: malformed attributes", ErrIdentity)
		}
	}
	return u, rep, attrs, nil
}

func (k *keycloakAdmin) putAttributes(ctx context.Context, u string, rep map[string]json.RawMessage, attrs map[string][]string) error {
	raw, err := json.Marshal(attrs)
	if err != nil {
		return err
	}
	rep["attributes"] = raw
	return k.call(ctx, "update user", http.MethodPut, u, rep, nil)
}

func first(attrs map[string][]string, name string) string {
	if v := attrs[name]; len(v) > 0 {
		return v[0]
	}
	return ""
}

func (k *keycloakAdmin) SetMembership(ctx context.Context, subject, tenantID, role string) error {
	u, rep, attrs, err := k.getUser(ctx, subject)
	if err != nil {
		return err
	}
	if first(attrs, attrTenant) == tenantID && first(attrs, attrRole) == role && len(attrs[attrTenant]) == 1 && len(attrs[attrRole]) == 1 {
		return nil
	}
	attrs[attrTenant], attrs[attrRole] = []string{tenantID}, []string{role}
	return k.putAttributes(ctx, u, rep, attrs)
}

func (k *keycloakAdmin) UpdateRoleIfCurrent(ctx context.Context, subject, tenantID, role string) error {
	u, rep, attrs, err := k.getUser(ctx, subject)
	if errors.Is(err, errKCNotFound) {
		return nil // the login is gone: nothing carries the old role
	}
	if err != nil {
		return err
	}
	if first(attrs, attrTenant) != tenantID || (first(attrs, attrRole) == role && len(attrs[attrRole]) == 1) {
		return nil
	}
	attrs[attrRole] = []string{role}
	return k.putAttributes(ctx, u, rep, attrs)
}

func (k *keycloakAdmin) RevokeIfCurrent(ctx context.Context, subject, tenantID string) error {
	u, rep, attrs, err := k.getUser(ctx, subject)
	if errors.Is(err, errKCNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	if first(attrs, attrTenant) != tenantID {
		return nil // signed in to another tenant: its tokens do not name this one
	}
	delete(attrs, attrTenant)
	delete(attrs, attrRole)
	if err := k.putAttributes(ctx, u, rep, attrs); err != nil {
		return err
	}
	// End every Keycloak session: the gateway's next refresh is refused and
	// its session ends (ADR-0014: a refused refresh ends the session).
	if err := k.call(ctx, "sign out", http.MethodPost, u+"/logout", nil, nil); err != nil && !errors.Is(err, errKCNotFound) {
		return err
	}
	return nil
}
