package delivery

import (
	"context"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
)

// NS-76: every blocked range, including IPv4-mapped, NAT64 and 6to4
// forms, is refused; public addresses are allowed.
func TestBlockedIP(t *testing.T) {
	blocked := []string{
		"0.0.0.0", "0.1.2.3", "10.0.0.1", "10.255.255.255", "100.64.0.1", "100.127.255.254", "127.0.0.1", "127.255.0.9",
		"169.254.169.254", "169.254.0.1", "172.16.0.1", "172.31.255.255", "192.0.0.8", "192.0.2.1", "192.168.1.1",
		"198.18.0.1", "198.19.255.255", "198.51.100.7", "203.0.113.9", "224.0.0.1", "239.255.255.250", "240.0.0.1",
		"255.255.255.255", "::", "::1", "fc00::1", "fd00:ec2::254", "fe80::1", "ff02::1", "2001:db8::1",
		// IPv4-mapped, NAT64 and 6to4 forms of blocked IPv4 addresses.
		"::ffff:127.0.0.1", "::ffff:169.254.169.254", "::ffff:10.1.2.3", "64:ff9b::7f00:1", "64:ff9b::a9fe:a9fe",
		"64:ff9b::c0a8:101", "2002:7f00:1::", "2002:a9fe:a9fe::1", "2002:0a00:0001::",
	}
	for _, s := range blocked {
		if !BlockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s must be blocked", s)
		}
	}
	allowed := []string{"93.184.216.34", "1.1.1.1", "8.8.8.8", "100.128.0.1", "172.32.0.1", "2606:4700:4700::1111",
		"::ffff:93.184.216.34", "64:ff9b::5db8:d822", "2002:5db8:d822::1"}
	for _, s := range allowed {
		if BlockedIP(netip.MustParseAddr(s)) {
			t.Errorf("%s must be allowed", s)
		}
	}
	if !BlockedIP(netip.Addr{}) {
		t.Error("the zero address must be blocked")
	}
}

// NS-10 / NS-76: URL rules.
func TestValidateURL(t *testing.T) {
	p := EgressPolicy{AllowedPorts: map[int]bool{443: true, 8443: true}}
	ok := []string{"https://hooks.example.com/x", "https://hooks.example.com:8443/a?b=c", "https://93.184.216.34/h", "https://[2606:4700:4700::1111]/h"}
	for _, u := range ok {
		if _, err := p.ValidateURL(u); err != nil {
			t.Errorf("%s: %v", u, err)
		}
	}
	bad := map[string]string{
		"http://hooks.example.com/x":                     "scheme",
		"ftp://hooks.example.com/x":                      "scheme",
		"https://user:pw@hooks.example.com/x":            "userinfo",
		"https://user@hooks.example.com/x":               "userinfo",
		"https://hooks.example.com/x#frag":               "fragment",
		"https://hooks.example.com:444/x":                "port",
		"https://hooks.example.com:0/x":                  "port",
		"https://127.0.0.1/x":                            "address",
		"https://169.254.169.254/latest":                 "address",
		"https://[::1]/x":                                "address",
		"https://[::ffff:10.0.0.1]/x":                    "address",
		"https://bad_host.example.com/x":                 "host",
		"https:///x":                                     "host",
		"https://hooks.example.com/a b":                  "characters",
		"https://hooks.example.com/\r\nX-Evil:":          "characters",
		"https://" + strings.Repeat("a", 2040) + ".com/": "length",
	}
	for u, reason := range bad {
		_, err := p.ValidateURL(u)
		var ue *URLError
		if !errors.As(err, &ue) || ue.Reason != reason || !errors.Is(err, ErrInvalidURL) {
			t.Errorf("%q: got %v, want reason %s", u, err, reason)
		}
		if err != nil && strings.Contains(err.Error(), "example.com") {
			t.Errorf("error leaks the URL: %v", err)
		}
	}
}

// NS-60: the test override is honoured only with FDDP_ENVIRONMENT=test.
func TestEgressOverrideOnlyInTestEnvironment(t *testing.T) {
	for _, env := range []string{"", "production", "staging", "TEST", "local"} {
		t.Setenv(EnvironmentVar, env)
		if _, err := NewEgressPolicy("", true); err == nil {
			t.Errorf("override accepted with FDDP_ENVIRONMENT=%q", env)
		}
		if _, err := NewEgressPolicy("", false); err != nil {
			t.Errorf("no override must be accepted (%q): %v", env, err)
		}
	}
	t.Setenv(EnvironmentVar, "test")
	if p, err := NewEgressPolicy("", true); err != nil || !p.TestOverride {
		t.Fatalf("override in test environment: %v", err)
	}
	if _, err := NewEgressPolicy("443,abc", false); err == nil {
		t.Fatal("malformed port list accepted")
	}
	if p, _ := NewEgressPolicy("", false); !p.AllowedPorts[443] || len(p.AllowedPorts) != 1 {
		t.Fatalf("default ports: %v", p.AllowedPorts)
	}
}

// NS-76: proxies from the environment are never used; redirects are never
// followed; certificates are verified.
func TestHTTPClientSettings(t *testing.T) {
	c := EgressPolicy{}.NewHTTPClient()
	tr := c.Transport.(*http.Transport)
	if tr.Proxy != nil {
		t.Fatal("Transport.Proxy must be nil")
	}
	if tr.TLSClientConfig == nil || tr.TLSClientConfig.InsecureSkipVerify {
		t.Fatal("TLS verification must be enforced")
	}
	if c.CheckRedirect == nil || c.Timeout != RequestTimeout {
		t.Fatal("redirects must not be followed and the total timeout must be set")
	}
}

// fakeDNS answers every A query with ip and every other query with no
// answers (a minimal DNS responder for the rebinding test).
func fakeDNS(t *testing.T, ip [4]byte) *net.Resolver {
	t.Helper()
	pc, err := net.ListenPacket("udp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = pc.Close() })
	go func() {
		buf := make([]byte, 1500)
		for {
			n, addr, err := pc.ReadFrom(buf)
			if err != nil {
				return
			}
			q := buf[:n]
			if n < 12 {
				continue
			}
			// End of the question name.
			i := 12
			for i < n && q[i] != 0 {
				i += int(q[i]) + 1
			}
			if i+5 > n {
				continue
			}
			qtype := binary.BigEndian.Uint16(q[i+1:])
			question := q[12 : i+5]
			resp := make([]byte, 12, 64+len(question))
			copy(resp, q[:2])
			binary.BigEndian.PutUint16(resp[2:], 0x8180)
			binary.BigEndian.PutUint16(resp[4:], 1)
			if qtype == 1 {
				binary.BigEndian.PutUint16(resp[6:], 1)
			}
			resp = append(resp, question...)
			if qtype == 1 {
				resp = append(resp, 0xc0, 0x0c, 0, 1, 0, 1, 0, 0, 0, 0, 0, 4, ip[0], ip[1], ip[2], ip[3])
			}
			_, _ = pc.WriteTo(resp, addr)
		}
	}()
	return &net.Resolver{PreferGo: true, Dial: func(ctx context.Context, _, _ string) (net.Conn, error) {
		var d net.Dialer
		return d.DialContext(ctx, "udp", pc.LocalAddr().String())
	}}
}

func portOf(t *testing.T, raw string) int {
	t.Helper()
	u, _ := url.Parse(raw)
	p, _ := strconv.Atoi(u.Port())
	return p
}

// NS-44 / NS-76: a DNS name that resolves to a blocked address passes URL
// validation (names are not resolved there) but is refused at connect
// time, so DNS rebinding cannot reach a blocked address.
func TestConnectTimeCheckDefeatsRebinding(t *testing.T) {
	var hits atomic.Int64
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { hits.Add(1) }))
	defer srv.Close()
	pool := srv.Client().Transport.(*http.Transport).TLSClientConfig.RootCAs
	p := EgressPolicy{AllowedPorts: map[int]bool{portOf(t, srv.URL): true}, RootCAs: pool, Resolver: fakeDNS(t, [4]byte{127, 0, 0, 1})}
	target := "https://rebind.example.com:" + strconv.Itoa(portOf(t, srv.URL)) + "/hook"
	if _, err := p.ValidateURL(target); err != nil {
		t.Fatalf("validation must not resolve names: %v", err)
	}
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: target, Secret: []byte("s"), Body: []byte(`{}`), NotificationID: "n", EventID: "e", Attempt: 1})
	if res.Outcome != Permanent || res.Code != "egress_blocked" {
		t.Fatalf("got %+v, want permanent egress_blocked", res)
	}
	if hits.Load() != 0 {
		t.Fatal("the blocked destination was reached")
	}
	// A literal loopback URL is refused before any connection.
	res = NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: srv.URL, Secret: []byte("s"), Body: []byte(`{}`)})
	if res.Outcome != Permanent || res.Code != "invalid_url" {
		t.Fatalf("literal loopback: %+v", res)
	}
}

// NS-76: proxy environment variables are ignored, even for a name the
// standard library would proxy.
func TestProxyEnvironmentIgnored(t *testing.T) {
	var proxied atomic.Int64
	proxy := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { proxied.Add(1); w.WriteHeader(502) }))
	defer proxy.Close()
	var direct atomic.Int64
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) { direct.Add(1) }))
	defer srv.Close()
	t.Setenv("HTTP_PROXY", proxy.URL)
	t.Setenv("HTTPS_PROXY", proxy.URL)
	t.Setenv("http_proxy", proxy.URL)
	t.Setenv("NO_PROXY", "")
	p := EgressPolicy{TestOverride: true, Resolver: fakeDNS(t, [4]byte{127, 0, 0, 1})}
	target := "http://svc.example.com:" + strconv.Itoa(portOf(t, srv.URL)) + "/hook"
	res := NewWebhookClient(p).Send(context.Background(), WebhookRequest{URL: target, Secret: []byte("s"), Body: []byte(`{}`), Attempt: 1})
	if res.Outcome != Delivered || direct.Load() != 1 || proxied.Load() != 0 {
		t.Fatalf("result %+v direct=%d proxied=%d", res, direct.Load(), proxied.Load())
	}
}

// The override never opens private (non-loopback) ranges.
func TestOverrideStillBlocksPrivateRanges(t *testing.T) {
	p := EgressPolicy{TestOverride: true}
	for _, a := range []string{"10.0.0.1:80", "169.254.169.254:80", "192.168.0.1:443"} {
		if err := p.dialControl("tcp4", a, nil); !errors.Is(err, ErrBlockedDestination) {
			t.Errorf("%s allowed under override", a)
		}
	}
	if err := p.dialControl("tcp4", "127.0.0.1:8080", nil); err != nil {
		t.Errorf("loopback under override: %v", err)
	}
	if err := (EgressPolicy{}).dialControl("tcp4", "127.0.0.1:443", nil); !errors.Is(err, ErrBlockedDestination) {
		t.Error("loopback allowed without override")
	}
	if err := (EgressPolicy{}).dialControl("tcp4", "93.184.216.34:8443", nil); !errors.Is(err, ErrBlockedDestination) {
		t.Error("port outside the allowlist accepted at connect time")
	}
}
