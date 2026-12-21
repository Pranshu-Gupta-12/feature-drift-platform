package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/twmb/franz-go/pkg/kadm"
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("stream-worker exiting with error", "event", "shutdown", "reason", "error", "error", err.Error())
		os.Exit(1)
	}
}

// run wires the worker: config → PostgreSQL (baselines) → TimescaleDB
// (drift_metrics) → Python bridge → measurement-event producer
// (drift.metrics.computed, created if missing; Task 19) → Kafka group
// drift-stream on predictions.raw → poll loop until SIGINT/SIGTERM. Every
// start-up failure is fatal. Credentials never appear in logs.
func run(log *slog.Logger) error {
	cfg, err := loadConfig(osEnv())
	if err != nil {
		return err
	}
	log.Info("stream worker starting", "event", "worker_started", "config", cfg.summary())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pg, err := openPool(ctx, cfg.Postgres, cfg)
	if err != nil {
		return fmt.Errorf("postgres (%s) unavailable: %w", cfg.Postgres.describe(), err)
	}
	defer pg.Close()
	ts, err := openPool(ctx, cfg.Timescale, cfg)
	if err != nil {
		return fmt.Errorf("timescale (%s) unavailable: %w", cfg.Timescale.describe(), err)
	}
	defer ts.Close()

	br := newBridge(cfg.BridgePython, cfg.BridgeScript, cfg.BridgeRequestTimeout, log)
	if err := br.Start(); err != nil {
		return err
	}
	defer br.Close()

	prod, err := newProducerClient(cfg)
	if err != nil {
		return err
	}
	defer prod.Close()
	tctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
	created, err := ensureMetricsTopic(tctx, prod, cfg.MetricsTopicPartitions, cfg.MetricsTopicReplicationFactor)
	cancel()
	if err != nil {
		return fmt.Errorf("kafka at %v: %w", cfg.KafkaBootstrapServers, err)
	}
	if created {
		log.Info("measurement topic created", "event", "topic_created", "topic", DriftMetricsTopic,
			"partitions", cfg.MetricsTopicPartitions, "replication_factor", cfg.MetricsTopicReplicationFactor)
	}

	ops := &kgoOps{}
	w := newWorker(cfg,
		&baselineStore{pool: pg, timeout: cfg.DBOperationTimeout},
		&metricsWriter{pool: ts, timeout: cfg.DBOperationTimeout},
		br, ops, log)
	w.publisher = &kafkaPublisher{cl: prod, timeout: cfg.PublishTimeout}
	cl, err := newConsumerClient(cfg, w)
	if err != nil {
		return err
	}
	defer cl.Close()
	ops.cl, ops.adm = cl, kadm.NewClient(cl)

	pctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
	err = cl.Ping(pctx)
	cancel()
	if err != nil {
		return fmt.Errorf("kafka unreachable at %v: %w", cfg.KafkaBootstrapServers, err)
	}
	return w.run(ctx, cl)
}

func openPool(ctx context.Context, d dbConfig, cfg config) (*pgxpool.Pool, error) {
	pcfg, err := pgxpool.ParseConfig(d.connString())
	if err != nil {
		return nil, fmt.Errorf("invalid connection settings")
	}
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
