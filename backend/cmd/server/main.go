package main

import (
	"context"
	"errors"
	"log"
	"net/http"
	"os"
	"time"

	"storeflow/backend/internal/app"
	"storeflow/backend/internal/db"
	"storeflow/backend/internal/httpapi"
)

func main() {
	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		log.Fatal("DATABASE_URL environment variable is required")
	}
	port := envOr("PORT", "8080")
	migrationsDir := envOr("MIGRATIONS_DIR", "migrations")

	ctx := context.Background()

	pool, err := db.Open(ctx, dsn)
	if err != nil {
		log.Fatalf("database connection failed: %v", err)
	}
	defer pool.Close()

	if err := db.Migrate(ctx, pool, migrationsDir); err != nil {
		log.Fatalf("database migration failed: %v", err)
	}

	tokens := map[string]string{
		envOr("CUSTOMER_TOKEN", "dev-customer-token"): "customer",
		envOr("PICKER_TOKEN", "dev-picker-token"): "picker",
		envOr("MANAGER_TOKEN", "dev-manager-token"): "manager",
	}

	svc := app.NewService(pool)
	handler := httpapi.NewHandler(svc, pool, tokens)

	srv := &http.Server{
		Addr:								":" + port,
		Handler:						handler,
		ReadHeaderTimeout: 	5 * time.Second,
	}
	
	log.Printf("server listening on: %s", port)
	if err := srv.ListenAndServe(); err != nil && !errors.Is(err, http.ErrServerClosed) {
		log.Fatalf("server error: %v", err)
	}
}

func envOr(key, fallback string) string {
	if v := os.Getenv(key); v != "" {
		return v
	}
	return fallback
}