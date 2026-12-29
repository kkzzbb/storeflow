package app

import (
	"context"
	"database/sql"
	"errors"
	"os"
	"sync"
	"testing"
	"time"

	"storeflow/backend/internal/db"
)

var (
	testCustomer = Actor{ID: "customer-1", Role: RoleCustomer}
	testPicker   = Actor{ID: "picker-1", Role: RolePicker}
	testManager  = Actor{ID: "manager-1", Role: RoleManager}
)

func setupTestService(t *testing.T) (*Service, *sql.DB) {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set; skipping integration test")
	}

	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	if _, err := pool.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	if err := db.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	return NewService(pool), pool
}

func getReserved(t *testing.T, pool *sql.DB, productID string) int {
	t.Helper()
	var reserved int
	if err := pool.QueryRow(`SELECT reserved FROM products WHERE id = $1`, productID).Scan(&reserved); err != nil {
		t.Fatalf("query reserved for %s: %v", productID, err)
	}
	return reserved
}

func TestCreateOrderIdempotencyAndConflict(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	req := CreateOrderInput{
		Lines: []OrderLineInput{
			{ProductID: "milk", Qty: 2},
			{ProductID: "rice", Qty: 3},
		},
	}

	// First call creates the order and reserves stock.
	first, err := svc.CreateOrder(ctx, "action1", testCustomer, req)
	if err != nil {
		t.Fatalf("first CreateOrder failed: %v", err)
	}
	if first.ID == "" || len(first.Items) != 2 {
		t.Fatalf("unexpected order: %+v", first)
	}
	for _, item := range first.Items {
		if item.ProductName == "" {
			t.Fatalf("item %s has no product name", item.ProductID)
		}
	}

	// Retry with same action ID and same payload returns exact same order.
	second, err := svc.CreateOrder(ctx, "action1", testCustomer, req)
	if err != nil {
		t.Fatalf("retry CreateOrder failed: %v", err)
	}
	if second.ID != first.ID {
		t.Fatalf("expected same order ID %s, got %s", first.ID, second.ID)
	}
	if got := getReserved(t, pool, "milk"); got != 2 {
		t.Fatalf("expected milk reserved 2, got %d", got)
	}

	// Reusing action ID with a different payload must fail with ErrConflict.
	differentReq := CreateOrderInput{
		Lines: []OrderLineInput{
			{ProductID: "milk", Qty: 5},
		},
	}
	_, err = svc.CreateOrder(ctx, "action1", testCustomer, differentReq)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on payload mismatch, got %v", err)
	}
}

func TestCreateOrderRollbackOnInsufficientStock(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	// apple has 30 available, milk only has 30 (request 31 fails)
	_, err := svc.CreateOrder(ctx, "act-rollback", testCustomer, CreateOrderInput{
		Lines: []OrderLineInput{
			{ProductID: "apple", Qty: 5},
			{ProductID: "milk", Qty: 31},
		},
	})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("expected ErrConflict on insufficient stock, got %v", err)
	}

	// Verify apple reservation was rolled back.
	if got := getReserved(t, pool, "apple"); got != 0 {
		t.Fatalf("expected apple reserved 0 after rollback, got %d", got)
	}
}

func TestCreateOrderConcurrentNoOversell(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	// Two customers simultaneously try to buy 20 milk (only 30 exsit)
	var wg sync.WaitGroup
	errs := make([]error, 2)

	for i, actionID := range []string{"act-race-1", "act-race-2"} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			_, errs[idx] = svc.CreateOrder(ctx, id, testCustomer, CreateOrderInput{
				Lines: []OrderLineInput{
					{ProductID: "milk", Qty: 20},
				},
			})
		}(i, actionID)
	}
	wg.Wait()

	var sucesses, conflicts int
	for _, err := range errs {
		if err == nil {
			sucesses++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if sucesses != 1 || conflicts != 1 {
		t.Fatalf("got %d successes and %d conflicts, expected 1 each", sucesses, conflicts)
	}
	if got := getReserved(t, pool, "milk"); got != 20 {
		t.Fatalf("milk reserved = %d, want 20", got)
	}
}

func TestCreateOrderConcurrentRetryReturnsSameOrder(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()

	// Hold the milk row so both requests are in flight before either can finish.
	blocker, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin blocker: %v", err)
	}
	defer blocker.Rollback()
	if _, err := blocker.ExecContext(ctx, `SELECT 1 FROM products WHERE id = 'milk' FOR UPDATE`); err != nil {
		t.Fatalf("lock milk: %v", err)
	}

	// 20 of 30 milk: the stock covers one order but not two.
	var wg sync.WaitGroup
	orders := make([]Order, 2)
	errs := make([]error, 2)
	for i := range orders {
		wg.Add(1)
		go func() {
			defer wg.Done()
			orders[i], errs[i] = svc.CreateOrder(ctx, "same-key", testCustomer, CreateOrderInput{
				Lines: []OrderLineInput{{ProductID: "milk", Qty: 20}},
			})
		}()
	}

	for waiting := 0; waiting < 2; time.Sleep(10 * time.Millisecond) {
		if err := pool.QueryRowContext(ctx, `SELECT count(*) FROM pg_locks WHERE NOT granted`).Scan(&waiting); err != nil {
			t.Fatalf("wait for both requests to block: %v", err)
		}
	}
	if err := blocker.Rollback(); err != nil {
		t.Fatalf("release milk: %v", err)
	}
	wg.Wait()

	for i, err := range errs {
		if err != nil {
			t.Fatalf("request %d: %v", i, err)
		}
	}
	if orders[0].ID != orders[1].ID {
		t.Fatalf("got different orders %s and %s for the same key", orders[0].ID, orders[1].ID)
	}
	if got := getReserved(t, pool, "milk"); got != 20 {
		t.Fatalf("milk reserved = %d, want 20", got)
	}
}
