package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
)

// ListProducts returns all products sorted deterministically by ID.
func (s *Service) ListProducts(ctx context.Context) ([]Product, error) {
	rows, err := s.DB.QueryContext(
		ctx,
		`SELECT id, name, zone, aisle, price_cents, total, reserved, blocked
		FROM products
		ORDER BY id`,
	)
	if err != nil {
		return nil, fmt.Errorf("list products: %w", err)
	}
	defer rows.Close()

	products := make([]Product, 0)
	for rows.Next() {
		var p Product
		if err := rows.Scan(
			&p.ID, &p.Name, &p.Zone, &p.Aisle, &p.Price, &p.Total, &p.Reserved, &p.Blocked,
		); err != nil {
			return nil, fmt.Errorf("scan product: %w", err)
		}
		p.Available = p.Total - p.Reserved
		products = append(products, p)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate products: %w", err)
	}

	return products, nil
}

// GetOrder fetches a single order and its pick list sorted items.
func (s *Service) GetOrder(ctx context.Context, orderID string) (Order, error) {
	var o Order
	err := s.DB.QueryRowContext(
		ctx,
		`SELECT id, status, total_cents, expires_at, created_at, updated_at
		FROM orders
		WHERE id = $1`,
		orderID,
	).Scan(&o.ID, &o.Status, &o.Total, &o.ExpiresAt, &o.CreatedAt, &o.UpdatedAt)
	
	if errors.Is(err, sql.ErrNoRows) {
		return Order{}, fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
	}
	if err != nil {
		return Order{}, fmt.Errorf("get order %s: %w", orderID, err)
	}

	rows, err := s.DB.QueryContext(
		ctx,
		`SELECT oi.id, oi.order_id, oi.original_product_id, oi.product_id, p.name,
			p.zone, p.aisle, oi.qty, oi.price_cents, oi.status, oi.version
		FROM order_items oi
		JOIN products p ON p.id = oi.product_id
		WHERE oi.order_id = $1`,
		orderID,
	)
	if err != nil {
		return Order{}, fmt.Errorf("list order items for %s: %w", orderID, err)
	}
	defer rows.Close()

	items := make([]OrderItem, 0)
	for rows.Next() {
		var it OrderItem
		if err := rows.Scan(
			&it.ID, &it.OrderID, &it.OriginalID, &it.ProductID, &it.ProductName,
			&it.Zone, &it.Aisle, &it.Qty, &it.Price, &it.Status, &it.Version,
		); err != nil {
			return Order{}, fmt.Errorf("scan order itme: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return Order{}, fmt.Errorf("iterate order items: %w", err)
	}

	SortOrderItems(items)
	o.Items = items
	return o, nil
}