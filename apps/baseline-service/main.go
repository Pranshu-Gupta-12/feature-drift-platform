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

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 15 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("baseline-service: %v", err)
	}
}

// run wires the service like apps/model-registry-service/main.go —
// PostgreSQL as fddp_baseline, OIDCAuthenticator, the embedded RBAC policy —
// plus HTTP server timeouts and graceful shutdown on SIGINT/SIGTERM.
// No Redis, Kafka or object-storage client is created.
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

	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(newHandlers(newPgxRepository(pool), policy), authmiddleware.RequireActiveTenant(authenticator, pool)), // r7: refuse principals whose tenant is missing or suspended (Task 6 status).
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("baseline-service: listening on %s", srv.Addr)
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
	log.Printf("baseline-service: shutting down")
	shctx, cancel2 := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel2()
	if err := srv.Shutdown(shctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}
