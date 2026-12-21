package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("archival-worker: %v", err)
	}
}

// run wires the worker: config → object store (bucket ensured) → Kafka
// consumer group "archive" on predictions.raw → poll loop until SIGINT/
// SIGTERM → final flush + commit. Any startup failure is fatal with a
// clear message; credentials never appear in logs.
func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	log.Printf("archival-worker: starting (%s)", cfg.summary())
	archiveRoot = cfg.root() // Task 27: "ground_truth/" in the ground_truth mode

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	store := newS3Store(cfg, &http.Client{Timeout: cfg.UploadTimeout}, 0)
	bctx, cancel := context.WithTimeout(ctx, cfg.UploadTimeout)
	created, err := store.EnsureBucket(bctx)
	cancel()
	if err != nil {
		return fmt.Errorf("object storage unavailable: %w", err)
	}
	if created {
		log.Printf("archival-worker: created bucket %s", cfg.Bucket)
	} else {
		log.Printf("archival-worker: bucket %s already exists; left unchanged", cfg.Bucket)
	}

	// r8: retention purge runs beside the consumer and stops with it.
	if cfg.RetentionEnabled {
		go retentionLoop(ctx, pgPolicySource{db: cfg.RetentionDB}, store, cfg.RetentionInterval, time.Now)
	} else {
		log.Printf("archival-worker: retention disabled (ARCHIVE_RETENTION_ENABLED=false)")
	}

	w := newWorker(cfg, store, nil)
	cl, err := newConsumerClient(cfg, w)
	if err != nil {
		return err
	}
	defer cl.Close()
	w.committer = &kgoCommitter{cl: cl, topic: cfg.topic()}

	pctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
	err = cl.Ping(pctx)
	cancel()
	if err != nil {
		return fmt.Errorf("kafka unreachable at %v: %w", cfg.KafkaBootstrapServers, err)
	}

	log.Printf("archival-worker: consuming %s as group %s", cfg.topic(), cfg.group())
	if err := w.run(ctx, cl); err != nil {
		return err
	}
	log.Printf("archival-worker: stopped cleanly")
	return nil
}
