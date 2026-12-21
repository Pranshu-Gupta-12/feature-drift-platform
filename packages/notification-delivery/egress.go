// Package delivery is the shared, security-sensitive delivery code of the
// Notification Service (Task 20, ADR-0009, OD-16): webhook egress
// protection and signing, the SMTP client, signing-secret encryption,
// verification codes and the retry policy. It is a pure library: no
// database, no Kafka, no dependency on any apps/* or workers/* module
// (EDD §25), standard library only.
//
// Nothing in this package logs. Errors and results carry classified codes
// only — never a URL, host, address, secret, code, request or response
// body.
package delivery

import (
	"crypto/tls"
	"crypto/x509"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"strconv"
	"strings"
	"sync/atomic"
	"syscall"
	"time"
)

// EnvironmentVar names the deployment environment. Test-only relaxations
// (the egress override, SMTP without STARTTLS) are honoured only when it
// equals "test"; with any other value, or unset, they are refused.
const EnvironmentVar = "FDDP_ENVIRONMENT"

// IsTestEnvironment reports whether FDDP_ENVIRONMENT is exactly "test".
func IsTestEnvironment() bool { return os.Getenv(EnvironmentVar) == "test" }

// MaxURLLength bounds a webhook URL.
const MaxURLLength = 2048

// ErrInvalidURL: a webhook URL violates the URL rules. Reason codes are
// fixed strings (never the URL).
var ErrInvalidURL = errors.New("delivery: invalid webhook url")

// ErrBlockedDestination: the address actually being connected to is in a
// blocked range (checked at connect time, so DNS rebinding cannot bypass
// it).
var ErrBlockedDestination = errors.New("delivery: destination address is not allowed")

// URLError carries a fixed reason code for an invalid URL.
type URLError struct{ Reason string }

func (e *URLError) Error() string { return "delivery: invalid webhook url: " + e.Reason }
func (e *URLError) Unwrap() error { return ErrInvalidURL }

// EgressPolicy is the webhook egress policy (OD-9).
type EgressPolicy struct {
	// AllowedPorts is the operator-configured port allowlist (never
	// tenant-configurable). Default {443}.
	AllowedPorts map[int]bool
	// TestOverride allows http and loopback destinations. It may only be
	// set when FDDP_ENVIRONMENT=test (see NewEgressPolicy).
	TestOverride bool
	// RootCAs replaces the system roots (tests only; nil = system roots).
	RootCAs *x509.CertPool
	// Resolver replaces the system resolver (tests only).
	Resolver *net.Resolver
}

// NewEgressPolicy builds a policy from the operator port list (comma
// separated, e.g. "443,8443"; empty = "443") and the test override flag.
// It fails closed: the override outside FDDP_ENVIRONMENT=test is an error.
func NewEgressPolicy(ports string, testOverride bool) (EgressPolicy, error) {
	if testOverride && !IsTestEnvironment() {
		return EgressPolicy{}, errors.New("delivery: the egress test override is only allowed when FDDP_ENVIRONMENT=test")
	}
	allowed, err := ParseAllowedPorts(ports)
	if err != nil {
		return EgressPolicy{}, err
	}
	return EgressPolicy{AllowedPorts: allowed, TestOverride: testOverride}, nil
}

// ParseAllowedPorts parses "443,8443". Empty means {443}.
func ParseAllowedPorts(s string) (map[int]bool, error) {
	out := map[int]bool{}
	if strings.TrimSpace(s) == "" {
		out[443] = true
		return out, nil
	}
	for _, p := range strings.Split(s, ",") {
		n, err := strconv.Atoi(strings.TrimSpace(p))
		if err != nil || n < 1 || n > 65535 {
			return nil, errors.New("delivery: invalid webhook port allowlist")
		}
		out[n] = true
	}
	return out, nil
}

// ValidateURL applies the URL rules: https only (http only under the test
// override), no userinfo, no fragment, at most 2,048 characters, a port in
// the allowlist, a DNS host name or a public IP literal. DNS answers are
// NOT checked here: every connect address is checked at connect time.
func (p EgressPolicy) ValidateURL(raw string) (*url.URL, error) {
	if len(raw) == 0 || len(raw) > MaxURLLength {
		return nil, &URLError{Reason: "length"}
	}
	for _, r := range raw {
		if r < 0x21 || r == 0x7f {
			return nil, &URLError{Reason: "characters"}
		}
	}
	u, err := url.Parse(raw)
	if err != nil {
		return nil, &URLError{Reason: "syntax"}
	}
	switch {
	case u.Scheme == "https":
	case u.Scheme == "http" && p.TestOverride:
	default:
		return nil, &URLError{Reason: "scheme"}
	}
	if u.User != nil {
		return nil, &URLError{Reason: "userinfo"}
	}
	if u.Fragment != "" || strings.Contains(raw, "#") {
		return nil, &URLError{Reason: "fragment"}
	}
	if u.Opaque != "" {
		return nil, &URLError{Reason: "syntax"}
	}
	host := u.Hostname()
	if host == "" {
		return nil, &URLError{Reason: "host"}
	}
	port := 443
	if u.Scheme == "http" {
		port = 80
	}
	if ps := u.Port(); ps != "" {
		n, err := strconv.Atoi(ps)
		if err != nil || n < 1 || n > 65535 {
			return nil, &URLError{Reason: "port"}
		}
		port = n
	}
	if !p.portAllowed(port) {
		return nil, &URLError{Reason: "port"}
	}
	if ip, err := netip.ParseAddr(host); err == nil {
		if !p.addrAllowed(ip) {
			return nil, &URLError{Reason: "address"}
		}
	} else if !validHostname(host) {
		return nil, &URLError{Reason: "host"}
	}
	return u, nil
}

func (p EgressPolicy) portAllowed(port int) bool {
	if p.TestOverride {
		return true
	}
	ports := p.AllowedPorts
	if len(ports) == 0 {
		ports = map[int]bool{443: true}
	}
	return ports[port]
}

func (p EgressPolicy) addrAllowed(ip netip.Addr) bool {
	if p.TestOverride && ip.Unmap().IsLoopback() {
		return true
	}
	return !BlockedIP(ip)
}

// validHostname: LDH labels separated by dots, 1–253 characters.
func validHostname(h string) bool {
	if len(h) > 253 {
		return false
	}
	h = strings.TrimSuffix(h, ".")
	if h == "" {
		return false
	}
	for _, label := range strings.Split(h, ".") {
		if label == "" || len(label) > 63 || label[0] == '-' || label[len(label)-1] == '-' {
			return false
		}
		for _, r := range label {
			if !(r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' || r == '-') {
				return false
			}
		}
	}
	return true
}

// blockedPrefixes: loopback, private, link-local (including cloud
// metadata 169.254.169.254), CGNAT, documentation, benchmarking,
// multicast, reserved, unspecified and IPv6 equivalents.
var blockedPrefixes = mustPrefixes(
	"0.0.0.0/8", "10.0.0.0/8", "100.64.0.0/10", "127.0.0.0/8", "169.254.0.0/16",
	"172.16.0.0/12", "192.0.0.0/24", "192.0.2.0/24", "192.168.0.0/16", "198.18.0.0/15",
	"198.51.100.0/24", "203.0.113.0/24", "224.0.0.0/4", "240.0.0.0/4", "255.255.255.255/32",
	"::/128", "::1/128", "fc00::/7", "fe80::/10", "ff00::/8", "2001:db8::/32",
)

var (
	nat64Prefix = netip.MustParsePrefix("64:ff9b::/96")
	sixToFour   = netip.MustParsePrefix("2002::/16")
)

func mustPrefixes(ss ...string) []netip.Prefix {
	out := make([]netip.Prefix, len(ss))
	for i, s := range ss {
		out[i] = netip.MustParsePrefix(s)
	}
	return out
}

// BlockedIP reports whether ip is a prohibited destination. IPv4-mapped
// (::ffff:a.b.c.d), NAT64 (64:ff9b::a.b.c.d) and 6to4 (2002:aabb:ccdd::)
// forms are checked against the IPv4 ranges they embed.
func BlockedIP(ip netip.Addr) bool {
	if !ip.IsValid() {
		return true
	}
	ip = ip.WithZone("")
	if ip.Is4In6() {
		return BlockedIP(ip.Unmap())
	}
	for _, p := range blockedPrefixes {
		if p.Contains(ip) {
			return true
		}
	}
	if ip.Is6() {
		b := ip.As16()
		if nat64Prefix.Contains(ip) {
			return BlockedIP(netip.AddrFrom4([4]byte{b[12], b[13], b[14], b[15]}))
		}
		if sixToFour.Contains(ip) {
			return BlockedIP(netip.AddrFrom4([4]byte{b[2], b[3], b[4], b[5]}))
		}
	}
	return false
}

// dialControl rejects the actual address being connected to. It runs for
// every resolved address the dialer tries, after DNS resolution.
func (p EgressPolicy) dialControl(_, address string, _ syscall.RawConn) error {
	host, portStr, err := net.SplitHostPort(address)
	if err != nil {
		return ErrBlockedDestination
	}
	ip, err := netip.ParseAddr(host)
	if err != nil || !p.addrAllowed(ip) {
		return ErrBlockedDestination
	}
	port, err := strconv.Atoi(portStr)
	if err != nil || !p.portAllowed(port) {
		return ErrBlockedDestination
	}
	return nil
}

// Dialer returns a dialer whose every connection passes the connect-time
// address check.
func (p EgressPolicy) Dialer(timeout time.Duration) *net.Dialer {
	return &net.Dialer{Timeout: timeout, Control: p.dialControl, Resolver: p.Resolver}
}

// Webhook client timeouts and limits (OD-9).
const (
	ConnectTimeout      = 5 * time.Second
	TLSHandshakeTimeout = 5 * time.Second
	RequestTimeout      = 10 * time.Second
	MaxResponseBytes    = 64 << 10
)

// NewHTTPClient returns the only HTTP client used for webhook egress:
// environment proxies are ignored (Proxy = nil), redirects are never
// followed, certificates are always verified, and every connection passes
// the connect-time address check.
func (p EgressPolicy) NewHTTPClient() *http.Client {
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            p.Dialer(ConnectTimeout).DialContext,
		TLSHandshakeTimeout:    TLSHandshakeTimeout,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: p.RootCAs},
		MaxResponseHeaderBytes: 16 << 10,
		ResponseHeaderTimeout:  RequestTimeout,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      false,
	}
	return &http.Client{
		Transport: tr,
		Timeout:   RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		},
	}
}

// ---- Provider egress (Task 21, ADR-0011) ----
//
// Slack incoming webhooks and the PagerDuty Events API v2 use their own
// HTTP client. It has every Task 20 webhook setting (no proxy, no
// redirects, verified TLS 1.2+, bounded response, 5 s / 5 s / 10 s
// timeouts) plus a provider dial rule:
//
//   - FDDP_ENVIRONMENT=test: only loopback addresses may be dialled; any
//     other resolved address is refused before a connection is attempted
//     (egress_blocked). This is the test-environment provider lock: no test
//     can reach Slack or PagerDuty.
//   - otherwise: the Task 20 blocked ranges apply and the port must be 443.
//
// Provider hosts come only from the official documentation recorded in
// ADR-0011 (D-S1, D-P1, D-P4).

// SlackWebhookHost and SlackWebhookPathPrefix: the incoming-webhook host
// and path prefix documented by Slack (D-S1). Other hosts (for example the
// GovSlack domain noted under D-S6) need an approved amendment (OD-4 A).
const (
	SlackWebhookHost       = "hooks.slack.com"
	SlackWebhookPathPrefix = "/services/"
)

// PagerDutyEventsHosts: the Events API v2 hosts of the US and EU service
// regions (D-P1, D-P4). PagerDutyEventsPath is the enqueue path (D-P2).
var PagerDutyEventsHosts = []string{"events.pagerduty.com", "events.eu.pagerduty.com"}

const (
	PagerDutyEventsPath       = "/v2/enqueue"
	DefaultPagerDutyEventsURL = "https://events.pagerduty.com/v2/enqueue"
)

var providerDials struct{ loopback, other, refused atomic.Int64 }

// ProviderDialCounts reports the connections the provider clients of this
// process actually attempted, to loopback and to non-loopback addresses,
// and how many dials the provider rule refused before connecting (SP-39
// instrumentation).
func ProviderDialCounts() (loopback, nonLoopback, refused int64) {
	return providerDials.loopback.Load(), providerDials.other.Load(), providerDials.refused.Load()
}

// ProviderAddressAllowed is the provider dial rule (see above).
func ProviderAddressAllowed(ip netip.Addr, port int, testEnv bool) bool {
	if !ip.IsValid() {
		return false
	}
	if testEnv {
		return ip.Unmap().IsLoopback()
	}
	return !BlockedIP(ip) && port == 443
}

func providerDialControl(testEnv bool) func(string, string, syscall.RawConn) error {
	return func(_, address string, _ syscall.RawConn) error {
		host, portStr, err := net.SplitHostPort(address)
		if err != nil {
			providerDials.refused.Add(1)
			return ErrBlockedDestination
		}
		ip, err := netip.ParseAddr(host)
		port, perr := strconv.Atoi(portStr)
		if err != nil || perr != nil || !ProviderAddressAllowed(ip, port, testEnv) {
			providerDials.refused.Add(1)
			return ErrBlockedDestination
		}
		if ip.Unmap().IsLoopback() {
			providerDials.loopback.Add(1)
		} else {
			providerDials.other.Add(1)
		}
		return nil
	}
}

// newProviderHTTPClient returns the provider HTTP client. testEnv is fixed
// at construction from FDDP_ENVIRONMENT.
func (p EgressPolicy) newProviderHTTPClient() *http.Client {
	d := &net.Dialer{Timeout: ConnectTimeout, Control: providerDialControl(IsTestEnvironment()), Resolver: p.Resolver}
	tr := &http.Transport{
		Proxy:                  nil,
		DialContext:            d.DialContext,
		TLSHandshakeTimeout:    TLSHandshakeTimeout,
		TLSClientConfig:        &tls.Config{MinVersion: tls.VersionTLS12, RootCAs: p.RootCAs},
		MaxResponseHeaderBytes: 16 << 10,
		ResponseHeaderTimeout:  RequestTimeout,
		DisableKeepAlives:      true,
		ForceAttemptHTTP2:      false,
	}
	return &http.Client{Transport: tr, Timeout: RequestTimeout,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
}
