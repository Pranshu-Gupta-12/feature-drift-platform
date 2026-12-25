// Command platform-health checks every 15 seconds how the platform itself is
// doing, for the operator's Health page (Task 42, ADR-0040): whether each
// background program runs, how much work waits and for how long, and whether
// the queue and the database answer. It keeps the last 24 hours for the page's
// two graphs, and e-mails the operator when a warning begins and when it is
// solved.
//
// It only reads. It follows the queue beside the platform's programs, without
// a consumer group, and keeps the arrival times in memory; from a prediction it
// takes the workspace and nothing else. In the database it may call the two
// functions of migration 0043. Its answer names workspaces: only the API
// gateway may ask for it, and it must never be reachable from outside.
package main

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"strconv"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
)

const readTimeout = 7 * time.Second // of one check: the queue and the database each

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("platform-health exiting with error", "event", "shutdown", "reason", "error", "error", err.Error())
		os.Exit(1)
	}
}

func run(log *slog.Logger) error {
	cfg, err := loadConfig()
	if err != nil {
		return err
	}
	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()
	// Neither has to answer now: that they do not is what this program reports.
	pool, err := pgxpool.New(ctx, cfg.DSN)
	if err != nil {
		return errors.New("the database settings are not valid")
	}
	defer pool.Close()
	queue, err := newQueueReader(cfg.Brokers, cfg.Required)
	if err != nil {
		return err
	}
	defer queue.close()

	watch := newWatcher()
	srv := &http.Server{Addr: cfg.Addr, ReadHeaderTimeout: 5 * time.Second, WriteTimeout: 15 * time.Second, Handler: newHandler(cfg.Token, watch.latest)}
	failed := make(chan error, 2)
	go func() { failed <- srv.ListenAndServe() }()
	go func() {
		if err := queue.follow(ctx); err != nil {
			failed <- err
		}
	}()
	go keepChecking(ctx, log, watch, newMailer(cfg.Operators, cfg.Site, smtpSender(cfg.SMTP)), queue, pool)
	log.Info("platform-health started", "event", "worker_started", "address", cfg.Addr, "required_programs", cfg.Required, "operators", len(cfg.Operators))
	select {
	case err := <-failed:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(sctx)
	log.Info("platform-health stopped", "event", "shutdown", "reason", "signal")
	return nil
}

func keepChecking(ctx context.Context, log *slog.Logger, watch *watcher, mail *mailer, queue *queueReader, pool *pgxpool.Pool) {
	tick := time.NewTicker(checkEvery)
	defer tick.Stop()
	for {
		rctx, cancel := context.WithTimeout(ctx, readTimeout)
		var q queueState
		var qErr error
		done := make(chan struct{})
		go func() { defer close(done); q, qErr = queue.state(rctx, time.Now()) }()
		t, tErr := readTotals(rctx, pool)
		<-done
		cancel()
		if ctx.Err() != nil {
			return
		}
		if qErr != nil {
			log.Error("the queue did not answer", "event", "queue_unreachable", "error", qErr.Error())
		}
		if tErr != nil {
			log.Error("the database did not answer", "event", "database_unreachable", "error", tErr.Error())
		}
		fresh := watch.check(time.Now(), q, qErr, t, tErr)
		for _, n := range fresh {
			log.Warn("health", "event", "health_warning", "text", n.text, "since", n.at, "solved", n.solved)
		}
		for _, err := range mail.deliver(ctx, fresh) {
			log.Error(err.Error(), "event", "email_not_sent")
		}
		select {
		case <-ctx.Done():
			return
		case <-tick.C:
		}
	}
}

func smtpSender(cfg delivery.SMTPConfig) sendFunc {
	m := delivery.NewMailer(cfg)
	return func(ctx context.Context, to, subject, body string) delivery.Result {
		now := time.Now()
		return m.Send(ctx, delivery.EmailMessage{To: to, Subject: subject, Body: body, MessageIDLocal: "health-" + strconv.FormatInt(now.UnixNano(), 10), Date: now})
	}
}
