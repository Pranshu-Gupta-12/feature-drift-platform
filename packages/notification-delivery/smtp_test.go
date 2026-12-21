package delivery

import (
	"context"
	"crypto/tls"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/feature-drift-platform/packages/notification-delivery/smtptest"
)

func startSMTP(t *testing.T, withTLS bool) (*smtptest.Server, SMTPConfig) {
	t.Helper()
	var serverTLS *tls.Config
	cfg := SMTPConfig{From: "alerts@fddp.example", MessageIDDomain: "notifications.fddp.example", RequireSTARTTLS: withTLS}
	if withTLS {
		st, pool, err := smtptest.SelfSignedTLS()
		if err != nil {
			t.Fatal(err)
		}
		serverTLS = st
		cfg.TLSConfig = &tls.Config{RootCAs: pool, MinVersion: tls.VersionTLS12}
	}
	srv, err := smtptest.Start(serverTLS)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(srv.Close)
	cfg.Host, cfg.Port = srv.Addr()
	return srv, cfg
}

func msg() EmailMessage {
	return EmailMessage{To: "ops@example.com", Subject: "[FDDP] Drift alert (warning) 33333333-3333-4333-8333-333333333333",
		Body: "feature: age\nvalue: 0.31\n", MessageIDLocal: "44444444-4444-5444-8444-444444444444", Date: time.Unix(1_800_000_000, 0)}
}

// NS-45 / NS-77: delivery over STARTTLS with the fixed subject, one
// recipient, deterministic Message-ID and a plain-text body.
func TestMailerDeliversOverSTARTTLS(t *testing.T) {
	srv, cfg := startSMTP(t, true)
	res := NewMailer(cfg).Send(context.Background(), msg())
	if res.Outcome != Delivered || res.Code != "smtp_2xx" {
		t.Fatalf("result %+v", res)
	}
	got := srv.Messages()
	if len(got) != 1 || !got[0].TLS || len(got[0].To) != 1 || got[0].To[0] != "ops@example.com" || got[0].From != cfg.From {
		t.Fatalf("messages %+v", got)
	}
	d := got[0].Data
	for _, want := range []string{
		"Message-ID: <44444444-4444-5444-8444-444444444444@notifications.fddp.example>\r\n",
		"Subject: [FDDP] Drift alert (warning) 33333333-3333-4333-8333-333333333333\r\n",
		"Auto-Submitted: auto-generated\r\n", "Content-Type: text/plain; charset=utf-8\r\n", "feature: age",
	} {
		if !strings.Contains(d, want) {
			t.Errorf("message lacks %q:\n%s", want, d)
		}
	}
	// The same notification gets the same Message-ID on every attempt.
	_ = NewMailer(cfg).Send(context.Background(), msg())
	if a, b := srv.Messages()[0].Data, srv.Messages()[1].Data; headerOf(a, "Message-ID") != headerOf(b, "Message-ID") {
		t.Fatal("Message-ID is not deterministic")
	}
}

func headerOf(data, name string) string {
	for _, l := range strings.Split(data, "\r\n") {
		if strings.HasPrefix(l, name+": ") {
			return l
		}
	}
	return ""
}

// NS-46: SMTP 4xx transient, 5xx permanent, at every stage.
func TestMailerClassification(t *testing.T) {
	for stage, cases := range map[string][2]string{
		"MAIL": {"451 4.3.0 try later", "550 5.7.1 rejected"},
		"RCPT": {"452 4.2.2 mailbox full", "550 5.1.1 no such user"},
		"DATA": {"421 4.4.2 timeout", "554 5.6.0 rejected"},
	} {
		srv, cfg := startSMTP(t, true)
		srv.SetReply(stage, cases[0])
		if r := NewMailer(cfg).Send(context.Background(), msg()); r.Outcome != Transient || r.Code != "smtp_4xx" {
			t.Errorf("%s 4xx: %+v", stage, r)
		}
		srv.SetReply(stage, cases[1])
		if r := NewMailer(cfg).Send(context.Background(), msg()); r.Outcome != Permanent || r.Code != "smtp_5xx" {
			t.Errorf("%s 5xx: %+v", stage, r)
		}
		if len(srv.Messages()) != 0 {
			t.Errorf("%s: message recorded despite rejection", stage)
		}
	}
}

// STARTTLS is required: a server that does not offer it gets nothing.
func TestMailerRequiresSTARTTLS(t *testing.T) {
	srv, cfg := startSMTP(t, false)
	cfg.RequireSTARTTLS = true
	r := NewMailer(cfg).Send(context.Background(), msg())
	if r.Outcome != Transient || r.Code != "smtp_starttls_unavailable" || len(srv.Messages()) != 0 {
		t.Fatalf("result %+v", r)
	}
	// Plaintext only when explicitly configured (test environments).
	cfg.RequireSTARTTLS = false
	if r := NewMailer(cfg).Send(context.Background(), msg()); r.Outcome != Delivered || srv.Messages()[0].TLS {
		t.Fatalf("plaintext test delivery: %+v", r)
	}
}

func TestMailerConnectErrorTransient(t *testing.T) {
	srv, cfg := startSMTP(t, true)
	srv.Close()
	if r := NewMailer(cfg).Send(context.Background(), msg()); r.Outcome != Transient {
		t.Fatalf("result %+v", r)
	}
}

// NS-09 / NS-77: recipients and header values cannot inject headers.
func TestHeaderInjectionRejected(t *testing.T) {
	cfg := SMTPConfig{From: "alerts@fddp.example", MessageIDDomain: "notifications.fddp.example"}
	for name, m := range map[string]EmailMessage{
		"CRLF in To":         {To: "ops@example.com\r\nBcc: x@evil.example", Subject: "s", MessageIDLocal: "id"},
		"LF in subject":      {To: "ops@example.com", Subject: "s\nBcc: x@evil.example", MessageIDLocal: "id"},
		"CR in message id":   {To: "ops@example.com", Subject: "s", MessageIDLocal: "id\rX"},
		"display name":       {To: "Ops <ops@example.com>", Subject: "s", MessageIDLocal: "id"},
		"two recipients":     {To: "a@example.com,b@example.com", Subject: "s", MessageIDLocal: "id"},
		"angle in id":        {To: "ops@example.com", Subject: "s", MessageIDLocal: "<id>"},
		"tab in subject":     {To: "ops@example.com", Subject: "s\tx", MessageIDLocal: "id"},
		"empty message id":   {To: "ops@example.com", Subject: "s"},
		"unicode line sep":   {To: "ops@example.com", Subject: "s\u0085x", MessageIDLocal: "id"},
		"recipient too long": {To: strings.Repeat("a", 250) + "@example.com", Subject: "s", MessageIDLocal: "id"},
	} {
		if _, err := cfg.BuildMessage(m); !errors.Is(err, ErrHeaderInjection) {
			t.Errorf("%s: %v", name, err)
		}
	}
	// Body control characters are normalized; tenant text is sanitized.
	if SanitizeText("age\r\nBcc: x\x00\x1b") != "ageBcc: x" {
		t.Fatalf("SanitizeText: %q", SanitizeText("age\r\nBcc: x\x00\x1b"))
	}
	raw, err := cfg.BuildMessage(EmailMessage{To: "ops@example.com", Subject: "s", MessageIDLocal: "id", Body: "a\rb\nc"})
	if err != nil || strings.Contains(string(raw), "\r\r") {
		t.Fatalf("body normalization: %v", err)
	}
}

func TestValidateRecipientAndMask(t *testing.T) {
	for _, ok := range []string{"ops@example.com", "a.b+c@sub.example.co"} {
		if !ValidateRecipient(ok) {
			t.Errorf("%s rejected", ok)
		}
	}
	for _, bad := range []string{"", "ops", "ops@", "@example.com", "ops@ex ample.com", "ops@example.com\n", "o\"ps@example.com", "ops@-bad-.com"} {
		if ValidateRecipient(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
	if MaskEmail("alice@example.com") != "a***@example.com" || MaskEmail("x") != "***" {
		t.Fatal("MaskEmail")
	}
}

// NS-59: SMTP configuration validation; plaintext only in tests.
func TestSMTPConfigValidation(t *testing.T) {
	base := SMTPConfig{Host: "smtp.example.com", Port: 587, From: "alerts@fddp.example", MessageIDDomain: "fddp.example", RequireSTARTTLS: true}
	if err := base.Validate(); err != nil {
		t.Fatal(err)
	}
	for name, mut := range map[string]func(*SMTPConfig){
		"host":     func(c *SMTPConfig) { c.Host = "" },
		"port":     func(c *SMTPConfig) { c.Port = 0 },
		"from":     func(c *SMTPConfig) { c.From = "not an address" },
		"msgid":    func(c *SMTPConfig) { c.MessageIDDomain = "" },
		"userpass": func(c *SMTPConfig) { c.Username = "u" },
	} {
		c := base
		mut(&c)
		if err := c.Validate(); err == nil {
			t.Errorf("%s accepted", name)
		}
	}
	plain := base
	plain.RequireSTARTTLS = false
	t.Setenv(EnvironmentVar, "production")
	if err := plain.Validate(); err == nil {
		t.Fatal("plaintext SMTP accepted outside test environment")
	}
	t.Setenv(EnvironmentVar, "test")
	if err := plain.Validate(); err != nil {
		t.Fatalf("plaintext SMTP in test environment: %v", err)
	}
	t.Setenv("SMTP_HOST", "smtp.example.com")
	t.Setenv("SMTP_PORT", "2525")
	t.Setenv("SMTP_FROM", "alerts@fddp.example")
	t.Setenv("SMTP_MESSAGE_ID_DOMAIN", "fddp.example")
	t.Setenv("SMTP_PASSWORD", "")
	t.Setenv("SMTP_USERNAME", "")
	t.Setenv("SMTP_REQUIRE_STARTTLS", "maybe")
	if _, err := SMTPConfigFromEnv(); err == nil || !strings.Contains(err.Error(), "SMTP_REQUIRE_STARTTLS") {
		t.Fatalf("invalid flag: %v", err)
	}
	t.Setenv("SMTP_REQUIRE_STARTTLS", "")
	if c, err := SMTPConfigFromEnv(); err != nil || c.Port != 2525 || !c.RequireSTARTTLS {
		t.Fatalf("from env: %+v %v", c, err)
	}
}
