package main

import (
	"context"
	"fmt"
	"net"
	"net/url"
	"os"

	"github.com/jackc/pgx/v5/pgxpool"
)

// dbConfig describes one PostgreSQL-protocol connection. The password is
// a deployment secret (EDD §28): it is never logged and never included in
// an error.
type dbConfig struct {
	Host     string
	Port     string
	User     string
	Password string
	DBName   string
}

// oltpConfigFromEnv: the OLTP database as fddp_query (migration 0024), the
// same POSTGRES_* variables as the other services. Used read-only (BEGIN
// READ ONLY) for the model/version hierarchy check and, inside the frozen
// API-key authenticator, for the SECURITY DEFINER key lookup (0015).
func oltpConfigFromEnv() dbConfig {
	return dbConfig{
		Host:     getEnvDefault("POSTGRES_HOST", "localhost"),
		Port:     getEnvDefault("POSTGRES_PORT", "5432"),
		User:     getEnvDefault("POSTGRES_USER", "fddp_query"),
		Password: os.Getenv("POSTGRES_PASSWORD"),
		DBName:   getEnvDefault("POSTGRES_DB", "fddp"),
	}
}

// tsdbConfigFromEnv: the metrics database as the SELECT-only
// fddp_metrics_reader role (timeseries/0003).
func tsdbConfigFromEnv() dbConfig {
	return dbConfig{
		Host:     getEnvDefault("TIMESCALE_HOST", "localhost"),
		Port:     getEnvDefault("TIMESCALE_PORT", "5433"),
		User:     getEnvDefault("TIMESCALE_USER", "fddp_metrics_reader"),
		Password: os.Getenv("TIMESCALE_PASSWORD"),
		DBName:   getEnvDefault("TIMESCALE_DB", "fddp_metrics"),
	}
}

func getEnvDefault(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

// dsn escapes every component, so passwords with reserved characters
// work and nothing is concatenated unescaped.
func (c dbConfig) dsn() string {
	u := url.URL{
		Scheme: "postgres",
		User:   url.UserPassword(c.User, c.Password),
		Host:   net.JoinHostPort(c.Host, c.Port),
		Path:   "/" + c.DBName,
	}
	return u.String()
}

// describe is the only loggable form of a dbConfig.
func (c dbConfig) describe() string {
	return fmt.Sprintf("host=%s port=%s db=%s user=%s", c.Host, c.Port, c.DBName, c.User)
}

// newPool connects and pings. Errors name the target but never the
// password or the DSN.
func newPool(ctx context.Context, c dbConfig) (*pgxpool.Pool, error) {
	cfg, err := pgxpool.ParseConfig(c.dsn())
	if err != nil {
		return nil, fmt.Errorf("query-service: invalid database configuration (%s)", c.describe())
	}
	pool, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		return nil, fmt.Errorf("query-service: create connection pool (%s): %w", c.describe(), err)
	}
	if err := pool.Ping(ctx); err != nil {
		pool.Close()
		return nil, fmt.Errorf("query-service: ping database (%s): %w", c.describe(), err)
	}
	return pool, nil
}
