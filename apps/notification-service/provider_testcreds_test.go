package main

import (
	"fmt"
	"os"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

// The ONLY synthetic Slack and PagerDuty credentials of this module's tests
// (Task 21, SP-39). None is real. Tests reach only loopback contract
// receivers (FDDP_ENVIRONMENT=test, provider lock); no test contacts Slack
// or PagerDuty.

const (
	synthSlackPath = "/services/TSYNTH0002/BSYNTH0002/synthetictokenvalue0002"
	// synthSlackURL is syntactically a production Slack URL; it is only
	// validated and stored, never dialled.
	synthSlackURL    = "https://hooks.slack.com" + synthSlackPath
	synthRoutingKey  = "synthPDkey000000000000000000svc2" // 32 characters
	synthRoutingKey2 = "synthPDkey000000000000000000svc3"
)

// loopbackSlackURL is the Slack contract receiver address of rc.
func loopbackSlackURL(rc *receiver) string { return rc.srv.URL + synthSlackPath }

// providerEgressGuard (Task 21, SP-39 run check) fails the test binary if
// any provider client in this process dialled a non-loopback address.
func providerEgressGuard(code int) int {
	if _, nonLoopback, _ := delivery.ProviderDialCounts(); nonLoopback != 0 {
		fmt.Fprintf(os.Stderr, "SP-39: %d provider connections to non-loopback addresses\n", nonLoopback)
		return 1
	}
	return code
}
