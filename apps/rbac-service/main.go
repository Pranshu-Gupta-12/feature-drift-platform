// Command rbac-service is the Tenant & RBAC Service (EDD §12; Task 34,
// ADR-0024): a tenant's users and their roles. Keycloak keeps the login
// and the password; this service keeps who belongs to which tenant with
// which role (the users table, no password column) and copies the tenant
// and role into the person's Keycloak attributes, so the tokens every
// service checks (G3) carry them.
//
//	POST   /v1/users/invite        invite an e-mail with a role (owner only)
//	PATCH  /v1/users/{id}/role     change a user's role (owner only)
//	DELETE /v1/users/{id}          remove a user (owner only)
//	GET/PATCH /v1/tenant           workspace settings (owner only, Task 35)
//	POST /v1/api-keys, POST /v1/api-keys/{id}/rotate, DELETE /v1/api-keys/{id}
//	                               API keys (owner and admin, Task 35)
//	POST   /internal/v1/sign-in    the gateway's sign-in lookup (shared
//	                               secret; Envoy never routes /internal)
//
// "rbac-service workspace check|suspend|resume" is the operator's command on
// the server instead of the service (workspace.go, Task 40).
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 15 * time.Second
	// minInternalToken is the shortest accepted INTERNAL_TOKEN.
	minInternalToken = 32
)

func main() {
	if len(os.Args) > 1 {
		args := os.Args[1:]
		if args[0] == "workspace" {
			args = args[1:]
		} else {
			args = nil // the usage
		}
		if err := workspaceCommand(context.Background(), args, os.Stdout); err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
		return
	}
	if err := run(); err != nil {
		log.Fatalf("rbac-service: %v", err)
	}
}

// run wires the service like apps/alert-rule-service/main.go: PostgreSQL
// as fddp_rbac (migration 0034), the OIDC authenticator behind the active-
// tenant guard, the embedded RBAC policy, the audit recorder, plus the
// Keycloak admin client and the gateway's shared secret.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	internalToken := os.Getenv("INTERNAL_TOKEN")
	if len(internalToken) < minInternalToken {
		return fmt.Errorf("INTERNAL_TOKEN must be at least %d characters (shared with the gateway's ACCOUNTS_TOKEN)", minInternalToken)
	}
	kc, err := keycloakFromEnv()
	if err != nil {
		return err
	}

	sctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	pool, err := newPool(sctx, dbConfigFromEnv())
	if err != nil {
		return err
	}
	defer pool.Close()

	authenticator, err := authmiddleware.NewOIDCAuthenticator(sctx, authmiddleware.OIDCConfig{
		IssuerURL:   os.Getenv("OIDC_ISSUER_URL"),
		ClientID:    os.Getenv("OIDC_CLIENT_ID"),
		TenantClaim: getEnvDefault("OIDC_TENANT_CLAIM", "tenant_id"),
		RoleClaim:   getEnvDefault("OIDC_ROLE_CLAIM", "role"),
		ScopeClaim:  getEnvDefault("OIDC_SCOPE_CLAIM", "scope"),
	})
	if err != nil {
		return fmt.Errorf("construct OIDC authenticator: %w", err)
	}

	policy, err := rbacpolicy.Load()
	if err != nil {
		return fmt.Errorf("load RBAC policy: %w", err)
	}

	window, err := rotationWindowFromEnv()
	if err != nil {
		return err
	}
	h := newHandlers(newPgxRepository(pool, audit.NewRecorder()), policy, kc)
	h.rotationWindow = window
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(h, authmiddleware.RequireActiveTenant(authenticator, pool), internalToken),
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("rbac-service: listening on %s (Keycloak realm %s, API-key rotation window %s)", srv.Addr, kc.realm, window)
		errCh <- srv.ListenAndServe()
	}()

	select {
	case err := <-errCh:
		if !errors.Is(err, http.ErrServerClosed) {
			return err
		}
		return nil
	case <-ctx.Done():
	}
	log.Printf("rbac-service: shutting down")
	shctx, cancel2 := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel2()
	if err := srv.Shutdown(shctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}
