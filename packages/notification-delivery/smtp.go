package delivery

import (
	"bytes"
	"context"
	"crypto/tls"
	"errors"
	"mime/quotedprintable"
	"net"
	"net/mail"
	"net/smtp"
	"net/textproto"
	"os"
	"strconv"
	"strings"
	"time"
	"unicode"
)

// SMTP client (OD-7, OD-10, approved scope §5.5, §8.2). Email delivery is
// AT-LEAST-ONCE: a crash between the server's acceptance and the caller
// recording it can send a duplicate; the deterministic Message-ID lets
// some mail systems collapse duplicates but nothing guarantees it.

// SMTP timeouts.
const (
	SMTPDialTimeout = 10 * time.Second
	SMTPTimeout     = 30 * time.Second
	// MaxEmailAddress bounds a recipient address.
	MaxEmailAddress = 254
)

// SMTPConfig is platform configuration only (never tenant-supplied).
type SMTPConfig struct {
	Host            string
	Port            int
	Username        string
	Password        string
	From            string
	MessageIDDomain string
	RequireSTARTTLS bool
	// TLSConfig overrides the STARTTLS client configuration (tests only;
	// ServerName is always set to Host).
	TLSConfig *tls.Config
}

// ErrSMTPConfig: missing or invalid SMTP configuration. The message names
// the variable, never its value.
type ErrSMTPConfig struct{ Var string }

func (e *ErrSMTPConfig) Error() string { return "delivery: invalid SMTP configuration: " + e.Var }

// SMTPConfigFromEnv reads SMTP_HOST, SMTP_PORT, SMTP_USERNAME,
// SMTP_PASSWORD, SMTP_FROM, SMTP_MESSAGE_ID_DOMAIN and
// SMTP_REQUIRE_STARTTLS (default true; false only with
// FDDP_ENVIRONMENT=test).
func SMTPConfigFromEnv() (SMTPConfig, error) {
	c := SMTPConfig{
		Host: os.Getenv("SMTP_HOST"), Username: os.Getenv("SMTP_USERNAME"), Password: os.Getenv("SMTP_PASSWORD"),
		From: os.Getenv("SMTP_FROM"), MessageIDDomain: os.Getenv("SMTP_MESSAGE_ID_DOMAIN"), RequireSTARTTLS: true,
	}
	port := os.Getenv("SMTP_PORT")
	if port == "" {
		port = "587"
	}
	n, err := strconv.Atoi(port)
	if err != nil || n < 1 || n > 65535 {
		return SMTPConfig{}, &ErrSMTPConfig{Var: "SMTP_PORT"}
	}
	c.Port = n
	switch v := os.Getenv("SMTP_REQUIRE_STARTTLS"); v {
	case "", "true":
	case "false":
		c.RequireSTARTTLS = false
	default:
		return SMTPConfig{}, &ErrSMTPConfig{Var: "SMTP_REQUIRE_STARTTLS"}
	}
	return c, c.Validate()
}

// Validate checks required fields and refuses plaintext SMTP outside
// FDDP_ENVIRONMENT=test.
func (c SMTPConfig) Validate() error {
	switch {
	case c.Host == "" || strings.ContainsAny(c.Host, " \r\n/"):
		return &ErrSMTPConfig{Var: "SMTP_HOST"}
	case c.Port < 1 || c.Port > 65535:
		return &ErrSMTPConfig{Var: "SMTP_PORT"}
	case !validAddress(c.From):
		return &ErrSMTPConfig{Var: "SMTP_FROM"}
	case !validHostname(c.MessageIDDomain):
		return &ErrSMTPConfig{Var: "SMTP_MESSAGE_ID_DOMAIN"}
	case !c.RequireSTARTTLS && !IsTestEnvironment():
		return &ErrSMTPConfig{Var: "SMTP_REQUIRE_STARTTLS"}
	case (c.Username == "") != (c.Password == ""):
		return &ErrSMTPConfig{Var: "SMTP_USERNAME/SMTP_PASSWORD"}
	}
	return nil
}

// ValidateRecipient applies the recipient rules: one bare address
// (no display name), at most 254 characters, no CR/LF or control
// characters, parseable by net/mail.
func ValidateRecipient(addr string) bool { return validAddress(addr) }

func validAddress(addr string) bool {
	if addr == "" || len(addr) > MaxEmailAddress {
		return false
	}
	for _, r := range addr {
		if r < 0x21 || r == 0x7f || r == ',' || r == ';' || r == '<' || r == '>' || r == '"' {
			return false
		}
	}
	a, err := mail.ParseAddress(addr)
	if err != nil || a.Name != "" || a.Address != addr {
		return false
	}
	at := strings.LastIndexByte(addr, '@')
	return at > 0 && validHostname(addr[at+1:])
}

// MaskEmail returns "a***@example.com" (first character of the local part
// and the domain). Used only in API responses to Owners and Admins.
func MaskEmail(addr string) string {
	at := strings.LastIndexByte(addr, '@')
	if at < 1 {
		return "***"
	}
	return addr[:1] + "***@" + addr[at+1:]
}

// SanitizeText removes control characters (keeping none) from a
// tenant-derived value before it is placed in a message body.
func SanitizeText(s string) string {
	return strings.Map(func(r rune) rune {
		if unicode.IsControl(r) {
			return -1
		}
		return r
	}, s)
}

// EmailMessage is one plain-text message. Header values must not contain
// CR or LF (BuildMessage rejects them); callers never place tenant text in
// headers.
type EmailMessage struct {
	To      string
	Subject string
	Body    string
	// MessageIDLocal is the local part of the deterministic Message-ID
	// (the notification id).
	MessageIDLocal string
	Date           time.Time
}

// ErrHeaderInjection: a header value contained CR, LF or another control
// character.
var ErrHeaderInjection = errors.New("delivery: invalid email header value")

// BuildMessage renders RFC 5322 bytes with CRLF line endings, a
// quoted-printable UTF-8 body and the deterministic Message-ID
// <MessageIDLocal@MessageIDDomain>.
func (c SMTPConfig) BuildMessage(m EmailMessage) ([]byte, error) {
	for _, v := range []string{m.To, m.Subject, m.MessageIDLocal, c.From, c.MessageIDDomain} {
		for _, r := range v {
			if unicode.IsControl(r) {
				return nil, ErrHeaderInjection
			}
		}
	}
	if !validAddress(m.To) || m.MessageIDLocal == "" || strings.ContainsAny(m.MessageIDLocal, "<>@ ") {
		return nil, ErrHeaderInjection
	}
	var b bytes.Buffer
	h := func(k, v string) { b.WriteString(k + ": " + v + "\r\n") }
	h("From", c.From)
	h("To", m.To)
	h("Subject", m.Subject)
	h("Date", m.Date.UTC().Format(time.RFC1123Z))
	h("Message-ID", "<"+m.MessageIDLocal+"@"+c.MessageIDDomain+">")
	h("Auto-Submitted", "auto-generated")
	h("MIME-Version", "1.0")
	h("Content-Type", "text/plain; charset=utf-8")
	h("Content-Transfer-Encoding", "quoted-printable")
	b.WriteString("\r\n")
	body := strings.ReplaceAll(strings.ReplaceAll(m.Body, "\r\n", "\n"), "\r", "\n")
	qp := quotedprintable.NewWriter(&b)
	if _, err := qp.Write([]byte(strings.ReplaceAll(body, "\n", "\r\n"))); err != nil {
		return nil, err
	}
	if err := qp.Close(); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// Mailer sends messages through the configured relay.
type Mailer struct {
	cfg  SMTPConfig
	now  func() time.Time
	dial func(ctx context.Context, network, addr string) (net.Conn, error)
}

// NewMailer returns a Mailer (cfg must be valid).
func NewMailer(cfg SMTPConfig) *Mailer {
	d := &net.Dialer{Timeout: SMTPDialTimeout}
	return &Mailer{cfg: cfg, now: time.Now, dial: d.DialContext}
}

// Config returns the mailer's configuration.
func (m *Mailer) Config() SMTPConfig { return m.cfg }

// Send delivers one message: 2xx acceptance → Delivered; SMTP 4xx,
// connection errors and timeouts → Transient; SMTP 5xx → Permanent. A
// required STARTTLS that the server does not offer is Transient
// ("smtp_starttls_unavailable"). The result never carries addresses or
// server text.
func (m *Mailer) Send(ctx context.Context, msg EmailMessage) Result {
	raw, err := m.cfg.BuildMessage(msg)
	if err != nil {
		return Result{Outcome: Permanent, Code: "invalid_message"}
	}
	ctx, cancel := context.WithTimeout(ctx, SMTPTimeout)
	defer cancel()
	addr := net.JoinHostPort(m.cfg.Host, strconv.Itoa(m.cfg.Port))
	conn, err := m.dial(ctx, "tcp", addr)
	if err != nil {
		return smtpResult(err)
	}
	defer conn.Close()
	if dl, ok := ctx.Deadline(); ok {
		_ = conn.SetDeadline(dl)
	}
	c, err := smtp.NewClient(conn, m.cfg.Host)
	if err != nil {
		return smtpResult(err)
	}
	defer c.Close()
	if err := c.Hello(m.cfg.MessageIDDomain); err != nil {
		return smtpResult(err)
	}
	if ok, _ := c.Extension("STARTTLS"); ok {
		tc := &tls.Config{MinVersion: tls.VersionTLS12}
		if m.cfg.TLSConfig != nil {
			tc = m.cfg.TLSConfig.Clone()
		}
		tc.ServerName = m.cfg.Host
		if err := c.StartTLS(tc); err != nil {
			return Result{Outcome: Transient, Code: "smtp_tls_error"}
		}
	} else if m.cfg.RequireSTARTTLS {
		return Result{Outcome: Transient, Code: "smtp_starttls_unavailable"}
	}
	if m.cfg.Username != "" {
		if err := c.Auth(smtp.PlainAuth("", m.cfg.Username, m.cfg.Password, m.cfg.Host)); err != nil {
			return smtpResult(err)
		}
	}
	if err := c.Mail(m.cfg.From); err != nil {
		return smtpResult(err)
	}
	if err := c.Rcpt(msg.To); err != nil {
		return smtpResult(err)
	}
	w, err := c.Data()
	if err != nil {
		return smtpResult(err)
	}
	if _, err := w.Write(raw); err != nil {
		return smtpResult(err)
	}
	if err := w.Close(); err != nil {
		return smtpResult(err)
	}
	_ = c.Quit()
	return Result{Outcome: Delivered, Code: "smtp_2xx"}
}

func smtpResult(err error) Result {
	var te *textproto.Error
	if errors.As(err, &te) {
		switch {
		case te.Code >= 500:
			return Result{Outcome: Permanent, Code: "smtp_5xx"}
		case te.Code >= 400:
			return Result{Outcome: Transient, Code: "smtp_4xx"}
		}
	}
	var ne net.Error
	if errors.Is(err, context.DeadlineExceeded) || (errors.As(err, &ne) && ne.Timeout()) {
		return Result{Outcome: Transient, Code: "timeout"}
	}
	return Result{Outcome: Transient, Code: "smtp_connect_error"}
}
