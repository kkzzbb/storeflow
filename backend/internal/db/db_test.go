package db

import (
	"context"
	"database/sql"
	"os"
	"path/filepath"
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

// An existing database with data from migration 001 must upgrade without losing orders.
func TestMigrateUpgradesExistingOrders(t *testing.T) {
	pool, _ := setupEmptyDB(t)
	ctx := context.Background()

	initSQL, err := os.ReadFile(filepath.Join(migrationsDir, "001_init.sql"))
	if err != nil {
		t.Fatalf("read 001: %v", err)
	}
	oldDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(oldDir, "001_init.sql"), initSQL, 0o600); err != nil {
		t.Fatalf("write 001: %v", err)
	}
	if err := Migrate(ctx, pool, oldDir); err != nil {
		t.Fatalf("migrate to 001: %v", err)
	}
	if _, err := pool.ExecContext(ctx, `
		INSERT INTO orders (id, status, total_cents, expires_at) VALUES
			('created', 'CREATED', 180, now()),
			('picking', 'PICKING', 180, now()),
			('ready', 'READY', 180, now());
		INSERT INTO order_items (id, order_id, product_id, qty, price_cents, status, picked_at) VALUES
			('i1', 'created', 'milk', 1, 180, 'PENDING', NULL),
			('i2', 'ready', 'milk', 1, 180, 'PICKED', now());
		INSERT INTO actions (id, role, fingerprint, request, result) VALUES ('k', 'customer', 'f', '{}', '{}');
	`); err != nil {
		t.Fatalf("insert old data: %v", err)
	}

	if err := Migrate(ctx, pool, migrationsDir); err != nil {
		t.Fatalf("upgrade: %v", err)
	}

	var orders, withPicker, actions int
	if err := pool.QueryRowContext(ctx, `
		SELECT (SELECT count(*) FROM orders WHERE customer_id = 'legacy'),
			(SELECT count(*) FROM orders WHERE picker_id = 'legacy'),
			(SELECT count(*) FROM actions WHERE actor_id = 'legacy')`,
	).Scan(&orders, &withPicker, &actions); err != nil {
		t.Fatalf("query upgraded data: %v", err)
	}
	if orders != 3 || withPicker != 2 || actions != 1 {
		t.Fatalf("legacy (orders, with picker, actions) = (%d, %d, %d), want (3, 2, 1)", orders, withPicker, actions)
	}
}
