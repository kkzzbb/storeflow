package app

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
)

// Role represents one of the three roles available in the demo.
type Role string

const (
	RoleCustomer Role = "customer"
	RolePicker   Role = "picker"
	RoleManager  Role = "manager"
)

// Actor is the authenticated user performing a request.
type Actor struct {
	ID   string
	Role Role
}

// OrderStatus represents the possible states of an order.
type OrderStatus string

const (
	OrderCreated   OrderStatus = "CREATED"
	OrderPicking   OrderStatus = "PICKING"
	OrderReady     OrderStatus = "READY"
	OrderCancelled OrderStatus = "CANCELLED"
)

// ItemStatus represents the possible states of an order item.
type ItemStatus string

const (
	ItemPending ItemStatus = "PENDING"
	ItemPicked  ItemStatus = "PICKED"
	ItemMissing ItemStatus = "MISSING"
)

// Limits for incoming data to prevent excessively large requests and calculations.
const (
	MaxCartLines      = 50
	MaxLineQty        = 100
	MaxUnitPriceCents = 1_000_000 // € 10,000.00 EUR
)

// Business errors that are converted to HTTP status codes in httpapi/server.go.
var (
	ErrBadRequest = errors.New("invalid request")
	ErrForbidden  = errors.New("forbidden for role or current state")
	ErrNotFound   = errors.New("entity not found")
	ErrConflict   = errors.New("state, stock, version, or idempotency conflict")
)

// Product represents an item in the store's catalog and its current stock.
type Product struct {
	ID        string `json:"id"`
	Name      string `json:"name"`
	Zone      string `json:"zone"` // DRY, PRODUCE, CHILLED, or FROZEN
	Aisle     int    `json:"aisle"`
	Price     int64  `json:"price_cents"`
	Total     int    `json:"total"`
	Reserved  int    `json:"reserved"`
	Available int    `json:"available"`
	Blocked   bool   `json:"blocked"` // True if the product is blocked for sale due to stock issues or other reasons.
}

// OrderLineInput represents an item requested by the customer when creating an order.
type OrderLineInput struct {
	ProductID string `json:"product_id"`
	Qty       int    `json:"qty"`
}

// OrderItem represents an item in an order, with its own version for optimistic concurrency control.
type OrderItem struct {
	ID          string     `json:"id"`
	OrderID     string     `json:"order_id"`
	ProductID   string     `json:"product_id"`
	ProductName string     `json:"product_name"`
	Zone        string     `json:"zone"`
	Aisle       int        `json:"aisle"`
	Qty         int        `json:"qty"`
	Price       int64      `json:"price_cents"` // Price at the time the stock was reserved.
	Status      ItemStatus `json:"status"`
	Version     int        `json:"version"` // Incremented whenever the item is updated.
}

// Order represents a customer order and its current items.
type Order struct {
	ID         string      `json:"id"`
	CustomerID string      `json:"customer_id"`
	PickerID   *string     `json:"picker_id"` // Null until picking starts.
	Status     OrderStatus `json:"status"`
	Total      int64       `json:"total_cents"`
	ExpiresAt  time.Time   `json:"expires_at"`
	CreatedAt  time.Time   `json:"created_at"`
	UpdatedAt  time.Time   `json:"updated_at"`
	Items      []OrderItem `json:"items"`
}

// NormalizeCart validates the cart, combines duplicate product lines, and sorts them by product ID.
func NormalizeCart(lines []OrderLineInput) ([]OrderLineInput, error) {
	if len(lines) == 0 || len(lines) > MaxCartLines {
		return nil, fmt.Errorf("%w: cart needs 1-%d lines, got %d", ErrBadRequest, MaxCartLines, len(lines))
	}

	merged := make(map[string]int, len(lines))
	for i, line := range lines {
		id := strings.TrimSpace(line.ProductID)
		if id == "" {
			return nil, fmt.Errorf("%w: line %d has an empty product_id", ErrBadRequest, i)
		}
		if line.Qty <= 0 || line.Qty > MaxLineQty {
			return nil, fmt.Errorf("%w: line %d qty must be 1-%d, got %d", ErrBadRequest, i, MaxLineQty, line.Qty)
		}
		newQty := merged[id] + line.Qty
		if newQty > MaxLineQty {
			return nil, fmt.Errorf("%w: product %q exceeds %d units in total", ErrBadRequest, id, MaxLineQty)
		}
		merged[id] = newQty
	}

	out := make([]OrderLineInput, 0, len(merged))
	for id, qty := range merged {
		out = append(out, OrderLineInput{ProductID: id, Qty: qty})
	}

	slices.SortFunc(out, func(a, b OrderLineInput) int {
		return cmp.Compare(a.ProductID, b.ProductID)
	})
	return out, nil
}

// zoneRank defines the picking order for storage zones, with frozen items picked last.
func zoneRank(zone string) int {
	switch zone {
	case "DRY":
		return 1
	case "PRODUCE":
		return 2
	case "CHILLED":
		return 3
	case "FROZEN":
		return 4
	default:
		return 99
	}
}

// SortOrderItems sorts items by storage zone, aisle, and finally item ID.
func SortOrderItems(items []OrderItem) {
	slices.SortFunc(items, func(a, b OrderItem) int {
		if c := cmp.Compare(zoneRank(a.Zone), zoneRank(b.Zone)); c != 0 {
			return c
		}
		if c := cmp.Compare(a.Aisle, b.Aisle); c != 0 {
			return c
		}
		return cmp.Compare(a.ID, b.ID)
	})
}

// RecalculateTotal calculates the order total, excluding missing items.
func RecalculateTotal(items []OrderItem) int64 {
	var total int64
	for _, item := range items {
		if item.Status != ItemMissing {
			total += int64(item.Qty) * item.Price
		}
	}
	return total
}
