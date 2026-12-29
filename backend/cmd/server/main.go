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

	"storeflow/backend/internal/app"
	"storeflow/backend/internal/db"
	"storeflow/backend/internal/httpapi"
)

func main() {
	logger := slog.New(slog.NewJSONHandler(os.Stdout, nil))
	slog.SetDefault(logger)

	if err := run(logger); err != nil {
		logger.Error("server exited with error", "err", err)
		os.Exit(1)
	}
}

func run(logger *slog.Logger) error {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		return errors.New("DATABASE_URL environment variable is required")
	}
	port := envOr("PORT", "8080")
	migrationsDir := envOr("MIGRATIONS_DIR", "migrations")

	startupCtx, cancelStartup := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelStartup()

	pool, err := db.Open(startupCtx, dsn)
	if err != nil {
		return fmt.Errorf("database connection failed: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(startupCtx, pool, migrationsDir); err != nil {
		return fmt.Errorf("database migration failed: %v", err)
	}

	tokens := map[string]app.Actor{
		envOr("CUSTOMER_TOKEN", "dev-customer-token"): {ID: "customer-1", Role: app.RoleCustomer},
		envOr("PICKER_TOKEN", "dev-picker-token"):     {ID: "picker-1", Role: app.RolePicker},
		envOr("MANAGER_TOKEN", "dev-manager-token"):   {ID: "manager-1", Role: app.RoleManager},
	}
	// Optional second users for trying out ownership checks. They have no default token.
	if token := os.Getenv("CUSTOMER2_TOKEN"); token != "" {
		tokens[token] = app.Actor{ID: "customer-2", Role: app.RoleCustomer}
	}
	if token := os.Getenv("PICKER2_TOKEN"); token != "" {
		tokens[token] = app.Actor{ID: "picker-2", Role: app.RolePicker}
	}

	svc := app.NewService(pool)
	handler := httpapi.NewHandler(svc, pool, tokens)

	srv := &http.Server{
		Addr:								":" + port,
		Handler:						handler,
		ReadHeaderTimeout: 	5 * time.Second,
		ReadTimeout: 				10 * time.Second,
		WriteTimeout: 			10 * time.Second,
		IdleTimeout:				60 * time.Second,
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()

	// Deferred after pool.Close, so the worker always stops before the database closes.
	workerCtx, cancelWorker := context.WithCancel(ctx)
	workerDone := make(chan struct{})
	go func() {
		defer close(workerDone)
		svc.RunExpiryWorker(workerCtx, app.ExpirySweepInterval, logger)
	}()
	defer func() {
		cancelWorker()
		<-workerDone
	}()

	errCh := make(chan error, 1)
	go func() {
		logger.Info("server listening", "addr", srv.Addr)
		if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
			errCh <- err
		}
	}()

	select {
	case	err := <-errCh:
		return fmt.Errorf("listen and serve: %w", err)
	case <-ctx.Done():
		stop()
		logger.Info("shutdown signal received, draining in-flight requests")
	}

	shutdownCtx, cancelShutdown := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancelShutdown()

	if err := srv.Shutdown(shutdownCtx); err != nil {
		return fmt.Errorf("graceful shutdown failed: %w", err)
	}

	logger.Info("server stopped cleanly")
	return nil
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}