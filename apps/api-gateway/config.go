package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

// Default limits (ADR-0013). One default for every tenant: tenants.tier has
// no defined values yet. Rates are tokens per second; bursts are bucket
// sizes. They are starting values until load testing (EDD Phase 5).
const (
	defaultTenantRPS   = 100.0
	defaultTenantBurst = 200.0
	defaultKeyRPS      = 50.0
	defaultKeyBurst    = 100.0
)

type config struct {
	Port          string
	DB            dbConfig
	RedisAddr     string
	RedisPassword string
	RedisDB       int
	APIKeyTTL     time.Duration
	OIDC          authmiddleware.OIDCConfig
	TenantLimit   bucketLimit
	KeyLimit      bucketLimit
	Login         loginConfig
	Assertions    assertionConfig
}

// loginConfig is browser login (Task 24, ADR-0014). It is off unless
// LOGIN_CLIENT_ID is set; then every other value below is required or has
// the default shown (owner decision L4).
type loginConfig struct {
	ClientID      string        // LOGIN_CLIENT_ID: the provider's client for the dashboard
	ClientSecret  string        // LOGIN_CLIENT_SECRET (confidential client)
	PublicOrigin  string        // PUBLIC_ORIGIN, e.g. https://drift.example.com (redirect URI and CSRF rule)
	Scopes        []string      // LOGIN_SCOPES, default "openid"
	SessionKeys   string        // SESSION_KEYS: kid:base64(32 bytes)[,...], first one seals
	IdleTimeout   time.Duration // SESSION_IDLE_TIMEOUT, default 30m
	AbsTimeout    time.Duration // SESSION_ABSOLUTE_TIMEOUT, default 12h
	RefreshMargin time.Duration // SESSION_REFRESH_MARGIN, default 60s
	// Task 34 (ADR-0024): the sign-in lookup in the Tenant & RBAC service.
	// Both or neither; off keeps the Task 24 behaviour (tenant and role
	// only from the provider's token).
	AccountsURL   string // ACCOUNTS_URL, e.g. http://rbac-service:8080
	AccountsToken string // ACCOUNTS_TOKEN: the service's INTERNAL_TOKEN (at least 32 characters)
}

func (l loginConfig) enabled() bool { return l.ClientID != "" }

func configFromEnv() (config, error) {
	c := config{
		Port: envOr("PORT", "8080"),
		DB: dbConfig{
			Host:     envOr("POSTGRES_HOST", "localhost"),
			Port:     envOr("POSTGRES_PORT", "5432"),
			User:     envOr("POSTGRES_USER", "fddp_gateway"),
			Password: os.Getenv("POSTGRES_PASSWORD"),
			DBName:   envOr("POSTGRES_DB", "fddp"),
		},
		RedisAddr:     envOr("REDIS_ADDR", "localhost:6379"),
		RedisPassword: os.Getenv("REDIS_PASSWORD"),
		OIDC: authmiddleware.OIDCConfig{
			IssuerURL:   os.Getenv("OIDC_ISSUER_URL"),
			ClientID:    os.Getenv("OIDC_CLIENT_ID"),
			TenantClaim: envOr("OIDC_TENANT_CLAIM", "tenant_id"),
			RoleClaim:   envOr("OIDC_ROLE_CLAIM", "role"),
			ScopeClaim:  envOr("OIDC_SCOPE_CLAIM", "scope"),
		},
	}
	var err error
	if c.RedisDB, err = strconv.Atoi(envOr("REDIS_DB", "0")); err != nil {
		return c, fmt.Errorf("REDIS_DB must be an integer")
	}
	if c.APIKeyTTL, err = time.ParseDuration(envOr("API_KEY_CACHE_TTL", authmiddleware.DefaultAPIKeyCacheTTL.String())); err != nil || c.APIKeyTTL <= 0 {
		return c, fmt.Errorf("API_KEY_CACHE_TTL must be a positive duration")
	}
	if c.TenantLimit, err = limitFromEnv("RATE_LIMIT_TENANT", defaultTenantRPS, defaultTenantBurst); err != nil {
		return c, err
	}
	if c.KeyLimit, err = limitFromEnv("RATE_LIMIT_KEY", defaultKeyRPS, defaultKeyBurst); err != nil {
		return c, err
	}
	if c.Login, err = loginFromEnv(); err != nil {
		return c, err
	}
	if c.Assertions, err = assertionFromEnv(); err != nil {
		return c, err
	}
	return c, nil
}

func loginFromEnv() (loginConfig, error) {
	l := loginConfig{ClientID: os.Getenv("LOGIN_CLIENT_ID")}
	if !l.enabled() {
		return l, nil
	}
	l.ClientSecret = os.Getenv("LOGIN_CLIENT_SECRET")
	l.SessionKeys = os.Getenv("SESSION_KEYS")
	if l.ClientSecret == "" || l.SessionKeys == "" {
		return l, fmt.Errorf("LOGIN_CLIENT_ID is set: LOGIN_CLIENT_SECRET and SESSION_KEYS are required")
	}
	origin, err := parseOrigin(os.Getenv("PUBLIC_ORIGIN"))
	if err != nil {
		return l, err
	}
	l.PublicOrigin = origin
	l.Scopes = strings.Fields(envOr("LOGIN_SCOPES", "openid"))
	for _, d := range []struct {
		name string
		dst  *time.Duration
		def  string
	}{
		{"SESSION_IDLE_TIMEOUT", &l.IdleTimeout, "30m"},
		{"SESSION_ABSOLUTE_TIMEOUT", &l.AbsTimeout, "12h"},
		{"SESSION_REFRESH_MARGIN", &l.RefreshMargin, "60s"},
	} {
		v, err := time.ParseDuration(envOr(d.name, d.def))
		if err != nil || v <= 0 {
			return l, fmt.Errorf("%s must be a positive duration", d.name)
		}
		*d.dst = v
	}
	if l.IdleTimeout > l.AbsTimeout {
		return l, fmt.Errorf("SESSION_IDLE_TIMEOUT must not exceed SESSION_ABSOLUTE_TIMEOUT")
	}
	l.AccountsURL, l.AccountsToken = strings.TrimSuffix(os.Getenv("ACCOUNTS_URL"), "/"), os.Getenv("ACCOUNTS_TOKEN")
	if l.AccountsURL != "" || l.AccountsToken != "" {
		u, err := url.Parse(l.AccountsURL)
		if err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" || (u.Path != "" && u.Path != "/") || u.RawQuery != "" || u.User != nil {
			return l, fmt.Errorf("ACCOUNTS_URL must be an http(s) origin (no path, query or credentials)")
		}
		if len(l.AccountsToken) < 32 {
			return l, fmt.Errorf("ACCOUNTS_URL is set: ACCOUNTS_TOKEN of at least 32 characters is required")
		}
	}
	return l, nil
}

// parseOrigin accepts scheme://host[:port] with no path, query or fragment
// (a trailing "/" is dropped).
func parseOrigin(v string) (string, error) {
	u, err := url.Parse(strings.TrimSuffix(v, "/"))
	if err != nil || (u.Scheme != "https" && u.Scheme != "http") || u.Host == "" ||
		u.Path != "" || u.RawQuery != "" || u.Fragment != "" || u.User != nil {
		return "", fmt.Errorf("PUBLIC_ORIGIN must be an origin such as https://drift.example.com")
	}
	return u.Scheme + "://" + u.Host, nil
}

// limitFromEnv reads <prefix>_RPS and <prefix>_BURST.
func limitFromEnv(prefix string, rps, burst float64) (bucketLimit, error) {
	l := bucketLimit{Rate: rps, Burst: burst}
	var err error
	if v := os.Getenv(prefix + "_RPS"); v != "" {
		if l.Rate, err = strconv.ParseFloat(v, 64); err != nil {
			return l, fmt.Errorf("%s_RPS must be a number", prefix)
		}
	}
	if v := os.Getenv(prefix + "_BURST"); v != "" {
		if l.Burst, err = strconv.ParseFloat(v, 64); err != nil {
			return l, fmt.Errorf("%s_BURST must be a number", prefix)
		}
	}
	if !l.valid() {
		return l, fmt.Errorf("%s_RPS must be > 0 and %s_BURST >= 1", prefix, prefix)
	}
	return l, nil
}

type dbConfig struct {
	Host, Port, User, Password, DBName string
}

func (c dbConfig) dsn() string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.User, c.Password), Host: net.JoinHostPort(c.Host, c.Port), Path: "/" + c.DBName}
	return u.String()
}

func (c dbConfig) describe() string {
	return fmt.Sprintf("host=%s port=%s db=%s user=%s", c.Host, c.Port, c.DBName, c.User)
}

func newPool(ctx context.Context, c dbConfig) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(c.dsn())
	if err != nil {
		return nil, fmt.Errorf("invalid database configuration (%s)", c.describe())
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("create connection pool (%s): %w", c.describe(), err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ping database (%s): %w", c.describe(), err)
	}
	return pool, nil
}
