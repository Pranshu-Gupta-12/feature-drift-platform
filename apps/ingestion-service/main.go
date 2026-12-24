package main

import (
	"context"
	"errors"
	"fmt"
	"log"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kgo"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func main() {
	if err := run(); err != nil {
		log.Fatalf("ingestion-service: %v", err)
	}
}

// run reads configuration from the environment:
//
//	POSTGRES_HOST/PORT/USER/PASSWORD/DB   (user defaults to fddp_ingestion)
//	REDIS_ADDR (default localhost:6379), REDIS_PASSWORD, REDIS_DB
//	API_KEY_CACHE_TTL, SCHEMA_CACHE_TTL   (Go durations, default 5m)
//	KAFKA_BOOTSTRAP_SERVERS               (default localhost:9092; kafka:9092 in-network)
//	KAFKA_PREDICTIONS_RAW_PARTITIONS      (default 6, used only on topic creation)
//	KAFKA_PREDICTIONS_RAW_REPLICATION_FACTOR (default 1, local single broker)
//	KAFKA_GROUND_TRUTH_RAW_PARTITIONS     (default 6, Task 27, used only on topic creation)
//	KAFKA_GROUND_TRUTH_RAW_REPLICATION_FACTOR (default 1)
//	KAFKA_DELIVERY_TIMEOUT                (default 10s)
//	INGEST_MAX_BODY_BYTES                 (default 1048576)
//	PORT                                  (default 8080)
//	batch upload (Task 38): see batchConfigFromEnv in batch_config.go
//	OIDC_ISSUER_URL, OIDC_CLIENT_ID, OIDC_*_CLAIM  (Task 39E: signed-in people may
//	                                      upload files; unset = API keys only)
//
// Secrets (passwords, API keys) are never logged.
func run() error {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	batch, err := batchConfigFromEnv(os.Getenv)
	if err != nil {
		return fmt.Errorf("batch upload settings: %w", err)
	}
	var store *s3Store
	if batch.API || batch.Worker {
		store = newS3Store(batch)
		sctx, cancel := context.WithTimeout(ctx, 30*time.Second)
		err := store.EnsureBucket(sctx)
		cancel()
		if err != nil {
			return err
		}
	}

	kcfg, err := kafkaConfigFromEnv()
	if err != nil {
		return err
	}
	kclient, err := newKafkaClient(kcfg)
	if err != nil {
		return err
	}
	defer kclient.Close()
	if err := ensureTopics(ctx, kclient, kcfg); err != nil {
		return err
	}

	workerDone := make(chan struct{})
	if batch.Worker {
		workerPool, err := newPool(ctx, batch.WorkerDB)
		if err != nil {
			return fmt.Errorf("batch worker: %w", err)
		}
		defer workerPool.Close()
		w := &batchWorker{db: &pgxBatchFuncs{pool: workerPool}, store: store, publisher: newKafkaPublisher(kclient, kcfg.Topic), cfg: batch, now: time.Now}
		log.Printf("ingestion-service: batch worker started")
		go func() { defer close(workerDone); w.run(ctx) }()
	} else {
		close(workerDone)
	}
	if !batch.IngestAPI {
		<-workerDone
		return nil
	}
	err = serve(ctx, batch, store, kcfg, kclient)
	stop()
	<-workerDone
	return err
}

// ensureTopics creates predictions.raw and, Task 27, ground_truth.raw.
func ensureTopics(ctx context.Context, kclient *kgo.Client, kcfg kafkaConfig) error {
	topicCtx, cancel := context.WithTimeout(ctx, 30*time.Second)
	created, err := ensureTopic(topicCtx, kclient, kcfg.Topic, kcfg.Partitions, kcfg.ReplicationFactor)
	cancel()
	if err != nil {
		return err
	}
	if created {
		log.Printf("ingestion-service: created topic %s (partitions=%d, rf=%d)", kcfg.Topic, kcfg.Partitions, kcfg.ReplicationFactor)
	} else {
		log.Printf("ingestion-service: topic %s already exists; left unchanged", kcfg.Topic)
	}
	// Task 27: ground_truth.raw for POST /v1/ground-truth.
	topicCtx, cancel = context.WithTimeout(ctx, 30*time.Second)
	created, err = ensureTopic(topicCtx, kclient, kcfg.LabelTopic, kcfg.LabelPartitions, kcfg.LabelReplicationFactor)
	cancel()
	if err != nil {
		return err
	}
	if created {
		log.Printf("ingestion-service: created topic %s (partitions=%d, rf=%d)", kcfg.LabelTopic, kcfg.LabelPartitions, kcfg.LabelReplicationFactor)
	} else {
		log.Printf("ingestion-service: topic %s already exists; left unchanged", kcfg.LabelTopic)
	}
	return nil
}

// serve runs the HTTP API until ctx ends.
func serve(ctx context.Context, batch batchConfig, store *s3Store, kcfg kafkaConfig, kclient *kgo.Client) error {
	pool, err := newPool(ctx, dbConfigFromEnv())
	if err != nil {
		return err
	}
	defer pool.Close()

	redisDB, err := getEnvInt("REDIS_DB", 0)
	if err != nil {
		return err
	}
	rdb := redis.NewClient(&redis.Options{
		Addr:     getEnvDefault("REDIS_ADDR", "localhost:6379"),
		Password: os.Getenv("REDIS_PASSWORD"),
		DB:       redisDB,
	})
	defer rdb.Close()
	if err := rdb.Ping(ctx).Err(); err != nil {
		return fmt.Errorf("ping redis: %w", err)
	}

	apiKeyTTL, err := getEnvDuration("API_KEY_CACHE_TTL", authmiddleware.DefaultAPIKeyCacheTTL)
	if err != nil {
		return err
	}
	schemaTTL, err := getEnvDuration("SCHEMA_CACHE_TTL", DefaultSchemaCacheTTL)
	if err != nil {
		return err
	}
	maxBody, err := getEnvInt("INGEST_MAX_BODY_BYTES", int(DefaultMaxBodyBytes))
	if err != nil {
		return err
	}

	authenticator, rbac, err := withPeople(ctx, authmiddleware.NewAPIKeyAuthenticator(pool, rdb, apiKeyTTL))
	if err != nil {
		return err
	}
	resolver := &schemaResolver{
		cache: newRedisSchemaCache(rdb, schemaTTL),
		repo:  newPgxRepository(pool),
	}
	h := newHandlers(resolver, newKafkaPublisher(kclient, kcfg.Topic), int64(maxBody))
	h.labels = newKafkaPublisher(kclient, kcfg.LabelTopic)
	h.rbac = rbac
	if batch.API {
		h.batch = &batchAPI{repo: newPgxRepository(pool), store: store, cfg: batch}
	}
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(h, authmiddleware.RequireActiveTenant(authenticator, pool)), // r7: refuse principals whose tenant is missing or suspended (Task 6 status).
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("ingestion-service: listening on %s", srv.Addr)
	errCh := make(chan error, 1)
	go func() { errCh <- srv.ListenAndServe() }()
	select {
	case err := <-errCh:
		return err
	case <-ctx.Done():
	}
	sctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if err := srv.Shutdown(sctx); err != nil && !errors.Is(err, http.ErrServerClosed) {
		return err
	}
	return nil
}
