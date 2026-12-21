package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dbConfigFromEnv reads connection settings using the same environment
// variable names packages/db-schema/migrate.sh already establishes
// (POSTGRES_HOST, POSTGRES_PORT, POSTGRES_USER, POSTGRES_PASSWORD,
// POSTGRES_DB), except POSTGRES_USER defaults to fddp_registry here rather
// than migrate.sh's fddp_dev — this service must connect as the
// restricted runtime role packages/db-schema/migrations/0013_enable_rls.sql
// creates specifically so RLS applies to it (fddp_dev / the
// migration-owning role is exempt from RLS, per that migration's
// assumption #3).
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
		User:     getEnvDefault("POSTGRES_USER", "fddp_registry"),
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

// newPool constructs a pgxpool.Pool from cfg. Failure to connect here
// is a startup-time fatal condition (main.go), not something request
// handlers recover from.
func newPool(ctx context.Context, cfg dbConfig) (*pgxpool.Pool, error) {
	pool, err := pgxpool.New(ctx, cfg.dsn())
	if err != nil {
		return nil, fmt.Errorf("model-registry-service: create connection pool: %w", err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("model-registry-service: ping database: %w", err)
	}
	return pool, nil
}
