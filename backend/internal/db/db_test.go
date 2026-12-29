package db

import (
	"context"
	"database/sql"
	"os"
	"sync"
	"testing"
	"time"
)

const migrationsDir = "../../migrations"

func setupEmptyDB(t *testing.T) (*sql.DB, string) {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}

	pool, err := Open(context.Background(), dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })
	resetSchema(t, pool)
	return pool, dsn
}

func resetSchema(t *testing.T, pool *sql.DB) {
	t.Helper()
	if _, err := pool.Exec(`DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
}

func TestMigrateConcurrentServersOnEmptyDatabase(t *testing.T) {
	pool, dsn := setupEmptyDB(t)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	files, err := migrationFiles(migrationsDir)
	if err != nil {
		t.Fatalf("list migrations: %v", err)
	}

	// Each server has its own connection pool, as separate processes would.
	servers := make([]*sql.DB, 3)
	for i := range servers {
		if servers[i], err = Open(ctx, dsn); err != nil {
			t.Fatalf("open server %d: %v", i, err)
		}
		defer servers[i].Close()
	}

	for round := range 5 {
		resetSchema(t, pool)

		var wg sync.WaitGroup
		errs := make([]error, len(servers))
		for i, server := range servers {
			wg.Add(1)
			go func() {
				defer wg.Done()
				errs[i] = Migrate(ctx, server, migrationsDir)
			}()
		}
		wg.Wait()

		for i, err := range errs {
			if err != nil {
				t.Fatalf("round %d, server %d: %v", round, i, err)
			}
		}

		var applied int
		if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM schema_migrations`).Scan(&applied); err != nil {
			t.Fatalf("count migrations: %v", err)
		}
		if applied != len(files) {
			t.Fatalf("round %d applied %d migrations, want %d", round, applied, len(files))
		}
	}
}
