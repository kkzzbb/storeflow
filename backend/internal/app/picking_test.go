package app

import (
	"context"
	"database/sql"
	"errors"
	"sync"
	"testing"
)

func getStock(t *testing.T, pool *sql.DB, productID string) (total int, reserved int) {
	t.Helper()
	if err := pool.QueryRow(`SELECT total, reserved FROM products WHERE id = $1`, productID).Scan(&total, &reserved); err != nil {
		t.Fatalf("query stock for %s: %v", productID, err)
	}
	return total, reserved
}

func TestPickingLifecycleAndStockDeduction(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	initialTotal, _ := getStock(t, pool, "milk")

	order, err := svc.CreateOrder(ctx, "ord-pick-1", testCustomer, CreateOrderInput{
		Lines: []OrderLineInput{
			{ProductID: "milk", Qty: 3},
			{ProductID: "apple", Qty: 2},
		},
	})
	if err != nil {
		t.Fatalf("CreateOrder failed: %v", err)
	}

	_, err = svc.PickItem(ctx, "pick-early", testPicker, order.ID, order.Items[0].ID)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("PickItem before StartPicking = %v, want ErrConflict", err)
	}

	order, err = svc.StartPicking(ctx, "start-1", testPicker, order.ID)
	if err != nil {
		t.Fatalf("StartPicking failed: %v", err)
	}
	if order.Status != "PICKING" {
		t.Fatalf("status = %s, want PICKING", order.Status)
	}

	firstItem := order.Items[0]
	order, err = svc.PickItem(ctx, "pick-item-1", testPicker, order.ID, firstItem.ID)
	if err != nil {
		t.Fatalf("PickItem 1 failed: %v", err)
	}
	order, err = svc.PickItem(ctx, "pick-item-1", testPicker, order.ID, firstItem.ID)
	if err != nil {
		t.Fatalf("PickItem 1 retry failed: %v", err)
	}

	_, err = svc.CompletePicking(ctx, "complete-early", testPicker, order.ID)
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("CompletePicking with pending item = %v, want ErrConflict", err)
	}

	secondItem := order.Items[1]
	order, err = svc.PickItem(ctx, "pick-item-2", testPicker, order.ID, secondItem.ID)
	if err != nil {
		t.Fatalf("PickItem 2 failed: %v", err)
	}

	gotTotal, gotReserved := getStock(t, pool, "milk")
	if gotTotal != initialTotal-3 || gotReserved != 0 {
		t.Fatalf("milk stock = (total=%d, reserved=%d), want (total=%d, reserved=0)", gotTotal, gotReserved, initialTotal-3)
	}

	order, err = svc.CompletePicking(ctx, "complete-1", testPicker, order.ID)
	if err != nil {
		t.Fatalf("CompletePicking failed: %v", err)
	}
	if order.Status != "READY" {
		t.Fatalf("final status = %s, want PICKED", order.Status)
	}
}

func TestStartPickingConcurrentClaimRace(t *testing.T) {
	svc, _ := setupTestService(t)
	ctx := context.Background()

	order, err := svc.CreateOrder(ctx, "ord-race", testCustomer, CreateOrderInput{
		Lines: []OrderLineInput{{ProductID: "milk", Qty: 1}},
	})
	if err != nil {
		t.Fatalf("CreateOrder failed: %v", err)
	}

	var wg sync.WaitGroup
	errs := make([]error, 2)

	for i, actionID := range []string{"claim-picker-a", "claim-picker-b"} {
		wg.Add(1)
		go func(idx int, id string) {
			defer wg.Done()
			_, errs[idx] = svc.StartPicking(ctx, id, testPicker, order.ID)
		}(i, actionID)
	}
	wg.Wait()

	var successes, conflicts int
	for _, err := range errs {
		if err == nil {
			successes++
		} else if errors.Is(err, ErrConflict) {
			conflicts++
		} else {
			t.Fatalf("unexpected error: %v", err)
		}
	}

	if successes != 1 || conflicts != 1 {
		t.Fatalf("got %d successes and %d conflicts, want 1 and 1", successes, conflicts)
	}
}

func TestMarkItemMissingReleasesStockAndRecalculateTotal(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()

	order, err := svc.CreateOrder(ctx, "miss-ord-1", testCustomer, CreateOrderInput{
		Lines: []OrderLineInput{
			{ProductID: "milk", Qty: 2},
			{ProductID: "apple", Qty: 1},
		},
	})
	if err != nil {
		t.Fatalf("CreateOrder: %v", err)
	}
	order, err = svc.StartPicking(ctx, "miss-start-1", testPicker, order.ID)
	if err != nil {
		t.Fatalf("StartPicking: %v", err)
	}

	var milkItem, appleItem OrderItem
	for _, it := range order.Items {
		if it.ProductID == "milk" {
			milkItem = it
		} else if it.ProductID == "apple" {
			appleItem = it
		}
	}

	staleVer := 99
	_, err = svc.MarkItemMissing(ctx, "miss-stale", testPicker, order.ID, milkItem.ID, MarkItemMissingInput{Version: &staleVer})
	if !errors.Is(err, ErrConflict) {
		t.Fatalf("stale version err %v, want ErrConflict", err)
	}

	_, err = svc.MarkItemMissing(ctx, "miss-nil", testPicker, order.ID, milkItem.ID, MarkItemMissingInput{})
	if !errors.Is(err, ErrBadRequest) {
		t.Fatalf("nil version err = %v, want ErrBadRequest", err)
	}

	ver := milkItem.Version
	order, err = svc.MarkItemMissing(ctx, "miss-ok", testPicker, order.ID, milkItem.ID, MarkItemMissingInput{Version: &ver})
	if err != nil {
		t.Fatalf("MarkItemMissing: %v", err)
	}
	if order.Total != 300 {
		t.Fatalf("order.Total = %d, want 300", order.Total)
	}

	_, milkReserved := getStock(t, pool, "milk")
	if milkReserved != 0 {
		t.Fatalf("milk reserved = %d, want 0", milkReserved)
	}

	if _, err := svc.PickItem(ctx, "miss-pick-apple", testPicker, order.ID, appleItem.ID); err != nil {
		t.Fatalf("PickItem(apple): %v", err)
	}
	order, err = svc.CompletePicking(ctx, "miss-comp", testPicker, order.ID)
	if err != nil {
		t.Fatalf("CompletePicking: %v", err)
	}
	if order.Status != OrderReady {
		t.Fatalf("final status = %s, want READY", order.Status)
	}
}