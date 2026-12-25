package main

import (
	"errors"
	"net/url"
	"os"
	"strings"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const minInternalToken = 32

type config struct {
	Addr      string // for the API gateway only; never open it to the public
	Token     string // shared with the gateway's HEALTH_TOKEN
	Brokers   []string
	Required  []string // consumer groups that must run
	DSN       string
	Operators []string // who gets the warnings by e-mail; empty: nobody
	Site      string
	SMTP      delivery.SMTPConfig
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}

func list(s string) []string {
	var out []string
	for _, v := range strings.Split(s, ",") {
		if v = strings.TrimSpace(v); v != "" {
			out = append(out, v)
		}
	}
	return out
}

// loadConfig reads the environment. Errors name variables, never values.
func loadConfig() (config, error) {
	password := os.Getenv("POSTGRES_PASSWORD")
	if password == "" {
		return config{}, errors.New("POSTGRES_PASSWORD is required")
	}
	dsn := url.URL{Scheme: "postgres", User: url.UserPassword(envOr("POSTGRES_USER", "fddp_health"), password),
		Host: envOr("POSTGRES_HOST", "localhost") + ":" + envOr("POSTGRES_PORT", "5432"), Path: "/" + envOr("POSTGRES_DB", "fddp"),
		RawQuery: "pool_max_conns=2"}
	c := config{
		Addr:      envOr("LISTEN_ADDR", ":8080"),
		Token:     os.Getenv("INTERNAL_TOKEN"),
		Brokers:   list(envOr("KAFKA_BOOTSTRAP_SERVERS", "localhost:9092")),
		Required:  list(envOr("HEALTH_REQUIRED_PROGRAMS", "drift-stream,archive,alert-engine,notification-router,notification-dispatch")),
		DSN:       dsn.String(),
		Operators: list(os.Getenv("OPERATOR_EMAILS")),
		Site:      strings.TrimSuffix(os.Getenv("SITE_URL"), "/"),
	}
	if len(c.Token) < minInternalToken {
		return config{}, errors.New("INTERNAL_TOKEN of at least 32 characters is required")
	}
	if len(c.Operators) == 0 {
		return c, nil
	}
	for _, to := range c.Operators {
		if !delivery.ValidateRecipient(to) {
			return config{}, errors.New("OPERATOR_EMAILS must be e-mail addresses, separated by commas")
		}
	}
	if u, err := url.Parse(c.Site); err != nil || (u.Scheme != "http" && u.Scheme != "https") || u.Host == "" {
		return config{}, errors.New("OPERATOR_EMAILS is set: SITE_URL, the address of the site, is required")
	}
	var err error
	c.SMTP, err = delivery.SMTPConfigFromEnv()
	return c, err
}
