package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 15 * time.Second
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("query-service: %v", err)
	}
}

// run wires the service (ADR-0004):
//
//	OLTP pool   POSTGRES_*  as fddp_query            (version check, API-key lookup)
//	TSDB pool   TIMESCALE_* as fddp_metrics_reader (drift_metrics, SELECT only)
//	Redis       REDIS_ADDR / REDIS_PASSWORD / REDIS_DB, API_KEY_CACHE_TTL
//	OIDC        OIDC_ISSUER_URL, OIDC_CLIENT_ID, OIDC_*_CLAIM
//	HTTP        PORT (default 8080)
//
// Database pings and OIDC discovery are fatal at startup. Redis is only
// the frozen API-key authenticator's cache: when it is unreachable that
// authenticator falls back to PostgreSQL, so it is not pinged.
// Credentials never appear in logs.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	sctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	oltp, err := newPool(sctx, oltpConfigFromEnv())
	if err != nil {
		return err
	}
	defer oltp.Close()
	tsdb, err := newPool(sctx, tsdbConfigFromEnv())
	if err != nil {
		return err
	}
	defer tsdb.Close()

	redisDB, err := strconv.Atoi(getEnvDefault("REDIS_DB", "0"))
	if err != nil {
		return errors.New("REDIS_DB must be an integer")
	}
	rdb := redis.NewClient(&redis.Options{
		Addr:     getEnvDefault("REDIS_ADDR", "localhost:6379"),
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       redisDB,
	})
	defer rdb.Close()
	apiKeyTTL, err := time.ParseDuration(getEnvDefault("API_KEY_CACHE_TTL", authmiddleware.DefaultAPIKeyCacheTTL.String()))
	if err != nil || apiKeyTTL <= 0 {
		return errors.New("API_KEY_CACHE_TTL must be a positive duration")
	}

	oidc, err := authmiddleware.NewOIDCAuthenticator(sctx, authmiddleware.OIDCConfig{
		IssuerURL:   os.Getenv("OIDC_ISSUER_URL"),
		ClientID:    os.Getenv("OIDC_CLIENT_ID"),
		TenantClaim: getEnvDefault("OIDC_TENANT_CLAIM", "tenant_id"),
		RoleClaim:   getEnvDefault("OIDC_ROLE_CLAIM", "role"),
		ScopeClaim:  getEnvDefault("OIDC_SCOPE_CLAIM", "scope"),
	})
	if err != nil {
		return fmt.Errorf("construct OIDC authenticator: %w", err)
	}
	auth := &compositeAuthenticator{
		apiKey: authmiddleware.NewAPIKeyAuthenticator(oltp, rdb, apiKeyTTL),
		oidc:   oidc,
	}

	policy, err := rbacpolicy.Load()
	if err != nil {
		return fmt.Errorf("load RBAC policy: %w", err)
	}

	h := newHandlers(&pgxVersionRepository{pool: oltp}, &pgxMetricsRepository{pool: tsdb}, policy)
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(h, authmiddleware.RequireActiveTenant(auth, oltp)), // r7: refuse principals whose tenant is missing or suspended (Task 6 status).
		ReadHeaderTimeout: 10 * time.Second,
		ReadTimeout:       30 * time.Second,
		WriteTimeout:      30 * time.Second,
		IdleTimeout:       60 * time.Second,
	}

	errCh := make(chan error, 1)
	go func() {
		log.Printf("query-service: listening on %s (internal service; public ingress is the API Gateway)", srv.Addr)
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
	log.Printf("query-service: shutting down")
	shctx, cancel2 := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel2()
	return srv.Shutdown(shctx)
}
