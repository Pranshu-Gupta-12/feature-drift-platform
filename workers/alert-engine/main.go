// Command alert-engine is the Alert Engine (Task 19, ADR-0008): it
// evaluates drift measurements published by the stream worker on
// drift.metrics.computed against enabled static alert rules, maintains
// alerts with PostgreSQL-enforced deduplication and event-time suppression,
// writes compliance audit records for alert creation and reminders, and
// relays notification intent from its transactional outbox to
// alerts.triggered. It exposes no HTTP surface.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("alert-engine exiting with error", "event", "shutdown", "reason", "error", "error", err.Error())
		os.Exit(1)
	}
}

// run wires the enabled loops and blocks until SIGINT/SIGTERM. Every
// start-up failure is fatal. Credentials never appear in logs.
func run(log *slog.Logger) error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	log.Info("alert engine starting", "event", "worker_started", "config", cfg.summary())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var loops []func(context.Context) error
	if cfg.EvaluatorEnabled {
		pool, err := openPool(ctx, cfg.Postgres, cfg)
		if err != nil {
			return fmt.Errorf("postgres (%s) unavailable: %w", cfg.Postgres.describe(), err)
		}
		defer pool.Close()
		cl, err := newConsumerClient(cfg)
		if err != nil {
			return err
		}
		defer cl.Close() // leaves the group after the loop returned
		pctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
		err = cl.Ping(pctx)
		cancel()
		if err != nil {
			return fmt.Errorf("kafka unreachable at %v: %w", cfg.KafkaBootstrapServers, err)
		}
		st := &store{pool: pool, audit: newEngineAudit(), timeout: cfg.DBOperationTimeout,
			defaultWindow: cfg.DefaultSuppressionWindow, conceptWindow: cfg.DefaultConceptSuppressionWindow}
		ev := newEvaluator(st, log, cfg)
		loops = append(loops, func(ctx context.Context) error { return ev.run(ctx, cl) })
		// Task 29 (ADR-0019): queued concept target-days, same store.
		if cfg.ConceptEnabled {
			cl := &conceptLoop{db: st, log: log, interval: cfg.ConceptPollInterval, lookback: cfg.ConceptLookbackDays,
				batch: 16, now: time.Now}
			loops = append(loops, cl.run)
		}
	}
	if cfg.RelayEnabled {
		pool, err := openPool(ctx, cfg.Relay, cfg)
		if err != nil {
			return fmt.Errorf("relay postgres (%s) unavailable: %w", cfg.Relay.describe(), err)
		}
		defer pool.Close()
		prod, err := newProducerClient(cfg)
		if err != nil {
			return err
		}
		defer prod.Close()
		tctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
		created, err := ensureTopic(tctx, prod, AlertsTopic, cfg.AlertsTopicPartitions, cfg.AlertsTopicReplicationFactor)
		cancel()
		if err != nil {
			return fmt.Errorf("kafka at %v: %w", cfg.KafkaBootstrapServers, err)
		}
		if created {
			log.Info("alerts topic created", "event", "topic_created", "topic", AlertsTopic,
				"partitions", cfg.AlertsTopicPartitions, "replication_factor", cfg.AlertsTopicReplicationFactor)
		}
		rl := &relay{db: pool, prod: kgoProducer{cl: prod}, log: log, interval: cfg.RelayPollInterval,
			timeout: cfg.KafkaOperationTimeout, maxIdle: retryMaxBackoff}
		loops = append(loops, rl.run)
	}
	return runLoops(ctx, log, loops)
}

// runLoops runs every loop until ctx is canceled or one fails; then the
// others are stopped and waited for, bounded by ShutdownTimeout.
func runLoops(ctx context.Context, log *slog.Logger, loops []func(context.Context) error) error {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	errs := make(chan error, len(loops))
	var wg sync.WaitGroup
	for _, l := range loops {
		wg.Add(1)
		go func(l func(context.Context) error) {
			defer wg.Done()
			if err := l(lctx); err != nil {
				errs <- err
				cancel()
			}
		}(l)
	}
	<-lctx.Done()
	done := make(chan struct{})
	go func() { wg.Wait(); close(done) }()
	select {
	case <-done:
	case <-time.After(ShutdownTimeout):
		return errors.New("alert-engine: shutdown timed out")
	}
	close(errs)
	var all error
	for err := range errs {
		all = errors.Join(all, err)
	}
	log.Info("alert engine stopped", "event", "shutdown", "reason", "signal")
	return all
}

func openPool(ctx context.Context, d dbConfig, cfg config) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(d.connString())
	if err != nil {
		return nil, fmt.Errorf("invalid connection settings")
	}
	pcfg.MaxConns = 4
	pool, err := pgxpool.NewWithConfig(ctx, pcfg)
	if err != nil {
		return nil, err
	}
	pctx, cancel := context.WithTimeout(ctx, cfg.DBOperationTimeout)
	defer cancel()
	if err := pool.Ping(pctx); err != nil {
		pool.Close()
		return nil, err
	}
	return pool, nil
}
