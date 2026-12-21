// Package smtptest is a minimal in-repository SMTP responder for LOCAL
// tests (approved scope OD-13). It speaks just enough SMTP for net/smtp
// (EHLO, optional STARTTLS, MAIL, RCPT, DATA, RSET, NOOP, QUIT), records
// accepted messages and can be told to answer a stage with a fixed reply.
//
// It is NOT real SMTP verification: results obtained with it never count
// for the real-infrastructure criterion NS-85, which needs a real SMTP
// server in the external verification kit.
package smtptest

import (
	"bufio"
	"crypto/tls"
	"net"
	"strings"
	"sync"
)

// Message is one accepted message.
type Message struct {
	From string
	To   []string
	Data string
	TLS  bool
}

// Server is a running responder on 127.0.0.1.
type Server struct {
	ln  net.Listener
	tls *tls.Config

	mu       sync.Mutex
	messages []Message
	// Replies overrides the reply of a stage ("MAIL", "RCPT", "DATA" for
	// the reply after the message body) with a full reply line such as
	// "451 4.3.0 try again" or "550 5.1.1 no such user".
	replies map[string]string
	// onData runs after a message body has been received and before the
	// reply (tests use it to observe the client's state mid-send).
	onData func()
	wg     sync.WaitGroup
	closed bool
}

// OnData installs a callback that runs after each message body is
// received and before the server replies to it.
func (s *Server) OnData(f func()) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.onData = f
}

// Start listens on 127.0.0.1:0. With tlsConfig non-nil the server offers
// STARTTLS.
func Start(tlsConfig *tls.Config) (*Server, error) {
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	s := &Server{ln: ln, tls: tlsConfig, replies: map[string]string{}}
	s.wg.Add(1)
	go s.serve()
	return s, nil
}

// Addr returns host and port.
func (s *Server) Addr() (string, int) {
	a := s.ln.Addr().(*net.TCPAddr)
	return a.IP.String(), a.Port
}

// SetReply overrides the reply of a stage; an empty reply restores the
// default.
func (s *Server) SetReply(stage, reply string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if reply == "" {
		delete(s.replies, stage)
		return
	}
	s.replies[stage] = reply
}

func (s *Server) reply(stage, def string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if r, ok := s.replies[stage]; ok {
		return r
	}
	return def
}

// Messages returns the accepted messages.
func (s *Server) Messages() []Message {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]Message(nil), s.messages...)
}

// Close stops the server.
func (s *Server) Close() {
	s.mu.Lock()
	s.closed = true
	s.mu.Unlock()
	_ = s.ln.Close()
	s.wg.Wait()
}

func (s *Server) serve() {
	defer s.wg.Done()
	for {
		c, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.wg.Add(1)
		go func() {
			defer s.wg.Done()
			s.session(c)
		}()
	}
}

func (s *Server) session(c net.Conn) {
	defer c.Close()
	rw := bufio.NewReadWriter(bufio.NewReader(c), bufio.NewWriter(c))
	send := func(line string) bool {
		_, err := rw.WriteString(line + "\r\n")
		return err == nil && rw.Flush() == nil
	}
	if !send("220 smtptest ready") {
		return
	}
	var cur Message
	tlsOn := false
	for {
		line, err := rw.ReadString('\n')
		if err != nil {
			return
		}
		line = strings.TrimRight(line, "\r\n")
		verb := strings.ToUpper(line)
		if i := strings.IndexByte(verb, ' '); i >= 0 {
			verb = verb[:i]
		}
		switch verb {
		case "EHLO", "HELO":
			lines := []string{"250-smtptest", "250-8BITMIME"}
			if s.tls != nil && !tlsOn {
				lines = append(lines, "250-STARTTLS")
			}
			lines = append(lines, "250 AUTH PLAIN")
			for _, l := range lines {
				if !send(l) {
					return
				}
			}
		case "STARTTLS":
			if s.tls == nil || tlsOn {
				send("454 TLS not available")
				continue
			}
			if !send("220 go ahead") {
				return
			}
			tc := tls.Server(c, s.tls)
			if tc.Handshake() != nil {
				return
			}
			c = tc
			rw = bufio.NewReadWriter(bufio.NewReader(tc), bufio.NewWriter(tc))
			tlsOn = true
			cur = Message{}
		case "AUTH":
			send("235 2.7.0 authenticated")
		case "MAIL":
			cur = Message{From: argAddr(line), TLS: tlsOn}
			send(s.reply("MAIL", "250 2.1.0 ok"))
		case "RCPT":
			r := s.reply("RCPT", "250 2.1.5 ok")
			if strings.HasPrefix(r, "250") {
				cur.To = append(cur.To, argAddr(line))
			}
			send(r)
		case "DATA":
			if !send("354 end with <CRLF>.<CRLF>") {
				return
			}
			var b strings.Builder
			for {
				l, err := rw.ReadString('\n')
				if err != nil {
					return
				}
				if l == ".\r\n" || l == ".\n" {
					break
				}
				l = strings.TrimPrefix(l, ".")
				b.WriteString(l)
			}
			cur.Data = b.String()
			s.mu.Lock()
			hook := s.onData
			s.mu.Unlock()
			if hook != nil {
				hook()
			}
			r := s.reply("DATA", "250 2.0.0 queued")
			if strings.HasPrefix(r, "250") {
				s.mu.Lock()
				s.messages = append(s.messages, cur)
				s.mu.Unlock()
			}
			send(r)
			cur = Message{}
		case "RSET", "NOOP":
			send("250 ok")
		case "QUIT":
			send("221 bye")
			return
		default:
			send("502 not implemented")
		}
	}
}

func argAddr(line string) string {
	i, j := strings.IndexByte(line, '<'), strings.IndexByte(line, '>')
	if i < 0 || j < i {
		return ""
	}
	return line[i+1 : j]
}
