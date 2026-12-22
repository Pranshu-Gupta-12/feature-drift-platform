package main

// Accounts (Task 34, ADR-0024): at /auth/callback, after the ID token is
// verified, the gateway asks the Tenant & RBAC service which tenant and
// role this person has (POST /internal/v1/sign-in, shared secret). The
// service links a pending invite, or picks the membership used last, or
// creates a new workspace with the person as owner (owner decision U1),
// and copies tenant and role into the person's Keycloak attributes. The
// access token from the code exchange predates that, so the gateway
// refreshes it once when its claims differ. No token, secret or e-mail is
// logged.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"regexp"
	"time"
)

var tenantUUID = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)

var (
	errAccountsUnverified = errors.New("accounts: e-mail not verified")
	errAccountsNoAccess   = errors.New("accounts: no active membership")
)

type accountsClient struct {
	url   string // origin of the RBAC service
	token string
	httpc *http.Client
}

func newAccountsClient(lc loginConfig) *accountsClient {
	if lc.AccountsURL == "" {
		return nil
	}
	return &accountsClient{url: lc.AccountsURL, token: lc.AccountsToken, httpc: &http.Client{Timeout: 10 * time.Second}}
}

type membership struct {
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
	Created  bool   `json:"created"`
}

// idClaims are the ID token's identity claims the lookup needs.
type idClaims struct {
	Email         string `json:"email"`
	EmailVerified bool   `json:"email_verified"`
	Name          string `json:"name"`
}

func (a *accountsClient) signIn(ctx context.Context, subject string, c idClaims) (*membership, error) {
	body, err := json.Marshal(map[string]any{"subject": subject, "email": c.Email, "email_verified": c.EmailVerified, "name": c.Name})
	if err != nil {
		return nil, err
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, a.url+"/internal/v1/sign-in", bytes.NewReader(body))
	if err != nil {
		return nil, err
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Authorization", "Bearer "+a.token)
	resp, err := a.httpc.Do(req)
	if err != nil {
		return nil, errors.New("accounts: service unreachable")
	}
	defer resp.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(resp.Body, 64<<10))
	if resp.StatusCode == http.StatusForbidden {
		var e struct {
			Error string `json:"error"`
		}
		_ = json.Unmarshal(raw, &e)
		switch e.Error {
		case "email_not_verified":
			return nil, errAccountsUnverified
		case "no_access":
			return nil, errAccountsNoAccess
		}
	}
	if resp.StatusCode != http.StatusOK {
		return nil, fmt.Errorf("accounts: service answered %d", resp.StatusCode)
	}
	var m membership
	if err := json.Unmarshal(raw, &m); err != nil || !tenantUUID.MatchString(m.TenantID) || m.Role == "" {
		return nil, errors.New("accounts: malformed answer")
	}
	return &m, nil
}
