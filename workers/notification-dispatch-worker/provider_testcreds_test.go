package main

import (
	"fmt"
	"os"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// The ONLY synthetic Slack and PagerDuty credentials of this module's tests
// (Task 21, SP-39). None is real; every client in these tests runs with
// FDDP_ENVIRONMENT=test (provider lock: loopback only) against loopback
// contract receivers. No test contacts Slack or PagerDuty.

const (
	synthSlackPath  = "/services/TSYNTH0003/BSYNTH0003/synthetictokenvalue0003"
	synthRoutingKey = "synthPDkey000000000000000000wrk3" // 32 characters
)

// providerEgressGuard (Task 21, SP-39 run check) fails the test binary if
// any provider client in this process dialled a non-loopback address.
func providerEgressGuard(code int) int {
	if _, nonLoopback, _ := delivery.ProviderDialCounts(); nonLoopback != 0 {
		fmt.Fprintf(os.Stderr, "SP-39: %d provider connections to non-loopback addresses\n", nonLoopback)
		return 1
	}
	return code
}
