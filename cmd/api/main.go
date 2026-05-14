// Invoice & Payment API binary. Wires up:
//   - pgx pool + migrations
//   - middleware stack: request_id, recover, logger
//   - auth middleware (api keys) for all /v1/* routes
//   - handlers: customers, invoices, payments, webhooks
//   - webhook delivery worker (background goroutine)
//   - demo seed: on cold start with zero businesses, creates one and prints
//     the plaintext API key. README curl examples use this key.
package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/adityansusarla/dodo-assignment/internal/auth"
	"github.com/adityansusarla/dodo-assignment/internal/config"
	"github.com/adityansusarla/dodo-assignment/internal/customers"
	"github.com/adityansusarla/dodo-assignment/internal/db"
	"github.com/adityansusarla/dodo-assignment/internal/invoices"
	"github.com/adityansusarla/dodo-assignment/internal/middleware"
	"github.com/adityansusarla/dodo-assignment/internal/payments"
	"github.com/adityansusarla/dodo-assignment/internal/psp"
	"github.com/adityansusarla/dodo-assignment/internal/webhooks"
	"github.com/adityansusarla/dodo-assignment/migrations"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5/pgxpool"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, &slog.HandlerOptions{Level: slog.LevelInfo}))
	slog.SetDefault(logger)

	cfg, err := config.Load()
	if err != nil {
		logger.Error("config", "err", err)
		os.Exit(1)
	}

	ctx, stop := signal.NotifyContext(context.Background(), syscall.SIGINT, syscall.SIGTERM)
	defer stop()

	pool, err := db.Open(ctx, cfg.DatabaseURL)
	if err != nil {
		logger.Error("db open", "err", err)
		os.Exit(1)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool, migrations.FS); err != nil {
		logger.Error("migrate", "err", err)
		os.Exit(1)
	}
	logger.Info("migrations applied")

	if err := seedDemoIfEmpty(ctx, pool, logger); err != nil {
		logger.Error("seed", "err", err)
		// non-fatal: keep starting up
	}

	pspClient := psp.New(cfg.PSPBaseURL, cfg.PSPTimeout)

	// Handlers.
	custH := &customers.Handler{Pool: pool}
	invH := &invoices.Handler{Pool: pool}
	payH := &payments.Handler{Pool: pool, PSP: pspClient}
	whH := &webhooks.Handler{Pool: pool}

	// v1 mux — auth-protected.
	v1 := http.NewServeMux()
	custH.Routes(v1)
	invH.Routes(v1)
	payH.Routes(v1)
	whH.Routes(v1)

	// Public mux.
	root := http.NewServeMux()
	root.HandleFunc("GET /healthz", func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusOK)
	})
	root.HandleFunc("GET /readyz", func(w http.ResponseWriter, r *http.Request) {
		if err := pool.Ping(r.Context()); err != nil {
			w.WriteHeader(http.StatusServiceUnavailable)
			return
		}
		w.WriteHeader(http.StatusOK)
	})
	root.Handle("/v1/", auth.Middleware(pool)(v1))

	handler := chain(root,
		middleware.RequestID,
		middleware.Recover(logger),
		middleware.Logger(logger),
	)

	srv := &http.Server{
		Addr:              fmt.Sprintf(":%d", cfg.APIPort),
		Handler:           handler,
		ReadHeaderTimeout: 10 * time.Second,
	}

	// Webhook delivery worker.
	go webhooks.NewWorker(pool, logger, cfg.WebhookWorkerInterval).Run(ctx)

	go func() {
		logger.Info("api listening", "port", cfg.APIPort)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			logger.Error("listen", "err", err)
			os.Exit(1)
		}
	}()

	<-ctx.Done()
	logger.Info("shutting down")
	shutdownCtx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	_ = srv.Shutdown(shutdownCtx)
}

func chain(h http.Handler, mws ...func(http.Handler) http.Handler) http.Handler {
	for i := len(mws) - 1; i >= 0; i-- {
		h = mws[i](h)
	}
	return h
}

// seedDemoIfEmpty inserts one business + one API key on a cold database so
// the docker compose up demo and curl examples Just Work. Prints the
// plaintext key to stdout once — it will never be retrievable again.
func seedDemoIfEmpty(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	var count int
	if err := pool.QueryRow(ctx, `SELECT COUNT(*) FROM businesses`).Scan(&count); err != nil {
		return err
	}
	if count > 0 {
		return nil
	}

	g, err := auth.Generate()
	if err != nil {
		return err
	}

	tx, err := pool.Begin(ctx)
	if err != nil {
		return err
	}
	defer tx.Rollback(ctx)

	var businessID uuid.UUID
	if err := tx.QueryRow(ctx, `
		INSERT INTO businesses (name) VALUES ('Demo Business') RETURNING id
	`).Scan(&businessID); err != nil {
		return err
	}
	if _, err := tx.Exec(ctx, `
		INSERT INTO api_keys (business_id, prefix, secret_hash)
		VALUES ($1, $2, $3)
	`, businessID, g.Prefix, g.SecretHash); err != nil {
		return err
	}
	if err := tx.Commit(ctx); err != nil {
		return err
	}

	logger.Info("seeded demo business", "business_id", businessID)
	fmt.Fprintf(os.Stdout, "\n=== DEMO API KEY (saved nowhere else) ===\n%s\n=========================================\n\n", g.Plaintext)
	return nil
}
