package main

import (
	"context"
	"fmt"
	"net/url"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dbConfig: same POSTGRES_* variables as the other services. POSTGRES_USER
// defaults to the restricted fddp_alert_rules runtime role (migration 0024), so
// RLS applies. Never run this service as the migration-owning role.
type dbConfig struct {
	Host     string
	Port     string
	User     string
	Password string
	DBName   string
}

func dbConfigFromEnv() dbConfig {
	return dbConfig{
		Host:     getEnvDefault("POSTGRES_HOST", "localhost"),
		Port:     getEnvDefault("POSTGRES_PORT", "5432"),
		User:     getEnvDefault("POSTGRES_USER", "fddp_alert_rules"),
		Password: os.Getenv("POSTGRES_PASSWORD"),
		DBName:   getEnvDefault("POSTGRES_DB", "fddp"),
	}
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// dsn escapes credentials with url.UserPassword. It holds the password:
// it is passed to pgx and never logged or included in an error.
func (c dbConfig) dsn() string {
	u := url.URL{Scheme: "postgres", User: url.UserPassword(c.User, c.Password), Host: c.Host + ":" + c.Port, Path: "/" + c.DBName}
	return u.String()
}

// newPool connects and pings. Errors name the host, database and role
// only — never the DSN or the password, and not the driver's error text
// (which can echo connection parameters).
func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("alert-rule-service: create connection pool (host=%s db=%s user=%s): invalid configuration", cfg.Host, cfg.DBName, cfg.User)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("alert-rule-service: ping database (host=%s db=%s user=%s): %s", cfg.Host, cfg.DBName, cfg.User, safeError(err))
	}
	return pool, nil
}
