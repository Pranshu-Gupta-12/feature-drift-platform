// Command api-gateway is the API Gateway's auth service (Task 23,
// ADR-0013). Envoy (envoy/envoy.yaml) is the public ingress and router; for
// every request it calls this service through the HTTP ext_authz filter,
// and forwards the request to the owning service only on a 200 answer. The
// services keep their own authentication and authorization (owner decision
// G3), so this service adds a first check, not a replacement.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"strings"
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
		log.Fatalf("api-gateway: %v", err)
	}
}

// run wires the auth service:
//
//	OLTP pool   POSTGRES_* as fddp_gateway (migration 0025: API-key lookup
//	            function, tenant status; nothing else)
//	Redis       REDIS_ADDR / REDIS_PASSWORD / REDIS_DB: API-key cache and
//	            rate-limit buckets; API_KEY_CACHE_TTL
//	OIDC        OIDC_ISSUER_URL, OIDC_CLIENT_ID, OIDC_*_CLAIM
//	Limits      RATE_LIMIT_TENANT_RPS / _BURST, RATE_LIMIT_KEY_RPS / _BURST
//	Login       LOGIN_CLIENT_ID (unset: no browser login), LOGIN_CLIENT_SECRET,
//	            PUBLIC_ORIGIN, SESSION_KEYS, LOGIN_SCOPES, SESSION_* (ADR-0014)
//	HTTP        PORT (default 8080): /check/... for Envoy, /auth/... (routed
//	            by Envoy), /healthz
//
// The database ping and OIDC discovery are fatal at startup. Credentials
// never appear in logs.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	cfg, err := configFromEnv()
	if err != nil {
		return err
	}
	sctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()

	pool, err := newPool(sctx, cfg.DB)
	if err != nil {
		return err
	}
	defer pool.Close()

	rdb := redis.NewClient(&redis.Options{Addr: cfg.RedisAddr, Password: cfg.RedisPassword, DB: cfg.RedisDB})
	defer rdb.Close()

	oidc, err := authmiddleware.NewOIDCAuthenticator(sctx, cfg.OIDC)
	if err != nil {
		return fmt.Errorf("construct OIDC authenticator: %w", err)
	}
	policy, err := rbacpolicy.Load()
	if err != nil {
		return fmt.Errorf("load RBAC policy: %w", err)
	}
	limiter, err := newRedisLimiter(rdb, cfg.TenantLimit, cfg.KeyLimit)
	if err != nil {
		return err
	}
	c := &checker{
		// Both authenticators refuse principals whose tenant is missing or
		// suspended, as every service does (r7).
		apiKey:  authmiddleware.RequireActiveTenant(authmiddleware.NewAPIKeyAuthenticator(pool, rdb, cfg.APIKeyTTL), pool),
		oidc:    authmiddleware.RequireActiveTenant(oidc, pool),
		rbac:    policy,
		limiter: limiter,
	}
	if cfg.Assertions.enabled() {
		if c.assertions, err = newAssertionSigner(cfg.Assertions); err != nil {
			return err
		}
		log.Printf("api-gateway: tenant assertions on (%s)", c.assertions.describe())
	}
	if cfg.Login.enabled() {
		keys, err := parseKeyring(cfg.Login.SessionKeys)
		if err != nil {
			return err
		}
		store := &sessionStore{rdb: rdb, keys: keys, idle: cfg.Login.IdleTimeout, absolute: cfg.Login.AbsTimeout, now: time.Now}
		c.login, err = newLoginFlow(sctx, cfg.Login, cfg.OIDC.IssuerURL, c.oidc, store, &http.Client{Timeout: 10 * time.Second})
		if err != nil {
			return fmt.Errorf("browser login: provider discovery: %w", err)
		}
		log.Printf("api-gateway: browser login enabled for %s", cfg.Login.PublicOrigin)
		if cfg.Login.AccountsURL != "" {
			log.Printf("api-gateway: accounts sign-in lookup on (Task 34)")
		}
		if cfg.Login.HealthURL != "" {
			log.Printf("api-gateway: Health page on for %d operator(s) (Task 42)", len(cfg.Login.OperatorEmails))
		}
	}

	srv := &http.Server{
		Addr:              ":" + cfg.Port,
		Handler:           newServer(c),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       10 * time.Second,
		WriteTimeout:      10 * time.Second,
		IdleTimeout:       60 * time.Second,
		MaxHeaderBytes:    64 << 10,
	}
	errCh := make(chan error, 1)
	go func() {
		log.Printf("api-gateway: auth service listening on %s (called by Envoy only)", srv.Addr)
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
	log.Printf("api-gateway: shutting down")
	shctx, cancel2 := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel2()
	return srv.Shutdown(shctx)
}

// newServer routes /check/... to the checker, /auth/... to the login flow
// (when configured) and GET /healthz to a liveness answer; everything else
// is 404. It is a plain handler, not a ServeMux, so no path is cleaned or
// redirected before the checker's own safety checks.
func newServer(c *checker) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case strings.HasPrefix(r.URL.EscapedPath(), checkPrefix+"/"):
			c.ServeHTTP(w, r)
		case c.login != nil && strings.HasPrefix(r.URL.EscapedPath(), "/auth/"):
			c.login.ServeHTTP(w, r)
		case r.URL.Path == "/healthz" && r.Method == http.MethodGet:
			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"status":"ok","rate_limit_fail_open":%d}`+"\n", c.limiterErrors.Load())
		default:
			writeError(w, http.StatusNotFound, "not found")
		}
	})
}

// envOr is os.Getenv with a default for unset or empty values.
func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}
