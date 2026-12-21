package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"
	"strconv"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dbConfig mirrors apps/model-registry-service/db.go: same POSTGRES_*
// variables, and the user defaults to the restricted fddp_ingestion runtime
// role (migration 0024) so RLS policies apply — never the
// migration-owning role, which is exempt from RLS.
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
		User:     getEnvDefault("POSTGRES_USER", "fddp_ingestion"),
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

func getEnvInt(key string, fallback int) (int, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	n, err := strconv.Atoi(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be an integer: %w", key, err)
	}
	return n, nil
}

func getEnvDuration(key string, fallback time.Duration) (time.Duration, error) {
	v := os.Getenv(key)
	if v == "" {
		return fallback, nil
	}
	d, err := time.ParseDuration(v)
	if err != nil {
		return 0, fmt.Errorf("%s must be a Go duration (e.g. 5m): %w", key, err)
	}
	return d, nil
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

func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("ingestion-service: create connection pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("ingestion-service: ping database: %w", err)
	}
	return pool, nil
}
