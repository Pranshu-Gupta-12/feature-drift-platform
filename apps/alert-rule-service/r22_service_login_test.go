package main

// Task 22 (database hardening H-1, migration 0024, ADR-0012): the code under
// test logs in as this service's own login, POSTGRES_SERVICE_USER (default
// fddp_alert_rules) / POSTGRES_SERVICE_PASSWORD. The tests' own fixtures and checks
// keep the POSTGRES_USER pool (the legacy fddp_app login in the acceptance
// harness), because they write tables this service never touches. A login
// failure here fails the test: a harness that forgot the service login must
// not pass silently.

import (
	"context"
	"os"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func serviceDBConfig() dbConfig {
	c := dbConfigFromEnv()
	c.User = getEnvDefault("POSTGRES_SERVICE_USER", "fddp_alert_rules")
	c.Password = os.Getenv("POSTGRES_SERVICE_PASSWORD")
	return c
}

func servicePool(t testing.TB) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	p, err := newPool(ctx, serviceDBConfig())
	if err != nil {
		t.Fatalf("service login %s: %v", serviceDBConfig().User, err)
	}
	t.Cleanup(p.Close)
	return p
}

// T22: the service login is the narrow one (not fddp_app, not the owner).
func TestTask22_ServiceLoginIsNarrow(t *testing.T) {
	if os.Getenv("POSTGRES_SERVICE_USER") == "" {
		t.Skip("skipping: POSTGRES_SERVICE_USER not set")
	}
	p := servicePool(t)
	var user string
	var tenantsInsert, apiKeysSelect bool
	err := p.QueryRow(context.Background(), `SELECT current_user, has_table_privilege('tenants', 'INSERT'),
		has_table_privilege('api_keys', 'SELECT')`).Scan(&user, &tenantsInsert, &apiKeysSelect)
	if err != nil || user != "fddp_alert_rules" || tenantsInsert || apiKeysSelect {
		t.Fatalf("login %q, tenants INSERT %v, api_keys SELECT %v (%v); want fddp_alert_rules with neither", user, tenantsInsert, apiKeysSelect, err)
	}
}
