package app

import (
	"context"
	"errors"
	"testing"
)

func TestIdempotencyKeysAreScopedToActor(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()
	in := CreateOrderInput{Lines: []OrderLineInput{{ProductID: "milk", Qty: 2}}}
	otherCustomer := Actor{ID: "customer-2", Role: RoleCustomer}

	first, err := svc.CreateOrder(ctx, "shared-key", testCustomer, in)
	if err != nil {
		t.Fatalf("CreateOrder as customer-1: %v", err)
	}
	second, err := svc.CreateOrder(ctx, "shared-key", otherCustomer, in)
	if err != nil {
		t.Fatalf("CreateOrder as customer-2: %v", err)
	}

	if first.ID == second.ID {
		t.Fatalf("customer-2 received customer-1's order %s", first.ID)
	}
	if first.CustomerID != "customer-1" || second.CustomerID != "customer-2" {
		t.Fatalf("customer IDs = %q and %q, want customer-1 and customer-2", first.CustomerID, second.CustomerID)
	}
	assertStock(t, pool, "milk", 30, 4)
}

func TestPickingIsLimitedToAssignedPickerOrManager(t *testing.T) {
	svc, pool := setupTestService(t)
	ctx := context.Background()
	otherPicker := Actor{ID: "picker-2", Role: RolePicker}

	order := createTestOrder(t, svc, "own-order", OrderLineInput{ProductID: "milk", Qty: 2}, OrderLineInput{ProductID: "apple", Qty: 1})
	if order.PickerID != nil {
		t.Fatalf("new order picker = %q, want none", *order.PickerID)
	}
	order, err := svc.StartPicking(ctx, "own-start", testPicker, order.ID)
	if err != nil {
		t.Fatalf("StartPicking: %v", err)
	}
	if order.PickerID == nil || *order.PickerID != testPicker.ID {
		t.Fatalf("picker = %v, want %s", order.PickerID, testPicker.ID)
	}

	version := 0
	if _, err := svc.PickItem(ctx, "own-pick-2", otherPicker, order.ID, order.Items[0].ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("PickItem by another picker = %v, want ErrForbidden", err)
	}
	if _, err := svc.MarkItemMissing(ctx, "own-miss-2", otherPicker, order.ID, order.Items[0].ID, MarkItemMissingInput{Version: &version}); !errors.Is(err, ErrForbidden) {
		t.Fatalf("MarkItemMissing by another picker = %v, want ErrForbidden", err)
	}
	if _, err := svc.CompletePicking(ctx, "own-done-2", otherPicker, order.ID); !errors.Is(err, ErrForbidden) {
		t.Fatalf("CompletePicking by another picker = %v, want ErrForbidden", err)
	}
	assertStock(t, pool, "milk", 30, 2)
	assertStock(t, pool, "apple", 30, 1)

	// The assigned picker leaves halfway through, and a manager finishes the order.
	if _, err := svc.PickItem(ctx, "own-pick", testPicker, order.ID, order.Items[0].ID); err != nil {
		t.Fatalf("PickItem by assigned picker: %v", err)
	}
	if _, err := svc.PickItem(ctx, "own-pick-m", testManager, order.ID, order.Items[1].ID); err != nil {
		t.Fatalf("PickItem by manager: %v", err)
	}
	order, err = svc.CompletePicking(ctx, "own-done-m", testManager, order.ID)
	if err != nil {
		t.Fatalf("CompletePicking by manager: %v", err)
	}
	if order.Status != OrderReady || *order.PickerID != testPicker.ID {
		t.Fatalf("order = (%s, picker %s), want (READY, picker %s)", order.Status, *order.PickerID, testPicker.ID)
	}
}
