package main

import (
	"context"
	"fmt"
	"log"
	"net/http"
	"os"
	"time"

	"github.com/redis/go-redis/v9"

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
//
// Secrets (passwords, API keys) are never logged.
func run() error {
	ctx := context.Background()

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

	kcfg, err := kafkaConfigFromEnv()
	if err != nil {
		return err
	}
	kclient, err := newKafkaClient(kcfg)
	if err != nil {
		return err
	}
	defer kclient.Close()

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

	authenticator := authmiddleware.NewAPIKeyAuthenticator(pool, rdb, apiKeyTTL)
	resolver := &schemaResolver{
		cache: newRedisSchemaCache(rdb, schemaTTL),
		repo:  newPgxRepository(pool),
	}
	h := newHandlers(resolver, newKafkaPublisher(kclient, kcfg.Topic), int64(maxBody))
	h.labels = newKafkaPublisher(kclient, kcfg.LabelTopic)
	srv := &http.Server{
		Addr:              ":" + getEnvDefault("PORT", "8080"),
		Handler:           newServer(h, authmiddleware.RequireActiveTenant(authenticator, pool)), // r7: refuse principals whose tenant is missing or suspended (Task 6 status).
		ReadHeaderTimeout: 10 * time.Second,
	}
	log.Printf("ingestion-service: listening on %s", srv.Addr)
	return srv.ListenAndServe()
}
