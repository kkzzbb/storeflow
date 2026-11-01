package app

import (
	"errors"
	"testing"
)

func TestNormalizeCartMergesAndSorts(t *testing.T) {
	input := []OrderLineInput{
		{ProductID: "oats", Qty: 2},
		{ProductID: "milk", Qty: 1},
		{ProductID: "oats", Qty: 3},
	}

	rec, err := NormalizeCart(input)
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if len(rec) != 2 {
		t.Fatalf("expected 2 merged lines, received %d", len(rec))
	}
	if rec[0].ProductID != "milk" || rec[0].Qty != 1 {
		t.Errorf("expected first line milk, received %+v", rec[0])
	}
	if rec[1].ProductID != "oats" || rec[1].Qty != 5 {
		t.Errorf("expected second line oats, received %+v", rec[1])
	}
}

func TestNormalizeCartRejectsInvalidBounds(t *testing.T) {
	cases := []struct {
		name	string
		input []OrderLineInput
	}{
		{"empty cart", nil},
		{"zero qty", []OrderLineInput{{ProductID: "milk", Qty: 0}}},
		{"negative qty", []OrderLineInput{{ProductID: "milk", Qty: -1}}},
		{"too many lines", make([]OrderLineInput, MaxCartLines+1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeCart(tc.input)
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("expected ErrBadRequest, received %v", err)
			}
		})
	}
}

func TestSortOrderItemsAndRecalculate(t *testing.T) {
	items := []OrderItem{
		{ID: "3", ProductID: "peas", Zone: "FROZEN", Aisle: 1, Qty: 1, Price: 250, Status: ItemPending},
		{ID: "1", ProductID: "oats", Zone: "DRY", Aisle: 4, Qty: 2, Price: 180, Status: ItemPicked},
		{ID: "2", ProductID: "apples", Zone: "PRODUCE", Aisle: 2, Qty: 1, Price: 300, Status: ItemMissing},
	}

	SortOrderItems(items)

	if items[0].ProductID != "oats" || items[1].ProductID != "apples" || items[2].ProductID != "peas" {
		t.Fatalf("unexpected sort order: %+v", items)
	}

	total := RecalculateTotal(items)
	expectedTotal := int64(2*180 + 1*250)
	if (total != expectedTotal) {
		t.Errorf("expected total %d, received %d", expectedTotal, total)
	}
}