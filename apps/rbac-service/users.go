package main

import (
	"context"
	"errors"
	"regexp"
	"strings"
	"unicode/utf8"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// User is the contract's User (packages/schema-contracts, Task 34): the
// row of the users table without the SSO subject. Status is "invited"
// until the person first signs in with the invited e-mail, then "active".
type User struct {
	ID       string `json:"id"`
	TenantID string `json:"tenant_id"`
	Email    string `json:"email"`
	Role     string `json:"role"`
	Status   string `json:"status"`
}

const (
	statusInvited = "invited"
	statusActive  = "active"
)

// roles are the EDD §23 roles, as in 0003's CHECK constraint.
var roles = map[string]bool{"owner": true, "admin": true, "ml_engineer": true, "viewer": true, "billing_admin": true}

// SignInResult is the internal sign-in answer for the gateway.
type SignInResult struct {
	UserID   string `json:"user_id"`
	TenantID string `json:"tenant_id"`
	Role     string `json:"role"`
	Created  bool   `json:"created"`
}

var (
	ErrUserNotFound     = errors.New("user not found")
	ErrUserExists       = errors.New("a user with this e-mail already exists in this tenant")
	ErrLastOwner        = errors.New("the last owner cannot be removed or demoted")
	ErrEmailNotVerified = errors.New("e-mail not verified")
	ErrNoAccess         = errors.New("no active membership")
	ErrIdentity         = errors.New("identity provider unavailable")
)

// identitySync is called inside the database transaction of a role change
// or a removal, with the changed user's SSO subject (empty for an invite
// that was never accepted). An error rolls the change back.
type identitySync func(ctx context.Context, subject string) error

// repository is the users table as the service uses it.
type repository interface {
	tenantRepository
	Invite(ctx context.Context, p *authmiddleware.Principal, email, role string) (*User, error)
	UpdateRole(ctx context.Context, p *authmiddleware.Principal, userID, role string, sync identitySync) (*User, error)
	Delete(ctx context.Context, p *authmiddleware.Principal, userID string, sync identitySync) error
	SignIn(ctx context.Context, subject, email string, emailVerified bool, workspaceName string) (*SignInResult, error)
	// ListUsers returns up to limit users after the cursor, newest first,
	// and the cursor of the next page (nil: none).
	ListUsers(ctx context.Context, p *authmiddleware.Principal, limit int, after listCursor) ([]User, *listCursor, error)
}

var (
	uuidPattern    = regexp.MustCompile(`^[0-9a-fA-F]{8}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{4}-[0-9a-fA-F]{12}$`)
	emailPattern   = regexp.MustCompile(`^[^@\s]+@[^@\s]+\.[^@\s]+$`)
	subjectPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{1,255}$`)
)

func isValidUUID(s string) bool { return uuidPattern.MatchString(s) }

// maxEmailBytes is RFC 5321's path limit, rounded as in common practice.
const maxEmailBytes = 320

// normalizeEmail trims and lower-cases an e-mail address and reports
// whether it is acceptable: one @, a dot in the domain, no space or
// control character, at most 320 bytes.
func normalizeEmail(s string) (string, bool) {
	s = strings.ToLower(strings.TrimSpace(s))
	if s == "" || len(s) > maxEmailBytes || !utf8.ValidString(s) || !emailPattern.MatchString(s) {
		return "", false
	}
	for _, r := range s {
		if r < 0x20 || r == 0x7f {
			return "", false
		}
	}
	return s, true
}

// workspaceName is the new tenant's name for a person signing up: their
// name from the ID token, else the part of the e-mail before the @.
func workspaceName(name, email string) string {
	n := strings.TrimSpace(name)
	if n == "" {
		n, _, _ = strings.Cut(email, "@")
	}
	if n == "" {
		return "My workspace"
	}
	if utf8.RuneCountInString(n) > 80 {
		n = string([]rune(n)[:80])
	}
	return n + "'s workspace"
}
