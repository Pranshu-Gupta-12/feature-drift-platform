package main

import (
	"context"
	"fmt"
	"strings"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const maxUnsent = 50 // messages kept for an operator while no e-mail can be sent

var ist = time.FixedZone("IST", 5*3600+30*60)

type sendFunc func(ctx context.Context, to, subject, body string) delivery.Result

// mailer tells every operator each piece of news once.
type mailer struct {
	operators []string
	site      string
	send      sendFunc
	unsent    map[string][]news
}

func newMailer(operators []string, site string, send sendFunc) *mailer {
	return &mailer{operators: operators, site: site, send: send, unsent: map[string][]news{}}
}

// deliver sends what is new and what could not be sent before. Its errors
// hold a code and no address.
func (m *mailer) deliver(ctx context.Context, fresh []news) []error {
	var errs []error
	for _, to := range m.operators {
		list := append(m.unsent[to], fresh...)
		if len(list) == 0 {
			continue
		}
		subject, body := m.message(list)
		r := m.send(ctx, to, subject, body)
		if r.Outcome != delivery.Delivered {
			errs = append(errs, fmt.Errorf("e-mail to an operator not sent: %s", r.Code))
		}
		if r.Outcome == delivery.Transient {
			m.unsent[to] = append([]news(nil), list[max(len(list)-maxUnsent, 0):]...)
		} else {
			delete(m.unsent, to)
		}
	}
	return errs
}

func (m *mailer) message(list []news) (subject, body string) {
	var b strings.Builder
	for _, n := range list {
		at := n.at.In(ist).Format("2 Jan 2006, 3:04 pm")
		if n.solved {
			fmt.Fprintf(&b, "Solved: %s\nAt %s.\n\n", n.text, at)
		} else {
			fmt.Fprintf(&b, "%s\nSince %s.\n\n", n.text, at)
		}
	}
	fmt.Fprintf(&b, "Health page: %s\nTimes are in Indian Standard Time (IST).\n", m.site)

	subject, _, _ = strings.Cut(b.String(), "\n")
	if len(list) > 1 {
		subject = fmt.Sprintf("%d health messages", len(list))
	} else if strings.ContainsFunc(subject, func(r rune) bool { return r > 126 }) {
		subject = "1 health message" // a workspace's name that a subject line cannot carry as it is
	}
	return "Feature Drift: " + subject, b.String()
}
