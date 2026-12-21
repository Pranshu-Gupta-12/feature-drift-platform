// Command notification-dispatch-worker delivers notifications (Task 20,
// ADR-0009): it consumes NotificationDispatchEvent (ids only) from
// notifications.dispatch, claims the dispatch row in PostgreSQL, sends one
// signed webhook or one email with no transaction open, records the
// result and schedules retries through notification_outbox (8 attempts,
// full-jitter exponential backoff, dead-lettering). It exposes no HTTP
// surface. Secrets, recipients, URLs and payloads never appear in logs.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"
	"time"

	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	"github.com/twmb/franz-go/pkg/kgo"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("notification-dispatch-worker exiting with error", "event", "shutdown", "reason", "error", "error", err.Error())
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
	log.Info("notification dispatch worker starting", "event", "worker_started", "test_environment", delivery.IsTestEnvironment())

	sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
	pool, err := newPool(sctx, cfg.DB)
	cancel()
	if err != nil {
		return err
	}
	defer pool.Close()
	cl, err := newConsumerClient(cfg, kgo.WithHooks(newBrokerConnectLogger(log)))
	if err != nil {
		return err
	}
	defer cl.Close()
	pctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
	err = cl.Ping(pctx)
	cancel()
	if err != nil {
		return fmt.Errorf("kafka unreachable at %v", cfg.KafkaBootstrapServers)
	}
	var pd pagerDutySender
	if cfg.PagerDutyEventsURL != "" {
		pdc, err := delivery.NewPagerDutyClient(cfg.Egress, cfg.PagerDutyEventsURL)
		if err != nil {
			return errors.New("PAGERDUTY_EVENTS_URL is not allowed")
		}
		pd = pdc
	}
	w := &worker{pool: pool, keys: cfg.Keyring, webhook: delivery.NewWebhookClient(cfg.Egress), mail: delivery.NewMailer(cfg.SMTP),
		slack: delivery.NewSlackClient(cfg.Egress), pagerduty: pd,
		log: log, dbTimeout: cfg.DBTimeout, claimTTL: cfg.ClaimTTL, claimPoll: time.Second, claimPollMax: 15 * time.Second, sendTO: sendTimeout, commitTimeout: cfg.KafkaOperationTimeout,
		maxPoll: cfg.MaxPollRecords, backoffMin: retryInitialBackoff, backoffMax: retryMaxBackoff, sleep: sleepCtx, now: time.Now, rnd: defaultRand}

	done := make(chan error, 1)
	go func() { done <- w.run(ctx, cl) }()
	select {
	case err := <-done:
		if err != nil {
			return err
		}
	case <-ctx.Done():
		select {
		case err := <-done:
			if err != nil {
				return err
			}
		case <-time.After(shutdownTimeout):
			return errors.New("notification-dispatch-worker: shutdown timed out")
		}
	}
	log.Info("notification dispatch worker stopped", "event", "shutdown", "reason", "signal")
	return nil
}
