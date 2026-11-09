package app

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

func validLines(n int) []OrderLineInput {
	lines := make([]OrderLineInput, 0, n)
	for i := range n {
		lines = append(lines, OrderLineInput{ProductID: fmt.Sprintf("p%02d", i), Qty: 1})
	}
	return lines
}

func TestNormalizeCartMergesAndSorts(t *testing.T) {
	input := []OrderLineInput{
		{ProductID: "oats", Qty: 2},
		{ProductID: "milk", Qty: 1},
		{ProductID: " oats", Qty: 3},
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
		name  string
		input []OrderLineInput
	}{
		{"empty cart", nil},
		{"empty product id", []OrderLineInput{{ProductID: "", Qty: 1}}},
		{"whitespace product id", []OrderLineInput{{ProductID: "    ", Qty: 1}}},
		{"zero qty", []OrderLineInput{{ProductID: "milk", Qty: 0}}},
		{"negative qty", []OrderLineInput{{ProductID: "milk", Qty: -1}}},
		{"qty over max", []OrderLineInput{{ProductID: "milk", Qty: MaxLineQty + 1}}},
		{"merged qty over max", []OrderLineInput{{ProductID: "milk", Qty: 70}, {ProductID: "milk", Qty: 40}}},
		{"too many lines", validLines(MaxCartLines + 1)},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			_, err := NormalizeCart(tc.input)
			if !errors.Is(err, ErrBadRequest) {
				t.Fatalf("input %+v: expected ErrBadRequest, received %v", tc.input, err)
			}
		})
	}
}

func TestNormalizeCartAcceptsBoundaries(t *testing.T) {
	cases := []struct {
		name  string
		input []OrderLineInput
	}{
		{"exactly max lines", validLines(MaxCartLines)},
		{"exactly max qty", []OrderLineInput{{ProductID: "milk", Qty: MaxLineQty}}},
		{"merged exactly max qty", []OrderLineInput{{ProductID: "milk", Qty: 60}, {ProductID: "milk", Qty: 40}}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := NormalizeCart(tc.input); err != nil {
				t.Fatalf("expected success, got %v", err)
			}
		})
	}
}

func TestRecalculateTotal(t *testing.T) {
	items := []OrderItem{
		{Qty: 2, Price: 180, Status: ItemPicked},
		{Qty: 1, Price: 250, Status: ItemPending},
		{Qty: 1, Price: 300, Status: ItemMissing},
		{Qty: 1, Price: 400, Status: ItemProposed},
	}
	if got, want := RecalculateTotal(items), int64(2*180+250+400); got != want {
		t.Fatalf("got %d, want %d", got, want)
	}
	if got := RecalculateTotal(nil); got != 0 {
		t.Fatalf("empty order total = %d, want 0", got)
	}
}

func TestSortOrderItems(t *testing.T) {
	items := []OrderItem{
		{ID: "e", Zone: "UNKNOWN", Aisle: 1},
		{ID: "d", Zone: "FROZEN", Aisle: 1},
		{ID: "c", Zone: "DRY", Aisle: 9},
		{ID: "b", Zone: "DRY", Aisle: 2},
		{ID: "a", Zone: "DRY", Aisle: 2},
	}
	SortOrderItems(items)
	var got []string
	for _, it := range items {
		got = append(got, it.ID)
	}
	if want := "a,b,c,d,e"; strings.Join(got, ",") != want {
		t.Fatalf("got %v, want %s", got, want)
	}
}
