package main

// Task 25 (ADR-0015): this service's login is cut over to tenant
// assertions (migration 0026), so the code under test needs one for every
// tenant transaction. The acceptance harness loads a per-run key into the
// database and passes it as TEST_ASSERTION_KEY; with it, BeginTx mints an
// assertion for each transaction of a request that carried none (test
// code only: a service never holds the key). Without it nothing changes.

import (
	"os"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func init() {
	if err := authmiddleware.EnableTestAssertionMinting(os.Getenv("TEST_ASSERTION_KEY")); err != nil {
		panic("TEST_ASSERTION_KEY: " + err.Error())
	}
}
