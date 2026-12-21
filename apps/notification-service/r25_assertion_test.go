package main

// Task 25 (ADR-0015): the channel API's login is cut over to tenant
// assertions (migration 0026). The acceptance harness passes a per-run key
// as TEST_ASSERTION_KEY; TestMain loads it into the package's scratch
// database (loadTestAssertionKey) and BeginTx mints an assertion for each
// API transaction of a request that carried none (test code only: a
// service never holds the key). The router never uses assertions and runs
// as its own login (routerCreds). Without the key nothing changes.

import (
	"context"
	"os"

	"github.com/jackc/pgx/v5"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func init() {
	if err := authmiddleware.EnableTestAssertionMinting(os.Getenv("TEST_ASSERTION_KEY")); err != nil {
		panic("TEST_ASSERTION_KEY: " + err.Error())
	}
}

// loadTestAssertionKey stores the first key of TEST_ASSERTION_KEY in db's
// fddp_auth.keys as the admin (the operator's step in a deployment).
func loadTestAssertionKey(ctx context.Context, db string) error {
	spec := os.Getenv("TEST_ASSERTION_KEY")
	if spec == "" {
		return nil
	}
	keys, err := authmiddleware.ParseAssertionKeys(spec)
	if err != nil {
		return err
	}
	u, p := adminUser()
	c, err := pgx.Connect(ctx, testDSN(u, p, db))
	if err != nil {
		return err
	}
	defer c.Close(context.Background())
	_, err = c.Exec(ctx, `SELECT fddp_auth.put_key($1, $2, now() - interval '1 hour', NULL)`, keys[0].ID, keys[0].Secret)
	return err
}
