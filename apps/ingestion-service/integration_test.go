package main

// Integration tests: the ingestion service against a REAL PostgreSQL
// (packages/db-schema migrations 0001–0015 applied, RLS on, connecting
// as the restricted fddp_app role via the POSTGRES_* variables db.go
// reads) and a REAL Redis (REDIS_ADDR / REDIS_PASSWORD). They follow
// apps/model-registry-service/integration_test.go's convention: if
// either is unreachable every test calls t.Skip, so `go test ./...`
// still passes on a machine with no local dev stack.
//
// Kafka: these tests use kfake (franz-go's in-process Kafka wire-
// protocol server) rather than a real Apache Kafka broker, so they
// exercise the real franz-go producer/admin code paths over TCP but are
// NOT a substitute for running against tools/local-dev-stack's broker.

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
	"github.com/redis/go-redis/v9"
	"github.com/twmb/franz-go/pkg/kfake"
	"google.golang.org/protobuf/proto"

	eventsv1 "github.com/feature-drift-platform/apps/ingestion-service/gen/eventsv1"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
)

func requireTestPool(t *testing.T) *pgxpool.Pool {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
	defer cancel()
	pool, err := newPool(ctx, dbConfigFromEnv())
	if err != nil {
		t.Skipf("skipping: no PostgreSQL reachable via POSTGRES_* env vars: %v", err)
	}
	t.Cleanup(pool.Close)
	return pool
}

func requireTestRedis(t *testing.T) *redis.Client {
	t.Helper()
	rdb := redis.NewClient(&redis.Options{Addr: getEnvDefault("REDIS_ADDR", "localhost:6379"), Password: os.Getenv("REDIS_PASSWORD")})
	ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
	defer cancel()
	if err := rdb.Ping(ctx).Err(); err != nil {
		_ = rdb.Close()
		t.Skipf("skipping: no Redis reachable via REDIS_ADDR/REDIS_PASSWORD: %v", err)
	}
	t.Cleanup(func() { _ = rdb.Close() })
	return rdb
}

type seededTenant struct {
	tenantID, modelID, versionID, rawKey, revokedKey string
}

// seedTenant inserts a tenant, model, model version and API keys AS
// fddp_app inside a SET LOCAL transaction — the same RLS path the
// service uses, so the seed itself proves WITH CHECK accepts it.
func seedTenant(t *testing.T, pool *pgxpool.Pool, predictionSchema interface{}) seededTenant {
	t.Helper()
	s := seededTenant{tenantID: uuid.NewString(), rawKey: "it_" + uuid.NewString(), revokedKey: "it_revoked_" + uuid.NewString()}
	predJSON, _ := json.Marshal(predictionSchema)
	if predictionSchema == nil {
		predJSON = nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	err := withTenantTxRW(ctx, pool, s.tenantID, func(ctx context.Context, tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, `INSERT INTO tenants (id, name, tier, region) VALUES ($1::uuid, $2, 'standard', 'us-east-1')`, s.tenantID, "it-"+s.tenantID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx, `INSERT INTO models (tenant_id, name) VALUES ($1::uuid, 'churn') RETURNING id::text`, s.tenantID).Scan(&s.modelID); err != nil {
			return err
		}
		if err := tx.QueryRow(ctx,
			`INSERT INTO model_versions (model_id, tenant_id, version_label, feature_schema, prediction_schema, status)
			 VALUES ($1::uuid, $2::uuid, 'v1', $3::jsonb, $4::jsonb, 'active') RETURNING id::text`,
			s.modelID, s.tenantID, `{"age":"number","country":"string","is_member":"boolean","embedding":"number-array"}`, predJSON,
		).Scan(&s.versionID); err != nil {
			return err
		}
		if _, err := tx.Exec(ctx, `INSERT INTO api_keys (tenant_id, hashed_key, scopes) VALUES ($1::uuid, $2, '{ingest}')`, s.tenantID, authmiddleware.HashKey(s.rawKey)); err != nil {
			return err
		}
		_, err := tx.Exec(ctx, `INSERT INTO api_keys (tenant_id, hashed_key, revoked_at) VALUES ($1::uuid, $2, now())`, s.tenantID, authmiddleware.HashKey(s.revokedKey))
		return err
	})
	if err != nil {
		t.Fatalf("seed tenant: %v", err)
	}
	return s
}

// withTenantTxRW is a test-only read-write variant of withTenantTx
// (the service itself writes only batch_upload_jobs, Task 38).
func withTenantTxRW(ctx context.Context, pool *pgxpool.Pool, tenantID string, fn func(context.Context, pgx.Tx) error) error {
	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer func() { _ = tx.Rollback(ctx) }()
	if _, err := tx.Exec(ctx, "SET LOCAL app.tenant_id = '"+tenantID+"'"); err != nil {
		return err
	}
	if err := fn(ctx, tx); err != nil {
		return err
	}
	return tx.Commit(ctx)
}

// itHTTPClient bounds every request so a stuck handler fails the test
// with a clear error instead of hanging the run.
var itHTTPClient = &http.Client{Timeout: 15 * time.Second}

var predSchemaIT = map[string]string{"score": "number", "label": "string"}

func TestIntegration_RepositoryRLS(t *testing.T) {
	pool := requireTestPool(t)
	a := seedTenant(t, pool, predSchemaIT)
	b := seedTenant(t, pool, nil)
	repo := newPgxRepository(servicePool(t))
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
	defer cancel()

	s, err := repo.GetModelVersionSchema(ctx, a.tenantID, a.versionID)
	if err != nil || s.ModelID != a.modelID || len(s.PredictionSchema) == 0 {
		t.Fatalf("same tenant: (%+v, %v)", s, err)
	}
	sb, err := repo.GetModelVersionSchema(ctx, b.tenantID, b.versionID)
	if err != nil || len(sb.PredictionSchema) != 0 {
		t.Fatalf("NULL prediction_schema should scan as empty: (%+v, %v)", sb, err)
	}
	if _, err := repo.GetModelVersionSchema(ctx, a.tenantID, b.versionID); !errors.Is(err, ErrNotFound) {
		t.Fatalf("cross-tenant: err = %v, want ErrNotFound (RLS)", err)
	}
	if _, err := repo.GetModelVersionSchema(ctx, a.tenantID, uuid.NewString()); !errors.Is(err, ErrNotFound) {
		t.Fatalf("nonexistent: err = %v, want ErrNotFound", err)
	}

	// SET LOCAL must not outlive its transaction on a pooled connection.
	cfg := pool.Config().Copy()
	cfg.MaxConns = 1
	one, err := pgxpool.NewWithConfig(ctx, cfg)
	if err != nil {
		t.Fatal(err)
	}
	defer one.Close()
	if _, err := newPgxRepository(one).GetModelVersionSchema(ctx, a.tenantID, a.versionID); err != nil {
		t.Fatal(err)
	}
	var setting *string
	if err := one.QueryRow(ctx, `SELECT NULLIF(current_setting('app.tenant_id', true), '')`).Scan(&setting); err != nil {
		t.Fatal(err)
	}
	if setting != nil {
		t.Fatalf("app.tenant_id leaked past its transaction: %q", *setting)
	}
	// And with no tenant set, RLS hides everything from fddp_app.
	var n int
	if err := one.QueryRow(ctx, `SELECT count(*) FROM model_versions`).Scan(&n); err != nil || n != 0 {
		t.Fatalf("unscoped fddp_app saw %d rows (err=%v), want 0", n, err)
	}
}

type itStack struct {
	pool    *pgxpool.Pool
	rdb     *redis.Client
	cluster *kfake.Cluster
	srv     *httptest.Server
}

func newITStack(t *testing.T) *itStack {
	pool := requireTestPool(t)
	rdb := requireTestRedis(t)
	cluster, err := kfake.NewCluster(kfake.NumBrokers(1))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(cluster.Close)
	kcfg := kafkaConfig{BootstrapServers: cluster.ListenAddrs(), Topic: PredictionsRawTopic, Partitions: 6, ReplicationFactor: 1, DeliveryTimeout: 2 * time.Second}
	kcl, err := newKafkaClient(kcfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(kcl.Close)
	if _, err := ensureTopic(context.Background(), kcl, kcfg.Topic, kcfg.Partitions, kcfg.ReplicationFactor); err != nil {
		t.Fatal(err)
	}
	resolver := &schemaResolver{cache: newRedisSchemaCache(rdb, DefaultSchemaCacheTTL), repo: newPgxRepository(servicePool(t))}
	h := newHandlers(resolver, newKafkaPublisher(kcl, kcfg.Topic), 0)
	srv := httptest.NewServer(newServer(h, authmiddleware.NewAPIKeyAuthenticator(servicePool(t), rdb, time.Minute)))
	t.Cleanup(srv.Close)
	return &itStack{pool: pool, rdb: rdb, cluster: cluster, srv: srv}
}

func (s *itStack) post(t *testing.T, apiKey string, body interface{}) (int, []byte) {
	t.Helper()
	req, _ := http.NewRequest(http.MethodPost, s.srv.URL+"/v1/predictions", bytes.NewReader([]byte(mustJSON(t, body))))
	req.Header.Set("Content-Type", "application/json")
	if apiKey != "" {
		req.Header.Set("X-Api-Key", apiKey)
	}
	resp, err := itHTTPClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, b
}

func TestIntegration_EndToEnd(t *testing.T) {
	st := newITStack(t)
	a := seedTenant(t, st.pool, predSchemaIT)
	b := seedTenant(t, st.pool, predSchemaIT)
	ctx := context.Background()
	t.Cleanup(func() {
		st.rdb.Del(ctx, schemaCacheKey(a.tenantID, a.versionID), schemaCacheKey(b.tenantID, b.versionID),
			"apikey:"+authmiddleware.HashKey(a.rawKey), "apikey:"+authmiddleware.HashKey(a.revokedKey), "apikey:"+authmiddleware.HashKey(b.rawKey))
	})

	t.Log("stage 1: valid request → 202")
	// 1. Valid API key → auth (PostgreSQL lookup) → RLS → Redis miss →
	//    PostgreSQL → validation → protobuf → Kafka → 202.
	code, body := st.post(t, a.rawKey, validBody(a.modelID, a.versionID))
	if code != http.StatusAccepted {
		t.Fatalf("valid: %d %s", code, body)
	}
	var accepted ingestAcceptedBody
	_ = json.Unmarshal(body, &accepted)
	if !isValidUUID(accepted.EventID) {
		t.Fatalf("event_id = %q", accepted.EventID)
	}
	if st.rdb.Exists(ctx, schemaCacheKey(a.tenantID, a.versionID)).Val() != 1 {
		t.Fatal("schema was not cached in Redis after PostgreSQL fallback")
	}
	if ttl := st.rdb.TTL(ctx, schemaCacheKey(a.tenantID, a.versionID)).Val(); ttl <= 0 || ttl > DefaultSchemaCacheTTL {
		t.Fatalf("schema cache TTL = %v", ttl)
	}

	t.Log("stage 2: Kafka readback")
	// 2. Kafka readback.
	recs := consumeAll(t, st.cluster.ListenAddrs(), 1)
	var ev eventsv1.PredictionEvent
	if err := proto.Unmarshal(recs[0].Value, &ev); err != nil {
		t.Fatal(err)
	}
	if ev.GetMetadata().GetEventId() != accepted.EventID || ev.GetMetadata().GetTenantId() != a.tenantID ||
		ev.GetModelVersionId() != a.versionID || string(recs[0].Key) != string(partitionKey(a.tenantID, a.modelID)) ||
		recs[0].Topic != PredictionsRawTopic {
		t.Fatalf("readback mismatch: topic=%s key=%s meta=%+v", recs[0].Topic, recs[0].Key, ev.GetMetadata())
	}
	if ev.GetGroundTruth().GetLabels()["label"].GetCategoricalValue() != "approve" {
		t.Fatal("ground truth missing from readback")
	}

	t.Log("stage 3: invalid/revoked/missing API keys")
	// 3. Invalid / revoked / missing keys → 401.
	for name, k := range map[string]string{"invalid": "it_nope_" + uuid.NewString(), "revoked": a.revokedKey, "missing": ""} {
		if code, _ := st.post(t, k, validBody(a.modelID, a.versionID)); code != http.StatusUnauthorized {
			t.Fatalf("%s key: %d, want 401", name, code)
		}
	}

	t.Log("stage 4: cross-tenant + nonexistent")
	// 4. Cross-tenant version (A's key, B's version) and a nonexistent
	//    version → identical 404s.
	codeX, bodyX := st.post(t, a.rawKey, validBody(b.modelID, b.versionID))
	codeN, bodyN := st.post(t, a.rawKey, validBody(a.modelID, uuid.NewString()))
	if codeX != http.StatusNotFound || codeN != http.StatusNotFound || string(bodyX) != string(bodyN) {
		t.Fatalf("cross-tenant %d %s / nonexistent %d %s", codeX, bodyX, codeN, bodyN)
	}
	if st.rdb.Exists(ctx, schemaCacheKey(a.tenantID, b.versionID)).Val() != 0 {
		t.Fatal("cross-tenant miss must not be cached")
	}

	t.Log("stage 5: tenant spoofing")
	// 5. Client-supplied tenant is ignored.
	spoof := validBody(b.modelID, b.versionID)
	spoof["tenant_id"] = b.tenantID
	if code, _ := st.post(t, a.rawKey, spoof); code != http.StatusNotFound {
		t.Fatalf("spoofed tenant: %d, want 404", code)
	}

	t.Log("stage 6: invalid prediction")
	// 6. Invalid prediction → 400.
	bad := validBody(a.modelID, a.versionID)
	bad["events"].([]interface{})[0].(map[string]interface{})["prediction"] = map[string]interface{}{"score": "high", "label": "x"}
	if code, body := st.post(t, a.rawKey, bad); code != http.StatusBadRequest {
		t.Fatalf("invalid prediction: %d %s", code, body)
	}

	t.Log("stage 7: cache-first / PostgreSQL fallback")
	// 7. Cache-first: with the row gone from PostgreSQL, a cached
	//    schema still serves; once the cache entry is gone, PostgreSQL
	//    (source of truth) answers 404.
	if err := withTenantTxRW(ctx, st.pool, a.tenantID, func(ctx context.Context, tx pgx.Tx) error {
		_, err := tx.Exec(ctx, `DELETE FROM model_versions WHERE id = $1::uuid`, a.versionID)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	if code, _ := st.post(t, a.rawKey, validBody(a.modelID, a.versionID)); code != http.StatusAccepted {
		t.Fatalf("cache hit after row deletion: %d, want 202", code)
	}
	st.rdb.Del(ctx, schemaCacheKey(a.tenantID, a.versionID))
	if code, _ := st.post(t, a.rawKey, validBody(a.modelID, a.versionID)); code != http.StatusNotFound {
		t.Fatalf("after cache eviction: %d, want 404 from PostgreSQL", code)
	}

	t.Log("stage 7b: Kafka record count")
	// Exactly two events reached Kafka (steps 1 and 7).
	if recs := consumeAll(t, st.cluster.ListenAddrs(), 2); len(recs) != 2 {
		t.Fatalf("records = %d, want 2", len(recs))
	}

	t.Log("stage 8: Kafka failure")
	// 8. Kafka failure → not 202.
	st.cluster.Close()
	if code, body := st.post(t, b.rawKey, validBody(b.modelID, b.versionID)); code != http.StatusServiceUnavailable {
		t.Fatalf("kafka down: %d %s, want 503", code, body)
	}
}
