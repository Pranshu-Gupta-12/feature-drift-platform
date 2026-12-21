// Command alert-rule-service is the Alert Rule Service (Task 18,
// ADR-0007): CRUD for per-feature static alert thresholds, behind the
// shared OIDC middleware and RBAC policy, with every successful mutation
// audited through packages/audit in the same transaction. It never
// evaluates rules (the future Alert Engine does).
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
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("alert-rule-service: %v", err)
	}
}

// run wires the service like apps/baseline-service/main.go: PostgreSQL as
// fddp_alert_rules, OIDCAuthenticator, the embedded RBAC policy, plus the audit
// recorder. Startup (DB ping, OIDC discovery) is bounded and fatal; the
// server stops gracefully on SIGINT/SIGTERM.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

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

	repo := newPgxRepository(pool, audit.NewRecorder())
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(newHandlers(repo, policy), authmiddleware.RequireActiveTenant(authenticator, pool)), // r7: refuse principals whose tenant is missing or suspended (Task 6 status).
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("alert-rule-service: listening on %s", srv.Addr)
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
	log.Printf("alert-rule-service: shutting down")
	shctx, cancel2 := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel2()
	if err := srv.Shutdown(shctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}
