// Command model-registry-service runs apps/model-registry-service —
// Task 11: the model and model-version registry (EDD §12, §15.2,
// §24). It owns model and model-version metadata and feature schema
// definitions; it has no knowledge of drift math (that is the
// drift-engine's responsibility, out of this task's scope).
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

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("model-registry-service: %v", err)
	}
}

// shutdownTimeout bounds how long in-flight requests may finish after
// SIGINT/SIGTERM (r7: the service used to stop abruptly).
const shutdownTimeout = 15 * time.Second

func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := newPool(ctx, dbConfigFromEnv())
	if err != nil {
		return err
	}
	defer pool.Close()

	oidcCfg := authmiddleware.OIDCConfig{
		IssuerURL:   os.Getenv("OIDC_ISSUER_URL"),
		ClientID:    os.Getenv("OIDC_CLIENT_ID"),
		TenantClaim: getEnvDefault("OIDC_TENANT_CLAIM", "tenant_id"),
		RoleClaim:   getEnvDefault("OIDC_ROLE_CLAIM", "role"),
		ScopeClaim:  getEnvDefault("OIDC_SCOPE_CLAIM", "scope"),
	}
	// Human/dashboard access to the Model Registry is via OIDC (EDD
	// §22) — see rbac.go's doc comment on why an OIDC-backed
	// Authenticator, specifically, is what this service wires here:
	// RBAC decisions (packages/rbac-policy) key on Principal.Role,
	// and only OIDCAuthenticator ever populates that field (API keys
	// never carry a human RBAC role — packages/auth-middleware/
	// apikey_authenticator.go). Discovery against OIDC_ISSUER_URL
	// happens once, here, at startup — not per request.
	authenticator, err := authmiddleware.NewOIDCAuthenticator(ctx, oidcCfg)
	if err != nil {
		return fmt.Errorf("construct OIDC authenticator: %w", err)
	}

	policy := rbacpolicy.MustLoad()
	repo := newPgxRepository(pool)
	h := newHandlers(repo, policy)
	// Task 28: reprocess job limits (owner decision F5).
	if h.limits, err = reprocessLimitsFromEnv(); err != nil {
		return err
	}
	// Task 43: model repair limits.
	if h.repairLimits, err = repairLimitsFromEnv(); err != nil {
		return err
	}
	// r7: refuse principals whose tenant is missing or suspended (Task 6).
	server := newServer(h, authmiddleware.RequireActiveTenant(authenticator, pool))

	// r7: explicit timeouts (a bare http.ListenAndServe has none, so a
	// slow client could hold a connection forever) and graceful shutdown.
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           server,
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("model-registry-service: listening on %s", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return err
	case <-ctx.Done():
	}
	log.Printf("model-registry-service: shutting down")
	shctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	return srv.Shutdown(shctx)
}
