package delivery

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"testing"
)

// SP-39 (static): no Slack webhook URL or routing-key literal in this
// package's tests outside provider_testcreds_test.go; (run) the provider
// clients in this test process dialled 0 non-loopback addresses.
func TestSP39_NoCredentialLiteralsAndNoProviderEgress(t *testing.T) {
	files, err := filepath.Glob("*_test.go")
	if err != nil {
		t.Fatal(err)
	}
	slackRE := regexp.MustCompile(`hooks\.slack\.com/services/[A-Z0-9]{9,}/[A-Z0-9]{9,}/[A-Za-z0-9]{20,}`)
	keyRE := regexp.MustCompile(`"synthPD[!-~]{25}"`)
	for _, f := range files {
		if f == "provider_testcreds_test.go" {
			continue
		}
		b, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		if slackRE.Match(b) || keyRE.Match(b) {
			t.Errorf("%s contains a credential literal", f)
		}
	}
	if _, nonLoopback, _ := ProviderDialCounts(); nonLoopback != 0 {
		t.Fatalf("%d provider connections to non-loopback addresses", nonLoopback)
	}
}

// TestMain (Task 21, SP-39 run check): after every test of the package,
// fail if any provider client dialled a non-loopback address.
func TestMain(m *testing.M) {
	code := m.Run()
	if _, nonLoopback, _ := ProviderDialCounts(); nonLoopback != 0 {
		fmt.Fprintf(os.Stderr, "SP-39: %d provider connections to non-loopback addresses\n", nonLoopback)
		code = 1
	}
	os.Exit(code)
}
