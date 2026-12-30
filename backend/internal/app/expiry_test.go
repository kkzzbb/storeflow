package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"sync"
	"testing"
	"time"
)

func createTestOrder(t *testing.T, svc *Service, actionID string, lines ...OrderLineInput) Order {
	t.Helper()
	order, err := svc.CreateOrder(context.Background(), actionID, testCustomer, CreateOrderInput{Lines: lines})
	if err != nil {
		t.Fatalf("CreateOrder(%s): %v", actionID, err)
	}
	return order
}

func expireOrder(t *testing.T, pool *sql.DB, orderID string) {
	t.Helper()
	if _, err := pool.Exec(`UPDATE orders SET expires_at = now() - interval '1 second' WHERE id = $1`, orderID); err != nil {
		t.Fatalf("expire order %s: %v", orderID, err)
	}
}

func assertOrderStatus(t *testing.T, svc *Service, orderID string, want OrderStatus) {
	t.Helper()
	order, err := svc.GetOrder(context.Background(), testManager, orderID)
	if err != nil {
		t.Fatalf("GetOrder(%s): %v", orderID, err)
	}
	if order.Status != want {
		t.Fatalf("order %s status = %s, want %s", orderID, order.Status, want)
	}
}

func assertStock(t *testing.T, pool *sql.DB, productID string, wantTotal, wantReserved int) {
	t.Helper()
	total, reserved := getStock(t, pool, productID)
	if total != wantTotal || reserved != wantReserved {
		t.Fatalf("%s stock = (total=%d, reserved=%d), want (total=%d, reserved=%d)", productID, total, reserved, wantTotal, wantReserved)
	}
}

func TestReleaseExpiredOrdersOnlyAffectsExpiredCreatedOrders(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	expiredA := createTestOrder(t, svc, "exp-a", OrderLineInput{ProductID: "milk", Qty: 20}, OrderLineInput{ProductID: "apple", Qty: 2})
	expiredB := createTestOrder(t, svc, "exp-b", OrderLineInput{ProductID: "milk", Qty: 4})
	active := createTestOrder(t, svc, "exp-active", OrderLineInput{ProductID: "milk", Qty: 3})
	picking := createTestOrder(t, svc, "exp-picking", OrderLineInput{ProductID: "milk", Qty: 1})
	if _, err := svc.StartPicking(ctx, "exp-start", testPicker, picking.ID); err != nil {
		t.Fatalf("StartPicking: %v", err)
	}
	for _, id := range []string{expiredA.ID, expiredB.ID, picking.ID} {
		expireOrder(t, pool, id)
	}

	released, err := svc.ReleaseExpiredOrders(ctx)
	if err != nil || released != 2 {
		t.Fatalf("ReleaseExpiredOrders = (%d, %v), want (2, nil)", released, err)
	}
	assertOrderStatus(t, svc, expiredA.ID, OrderCancelled)
	assertOrderStatus(t, svc, expiredB.ID, OrderCancelled)
	assertOrderStatus(t, svc, active.ID, OrderCreated)
	assertOrderStatus(t, svc, picking.ID, OrderPicking)
	assertStock(t, pool, "milk", 30, 4)
	assertStock(t, pool, "apple", 30, 0)

	// A second sweep must not release the same stock again.
	released, err = svc.ReleaseExpiredOrders(ctx)
	if err != nil || released != 0 {
		t.Fatalf("second ReleaseExpiredOrders = (%d, %v), want (0, nil)", released, err)
	}
	assertStock(t, pool, "milk", 30, 4)

	if _, err := svc.StartPicking(ctx, "exp-late", testPicker, expiredA.ID); !errors.Is(err, ErrConflict) {
		t.Fatalf("StartPicking on cancelled order = %v, want ErrConflict", err)
	}

	// The released stock can be bought again.
	createTestOrder(t, svc, "exp-reorder", OrderLineInput{ProductID: "milk", Qty: 26})
}

func TestReleaseExpiredOrdersSkipsLockedOrder(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	order := createTestOrder(t, svc, "skip-1", OrderLineInput{ProductID: "milk", Qty: 5})
	expireOrder(t, pool, order.ID)

	// Another transaction has claimed the order but has not committed yet.
	tx, err := pool.BeginTx(ctx, nil)
	if err != nil {
		t.Fatalf("begin tx: %v", err)
	}
	defer tx.Rollback()
	if _, err := tx.ExecContext(ctx, `UPDATE orders SET status = 'PICKING', picker_id = 'picker-1' WHERE id = $1`, order.ID); err != nil {
		t.Fatalf("claim order: %v", err)
	}

	if released, err := svc.ReleaseExpiredOrders(ctx); err != nil || released != 0 {
		t.Fatalf("ReleaseExpiredOrders = (%d, %v), want (0, nil)", released, err)
	}
	if err := tx.Commit(); err != nil {
		t.Fatalf("commit claim: %v", err)
	}
	assertOrderStatus(t, svc, order.ID, OrderPicking)
	assertStock(t, pool, "milk", 30, 5)
}

func TestReleaseExpiredOrdersConcurrentSweepsAcrossBatches(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	const orders = expiryBatchSize + 20
	if _, err := pool.Exec(`UPDATE products SET total = 1000 WHERE id IN ('milk', 'rice')`); err != nil {
		t.Fatalf("raise stock: %v", err)
	}
	for i := range orders {
		order := createTestOrder(t, svc, fmt.Sprintf("batch-%d", i), OrderLineInput{ProductID: "milk", Qty: 1}, OrderLineInput{ProductID: "rice", Qty: 2})
		expireOrder(t, pool, order.ID)
	}

	var wg sync.WaitGroup
	counts := make([]int, 3)
	errs := make([]error, 3)
	for i := range counts {
		wg.Add(1)
		go func() {
			defer wg.Done()
			counts[i], errs[i] = svc.ReleaseExpiredOrders(ctx)
		}()
	}
	wg.Wait()

	total := 0
	for i := range counts {
		if errs[i] != nil {
			t.Fatalf("sweep %d: %v", i, errs[i])
		}
		total += counts[i]
	}
	if total != orders {
		t.Fatalf("released %d orders in total, want %d", total, orders)
	}
	assertStock(t, pool, "milk", 1000, 0)
	assertStock(t, pool, "rice", 1000, 0)
}

func ageAction(t *testing.T, pool *sql.DB, actionID string, age time.Duration) {
	t.Helper()
	if _, err := pool.Exec(
		`UPDATE actions SET created_at = now() - make_interval(secs => $1) WHERE id = $2`,
		age.Seconds(), actionID,
	); err != nil {
		t.Fatalf("age action %s: %v", actionID, err)
	}
}

func countActions(t *testing.T, pool *sql.DB, actionID string) int {
	t.Helper()
	var n int
	if err := pool.QueryRow(`SELECT COUNT(*) FROM actions WHERE id = $1`, actionID).Scan(&n); err != nil {
		t.Fatalf("count action %s: %v", actionID, err)
	}
	return n
}

func TestDeleteOldActionsKeepsRecentRecords(t *testing.T) {
	svc, pool := setupTestService(t)
	line := OrderLineInput{ProductID: "milk", Qty: 1}

	oldOrder := createTestOrder(t, svc, "act-old", line)
	recentOrder := createTestOrder(t, svc, "act-recent", line)
	ageAction(t, pool, "act-old", actionRetention+time.Minute)
	ageAction(t, pool, "act-recent", actionRetention-time.Minute)

	if err := svc.DeleteOldActions(context.Background()); err != nil {
		t.Fatalf("DeleteOldActions: %v", err)
	}
	if got := countActions(t, pool, "act-old"); got != 0 {
		t.Fatalf("old action count = %d, want 0", got)
	}

	// Only the record is deleted, not the order it created.
	assertOrderStatus(t, svc, oldOrder.ID, OrderCreated)

	// A recent key still returns the saved order, while a deleted key creates a new one.
	if retry := createTestOrder(t, svc, "act-recent", line); retry.ID != recentOrder.ID {
		t.Fatalf("recent retry returned order %s, want %s", retry.ID, recentOrder.ID)
	}
	if again := createTestOrder(t, svc, "act-old", line); again.ID == oldOrder.ID {
		t.Fatalf("deleted key returned old order %s, want a new order", again.ID)
	}
}

func TestRunExpiryWorkerReleasesOnTickAndStops(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	order := createTestOrder(t, svc, "worker-1", OrderLineInput{ProductID: "milk", Qty: 5})

	done := make(chan struct{})
	go func() {
		defer close(done)
		svc.RunExpiryWorker(ctx, 20*time.Millisecond, slog.New(slog.NewTextHandler(io.Discard, nil)))
	}()

	expireOrder(t, pool, order.ID)
	ageAction(t, pool, "worker-1", actionRetention+time.Minute)
	deadline := time.Now().Add(5 * time.Second)
	for getReserved(t, pool, "milk") != 0 || countActions(t, pool, "worker-1") != 0 {
		if time.Now().After(deadline) {
			t.Fatal("worker did not release expired stock and delete the old action")
		}
		time.Sleep(10 * time.Millisecond)
	}
	assertOrderStatus(t, svc, order.ID, OrderCancelled)

	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("worker did not stop after cancellation")
	}
}
