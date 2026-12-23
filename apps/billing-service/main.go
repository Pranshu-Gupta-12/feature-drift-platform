// Command billing-service is the Billing/Usage Service (EDD §12; Task 37,
// ADR-0027). It runs up to three loops, each enabled separately:
//
//   - meter (role fddp_usage_meter, consumer group "billing-usage"):
//     predictions.raw → usage_counters, each event counted once;
//   - storage measurement (role fddp_usage_meter): once a day, the size of
//     each tenant's raw archive in object storage → usage_counters;
//   - API (role fddp_usage): GET /v1/usage.
//
// It is never on the ingestion path: an outage here delays the numbers and
// loses none. Invoices are not implemented. Configuration: see README.md.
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

	"github.com/jackc/pgx/v5/pgxpool"

	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const startupTimeout = 30 * time.Second

type loop func(context.Context) error

func main() {
	if err := run(); err != nil {
		log.Fatalf("billing-service: %v", err)
	}
}

// run wires the loops. Every startup failure is fatal with a clear,
// credential-free message.
func run() error {
	cfg, err := loadConfig(os.Getenv)
	if err != nil {
		return err
	}
	log.Printf("billing-service: starting (%s)", cfg.summary())

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	var loops []loop
	if cfg.MeterEnabled || cfg.StorageEnabled {
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		pool, err := newPool(sctx, cfg.MeterDB)
		cancel()
		if err != nil {
			return err
		}
		defer pool.Close()
		db := &pgxMeterFuncs{pool: pool}
		if cfg.MeterEnabled {
			l, closeKafka, err := meterLoop(ctx, cfg, db)
			if err != nil {
				return err
			}
			defer closeKafka()
			loops = append(loops, l)
		}
		if cfg.StorageEnabled {
			loops = append(loops, newStorageMeasurer(cfg, db, newS3Store(cfg)).run)
		}
	}
	if cfg.APIEnabled {
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		pool, err := newPool(sctx, cfg.APIDB)
		if err != nil {
			cancel()
			return err
		}
		defer pool.Close()
		l, err := apiLoop(sctx, cfg, pool)
		cancel()
		if err != nil {
			return err
		}
		loops = append(loops, l)
	}
	return runLoops(ctx, loops)
}

func meterLoop(ctx context.Context, cfg config, db meterFuncs) (loop, func(), error) {
	client, err := newConsumerClient(cfg)
	if err != nil {
		return nil, nil, err
	}
	sctx, cancel := context.WithTimeout(ctx, startupTimeout)
	defer cancel()
	if err := client.Ping(sctx); err != nil {
		client.Close()
		return nil, nil, fmt.Errorf("kafka unreachable at %v: %s", cfg.KafkaBootstrapServers, errorClass(err))
	}
	m := newMeter(db)
	return func(ctx context.Context) error { return m.run(ctx, client) }, client.Close, nil
}

func apiLoop(sctx context.Context, cfg config, pool *pgxpool.Pool) (loop, error) {
	authn, err := authmiddleware.NewOIDCAuthenticator(sctx, authmiddleware.OIDCConfig{
		IssuerURL: cfg.OIDCIssuerURL, ClientID: cfg.OIDCClientID,
		TenantClaim: cfg.OIDCTenantClaim, RoleClaim: cfg.OIDCRoleClaim, ScopeClaim: "scope",
	})
	if err != nil {
		return nil, fmt.Errorf("API: OIDC discovery failed: %s", errorClass(err))
	}
	policy, err := rbacpolicy.Load()
	if err != nil {
		return nil, fmt.Errorf("API: load RBAC policy: %w", err)
	}
	srv := &http.Server{
		Addr:              ":" + cfg.APIPort,
		Handler:           newAPIServer(newAPIHandlers(&pgxUsageRepo{pool: pool}, policy), authmiddleware.RequireActiveTenant(authn, pool)),
		ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 30 * time.Second, IdleTimeout: 60 * time.Second,
	}
	return func(ctx context.Context) error {
		errCh := make(chan error, 1)
		go func() { errCh <- srv.ListenAndServe() }()
		log.Printf("billing-service: API listening on %s", srv.Addr)
		select {
		case err := <-errCh:
			return err
		case <-ctx.Done():
			sctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			return srv.Shutdown(sctx)
		}
	}, nil
}

// runLoops runs every loop; the first failure stops the others.
func runLoops(ctx context.Context, loops []loop) error {
	lctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	errs := make([]error, len(loops))
	for i, l := range loops {
		wg.Add(1)
		go func(i int, l loop) {
			defer wg.Done()
			if errs[i] = l(lctx); errs[i] != nil {
				cancel()
			}
		}(i, l)
	}
	wg.Wait()
	if err := errors.Join(errs...); err != nil {
		return err
	}
	log.Printf("billing-service: stopped cleanly")
	return nil
}
