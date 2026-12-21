// Command notification-service is the Notification Service (Task 20,
// ADR-0009). It runs up to three independently enabled components:
//
//   - the channel API (OIDC, RBAC resource notification_channel): create,
//     verify and soft-disable email and signed-webhook channels;
//   - the router: alerts.triggered → notification_dispatches +
//     notification_outbox (tenant-wide routing, OD-5 A);
//   - the outbox relay: notification_outbox → notifications.dispatch.
//
// Delivery itself is done by workers/notification-dispatch-worker.
// Credentials, secrets, recipients and URLs never appear in logs.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"sync"
	"syscall"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/feature-drift-platform/packages/audit"
	authmiddleware "github.com/feature-drift-platform/packages/auth-middleware"
	delivery "github.com/feature-drift-platform/packages/notification-delivery"
	rbacpolicy "github.com/feature-drift-platform/packages/rbac-policy"
)

const (
	startupTimeout  = 30 * time.Second
	shutdownTimeout = 20 * time.Second
)

func main() {
	log := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	if err := run(log); err != nil {
		log.Error("notification-service exiting with error", "event", "shutdown", "reason", "error", "error", err.Error())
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
	log.Info("notification service starting", "event", "service_started", "api", cfg.APIEnabled, "router", cfg.RouterEnabled,
		"relay", cfg.RelayEnabled, "test_environment", delivery.IsTestEnvironment())

	var loops []func(context.Context) error
	var appPool *pgxpool.Pool
	if cfg.APIEnabled || cfg.RouterEnabled {
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		appPool, err = newPool(sctx, cfg.DB)
		cancel()
		if err != nil {
			return err
		}
		defer appPool.Close()
	}
	if cfg.APIEnabled {
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		auth, err := authmiddleware.NewOIDCAuthenticator(sctx, authmiddleware.OIDCConfig{
			IssuerURL: cfg.OIDCIssuerURL, ClientID: cfg.OIDCClientID,
			TenantClaim: cfg.OIDCTenantClaim, RoleClaim: cfg.OIDCRoleClaim, ScopeClaim: cfg.OIDCScopeClaim,
		})
		cancel()
		if err != nil {
			return errors.New("construct OIDC authenticator: discovery or configuration failed")
		}
		policy, err := rbacpolicy.Load()
		if err != nil {
			return fmt.Errorf("load RBAC policy: %w", err)
		}
		h := &handlers{
			repo: &repository{pool: appPool, audit: audit.NewRecorder(), timeout: cfg.DBTimeout},
			rbac: policy, keys: cfg.Keyring, egress: cfg.Egress,
			webhook: delivery.NewWebhookClient(cfg.Egress), mail: delivery.NewMailer(cfg.SMTP), slack: delivery.NewSlackClient(cfg.Egress),
			log: log, now: time.Now,
		}
		// r8: refuse principals whose tenant is missing or suspended (Task 6
		// status), as the five Task 0-18 services do since r7.
		srv := &http.Server{Addr: ":" + cfg.Port, Handler: newServer(h, authmiddleware.RequireActiveTenant(auth, appPool)),
			ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second, WriteTimeout: 60 * time.Second, IdleTimeout: 60 * time.Second}
		loops = append(loops, func(ctx context.Context) error { return serveHTTP(ctx, log, srv) })
	}
	if cfg.RouterEnabled {
		routerPool := appPool
		if cfg.RouterOwnLogin {
			sctx, cancel := context.WithTimeout(ctx, startupTimeout)
			routerPool, err = newPool(sctx, cfg.RouterDB)
			cancel()
			if err != nil {
				return err
			}
			defer routerPool.Close()
		}
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		err = refuseCutOverRouterLogin(sctx, routerPool, cfg.RouterDB.User)
		cancel()
		if err != nil {
			return err
		}
		cl, err := newRouterClient(cfg)
		if err != nil {
			return err
		}
		defer cl.Close() // leaves the group after the loop returned
		pctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
		err = cl.Ping(pctx)
		cancel()
		if err != nil {
			return fmt.Errorf("kafka unreachable at %v", cfg.KafkaBootstrapServers)
		}
		rt := &router{pool: routerPool, log: log, timeout: cfg.DBTimeout, commitTimeout: cfg.KafkaOperationTimeout, maxPoll: cfg.MaxPollRecords,
			backoffMin: retryInitialBackoff, backoffMax: retryMaxBackoff, sleep: sleepCtx, now: time.Now}
		loops = append(loops, func(ctx context.Context) error { return rt.run(ctx, cl) })
	}
	if cfg.RelayEnabled {
		sctx, cancel := context.WithTimeout(ctx, startupTimeout)
		relayPool, err := newPool(sctx, cfg.RelayDB)
		cancel()
		if err != nil {
			return err
		}
		defer relayPool.Close()
		prod, err := newProducerClient(cfg)
		if err != nil {
			return err
		}
		defer prod.Close()
		tctx, cancel := context.WithTimeout(ctx, cfg.KafkaOperationTimeout)
		_, err = ensureDispatchTopic(tctx, prod, log, cfg.TopicPartitions, cfg.TopicReplication)
		cancel()
		if err != nil {
			return fmt.Errorf("kafka at %v: %w", cfg.KafkaBootstrapServers, err)
		}
		rl := &relay{db: relayPool, prod: kgoProducer{cl: prod}, log: log, interval: cfg.RelayPollInterval,
			timeout: cfg.KafkaOperationTimeout, dbTO: cfg.DBTimeout, maxIdle: cfg.RelayMaxIdle}
		loops = append(loops, rl.run)
	}
	return runLoops(ctx, log, loops)
}

// serveHTTP serves until ctx is canceled, then shuts down gracefully.
func serveHTTP(ctx context.Context, log *slog.Logger, srv *http.Server) error {
	errCh := make(chan error, 1)
	go func() {
		log.Info("channel API listening", "event", "api_listening", "addr", srv.Addr)
		errCh <- srv.ListenAndServe()
	}()
	select {
	case err := <-errCh:
		if errors.Is(err, http.ErrServerClosed) {
			return nil
		}
		return fmt.Errorf("http server: %w", err)
	case <-ctx.Done():
	}
	shctx, cancel := context.WithTimeout(context.Background(), shutdownTimeout)
	defer cancel()
	if err := srv.Shutdown(shctx); err != nil {
		return fmt.Errorf("graceful shutdown: %w", err)
	}
	return nil
}

// runLoops runs every component until ctx is canceled or one fails; the
// others are then stopped and waited for, bounded by shutdownTimeout. A
// signal-initiated stop returns nil (exit 0).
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
	case <-time.After(shutdownTimeout):
		return errors.New("notification-service: shutdown timed out")
	}
	close(errs)
	var all error
	for err := range errs {
		all = errors.Join(all, err)
	}
	log.Info("notification service stopped", "event", "shutdown", "reason", "signal")
	return all
}
