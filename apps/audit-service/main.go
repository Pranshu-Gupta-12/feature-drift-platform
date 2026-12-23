// Command audit-service is the Platform Audit Capability's delivery
// service (ADR-0006). It runs up to four loops (each enabled separately):
//
//   - relay (role fddp_audit_relay): audit_outbox → object storage
//     (payload) → Kafka audit.events (acks=all) → mark published;
//   - sink (role fddp_audit_writer, consumer group "audit"):
//     audit.events → audit_log_pointers (append-only, idempotent on
//     event_id) → commit the offset;
//   - API (role fddp_audit_reader; Task 36, ADR-0026): GET /v1/audit-log,
//     the export request, its status and its download, owner only;
//   - export worker (role fddp_audit_exporter; definer functions only):
//     pending export → JSON Lines file in object storage; expired files
//     deleted after 7 days.
//
// Producing services never call this service; they write audit_outbox in
// their own transaction through packages/audit, so an outage here never
// fails a user request (EDD §12). Configuration: see README.md.
package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/twmb/franz-go/pkg/kgo"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("audit-service: %v", err)
	}
}

// run wires the loops. Every startup failure is fatal with a clear,
// credential-free message.
func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	log.Printf("audit-service: starting (%s)", cfg.summary())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	startup := func() (context.Context, context.CancelFunc) {
		return context.WithTimeout(ctx, 30*time.Second)
	}

	var loops []func(context.Context) error

	// Kafka only for the relay and the sink (Task 36: the API and the export
	// worker do not use it). The producer client also owns topic creation
	// (create if missing, leave an existing topic unchanged).
	if cfg.RelayEnabled || cfg.SinkEnabled {
		producer, err := newProducerClient(cfg)
		if err != nil {
			return err
		}
		defer producer.Close()
		sctx, cancel := startup()
		if err := producer.Ping(sctx); err != nil {
			cancel()
			return fmt.Errorf("kafka unreachable at %v: %s", cfg.KafkaBootstrapServers, errorClass(err))
		}
		created, err := ensureTopic(sctx, producer, cfg.Topic, cfg.Partitions, cfg.ReplicationFactor)
		cancel()
		if err != nil {
			return err
		}
		if created {
			log.Printf("audit-service: created topic %s", cfg.Topic)
		}
		if err := addDeliveryLoops(ctx, cfg, producer, startup, &loops); err != nil {
			return err
		}
	}
	if cfg.APIEnabled || cfg.ExportEnabled {
		closers, err := addExportLoops(ctx, cfg, startup, &loops)
		for _, c := range closers {
			defer c()
		}
		if err != nil {
			return err
		}
	}
	return runLoops(ctx, loops)
}

// addDeliveryLoops wires the relay and the sink (ADR-0006).
func addDeliveryLoops(ctx context.Context, cfg config, producer *kgo.Client, startup func() (context.Context, context.CancelFunc), loops *[]func(context.Context) error) error {

	if cfg.RelayEnabled {
		sctx, cancel := startup()
		pool, err := newPool(sctx, cfg.RelayDB)
		if err != nil {
			cancel()
			return err
		}
		store := newS3Store(cfg, &http.Client{Timeout: cfg.UploadTimeout}, 0)
		bcreated, err := store.EnsureBucket(sctx)
		cancel()
		if err != nil {
			return fmt.Errorf("object storage unavailable: %s", errorClass(err))
		}
		if bcreated {
			log.Printf("audit-service: created bucket %s", cfg.Bucket)
		}
		r := newRelay(cfg, pool, store, &kafkaPublisher{client: producer, topic: cfg.Topic})
		*loops = append(*loops, func(ctx context.Context) error { defer pool.Close(); return r.run(ctx) })
	}

	if cfg.SinkEnabled {
		sctx, cancel := startup()
		pool, err := newPool(sctx, cfg.SinkDB)
		cancel()
		if err != nil {
			return err
		}
		consumer, err := newConsumerClient(cfg)
		if err != nil {
			pool.Close()
			return err
		}
		s := newSink(cfg, pool)
		*loops = append(*loops, func(ctx context.Context) error {
			defer pool.Close()
			defer consumer.Close()
			return s.run(ctx, consumer, consumer)
		})
	}
	_ = ctx
	return nil
}

// runLoops runs every loop; the first failure stops the others.
func runLoops(ctx context.Context, loops []func(context.Context) error) error {
	lctx, cancelLoops := context.WithCancel(ctx)
	defer cancelLoops()
	var wg sync.WaitGroup
	errs := make([]error, len(loops))
	for i, loop := range loops {
		wg.Add(1)
		go func(i int, loop func(context.Context) error) {
			defer wg.Done()
			if errs[i] = loop(lctx); errs[i] != nil {
				cancelLoops()
			}
		}(i, loop)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	log.Printf("audit-service: stopped cleanly")
	return nil
}
