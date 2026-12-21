package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dbConfig mirrors apps/model-registry-service/db.go: same POSTGRES_*
// variables, and POSTGRES_USER defaults to the restricted fddp_baseline
// runtime role (migration 0024), so PostgreSQL RLS applies. Never run
// this service as the migration-owning role, which bypasses RLS.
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
		User:     getEnvDefault("POSTGRES_USER", "fddp_baseline"),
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

func (c dbConfig) dsn() string {
	// r7: built with net/url so a user name or password containing
	// characters such as @ : / # ? % is escaped instead of corrupting the
	// connection string (as the query-service already does).
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Host, c.Port),
		Path:   "/" + c.DBName,
	}
	return u.String()
}

// newPool connects and pings. Errors never include the DSN (which holds
// the password).
func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("baseline-service: create connection pool (host=%s db=%s user=%s): invalid configuration", cfg.Host, cfg.DBName, cfg.User)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("baseline-service: ping database (host=%s db=%s user=%s): %w", cfg.Host, cfg.DBName, cfg.User, err)
	}
	return pool, nil
}
