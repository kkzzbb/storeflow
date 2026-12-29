package app

import (
	"context"
	"database/sql"
	"fmt"
	"time"
)

const OrderExpiryWindow = 15 * time.Minute

type CreateOrderInput struct {
	Lines []OrderLineInput `json:"lines"`
}

type lockedProduct struct {
	ID         string
	Name       string
	Zone       string
	Aisle      int
	PriceCents int64
	Total      int
	Reserved   int
	Blocked    bool
}

// CreateOrder atomically validates stock, reserves inventory, and creates an order.
func (s *Service) CreateOrder(ctx context.Context, actionID string, actor Actor, in CreateOrderInput) (Order, error) {
	lines, err := NormalizeCart(in.Lines)
	if err != nil {
		return Order{}, err
	}

	// Pass normalized lines as the request payload so identical carts hash identically.
	normalizedReq := CreateOrderInput{Lines: lines}

	return Execute(ctx, s, actionID, actor, normalizedReq, func(ctx context.Context, tx *sql.Tx) (Order, error) {
		productIDs := make([]string, len(lines))
		for i, line := range lines {
			productIDs[i] = line.ProductID
		}

		// 1. Lock all requested products in deterministic sorted ID order to prevent deadlocks.
		rows, err := tx.QueryContext(
			ctx,
			`SELECT id, name, zone, aisle, price_cents, total, reserved, blocked
			 FROM products
			 WHERE id = ANY($1)
			 ORDER BY id
			 FOR UPDATE`,
			productIDs,
		)
		if err != nil {
			return Order{}, fmt.Errorf("lock products: %w", err)
		}
		defer rows.Close()

		products := make(map[string]lockedProduct, len(lines))
		for rows.Next() {
			var p lockedProduct
			if err := rows.Scan(
				&p.ID, &p.Name, &p.Zone, &p.Aisle, &p.PriceCents, &p.Total, &p.Reserved, &p.Blocked,
			); err != nil {
				return Order{}, fmt.Errorf("scan locked product: %w", err)
			}
			products[p.ID] = p
		}
		if err := rows.Err(); err != nil {
			return Order{}, fmt.Errorf("iterate locked products: %w", err)
		}

		// 2. Validate existence, blocked status, and avaialble inventory
		orderID, err := newID("ord")
		if err != nil {
			return Order{}, err
		}

		items := make([]OrderItem, 0, len(lines))
		for _, line := range lines {
			p, ok := products[line.ProductID]
			if !ok {
				return Order{}, fmt.Errorf("%w: product %q not found", ErrNotFound, line.ProductID)
			}
			if p.Blocked {
				return Order{}, fmt.Errorf("%w: product %q is blocked for sale", ErrConflict, p.ID)
			}
			available := p.Total - p.Reserved
			if line.Qty > available {
				return Order{}, fmt.Errorf("%w: product %q has %d available, requested %d", ErrConflict, p.ID, available, line.Qty)
			}

			itemID, err := newID("itm")
			if err != nil {
				return Order{}, err
			}

			items = append(items, OrderItem{
				ID:          itemID,
				OrderID:     orderID,
				ProductID:   p.ID,
				ProductName: p.Name,
				Qty:         line.Qty,
				Price:       p.PriceCents,
				Status:      ItemPending,
				Zone:        p.Zone,
				Aisle:       p.Aisle,
			})
		}

		// 3. Reserve inventory for each line.
		for _, item := range items {
			if _, err := tx.ExecContext(
				ctx,
				`UPDATE products SET reserved = reserved + $1 WHERE id = $2`,
				item.Qty, item.ProductID,
			); err != nil {
				return Order{}, fmt.Errorf("reserve product %s: %w", item.ProductID, err)
			}
		}

		// 4. Insert order items
		totalCents := RecalculateTotal(items)

		var expiresAt, createdAt, updatedAt time.Time
		if err := tx.QueryRowContext(
			ctx,
			`INSERT INTO orders (id, customer_id, status, total_cents, expires_at)
			VALUES ($1, $2, $3, $4, now() + make_interval(secs => $5))
			RETURNING expires_at, created_at, updated_at`,
			orderID, actor.ID, OrderCreated, totalCents, OrderExpiryWindow.Seconds(),
		).Scan(&expiresAt, &createdAt, &updatedAt); err != nil {
			return Order{}, fmt.Errorf("insert order: %w", err)
		}

		// 5. Insert each order_item row.
		for _, item := range items {
			if _, err := tx.ExecContext(
				ctx,
				`INSERT INTO order_items (id, order_id, product_id, qty, price_cents, status, version)
				VALUES ($1, $2, $3, $4, $5, $6, 0)`,
				item.ID, item.OrderID, item.ProductID, item.Qty, item.Price, item.Status,
			); err != nil {
				return Order{}, fmt.Errorf("insert order item %s: %w", item.ID, err)
			}
		}

		SortOrderItems(items)

		return Order{
			ID:         orderID,
			CustomerID: actor.ID,
			Status:     OrderCreated,
			Total:      totalCents,
			ExpiresAt:  expiresAt,
			CreatedAt:  createdAt,
			UpdatedAt:  updatedAt,
			Items:      items,
		}, nil
	})
}
