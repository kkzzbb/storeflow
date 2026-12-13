package app

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"strings"
	"time"
)

type orderActionPayload struct {
	Action  string `json:"action"`
	OrderID string `json:"order_id"`
}

type pickItemPayload struct {
	Action  string `json:"action"`
	OrderID string `json:"order_id"`
	ItemID  string `json:"item_id"`
}

type MarkItemMissingInput struct {
	Version *int `json:"version"`
}

type markMissingPayload struct {
	Action 	string `json:"action"`
	OrderID string `json:"order_id"`
	ItemID 	string `json:"item_id"`
	Version int 	 `json:"version"`
}

// StartPicking transitions an unexpired CREATED order into PICKING using a Compare-And-Swap (CAS) guard.
func (s *Service) StartPicking(ctx context.Context, actionID, actorRole, orderID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return Order{}, fmt.Errorf("%w: order_id is required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actorRole,
		orderActionPayload{Action: "START_PICKING", OrderID: orderID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			res, err := tx.ExecContext(
				ctx,
				`UPDATE orders
				SET status = 'PICKING', updated_at = now()
				WHERE id = $1
					AND status = 'CREATED'
					AND expires_at > now()`,
				orderID,
			)
			if err != nil {
				return Order{}, fmt.Errorf("start picking update %s: %w", orderID, err)
			}

			affected, err := res.RowsAffected()
			if err != nil {
				return Order{}, fmt.Errorf("start picking rows affected %s: %w", orderID, err)
			}

			if affected == 0 {
				var status string
				var expiresAt time.Time
				err := tx.QueryRowContext(
					ctx,
					`SELECT status, expires_at FROM orders WHERE id = $1`,
					orderID,
				).Scan(&status, &expiresAt)
				if errors.Is(err, sql.ErrNoRows) {
					return Order{}, fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
				}
				if err != nil {
					return Order{}, fmt.Errorf("inspect order %s: %w", orderID, err)
				}
				if status == "CREATED" && !expiresAt.After(time.Now()) {
					return Order{}, fmt.Errorf("%w: order %q has expired", ErrConflict, orderID)
				}
				return Order{}, fmt.Errorf("%w: cannot start picking order in status %s", ErrConflict, status)
			}

			return getOrderTx(ctx, tx, orderID)
		},
	)
}

// PickItem marks a PENDING order item as PICKED and consumes reserved shelf stock.
func (s *Service) PickItem(ctx context.Context, actionID, actorRole, orderID, itemID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	itemID = strings.TrimSpace(itemID)
	if orderID == "" || itemID == "" {
		return Order{}, fmt.Errorf("%w: order_id and item_id are required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actorRole,
		pickItemPayload{Action: "PICK_ITEM", OrderID: orderID, ItemID: itemID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			var orderStatus string
			err := tx.QueryRowContext(
				ctx,
				`SELECT status FROM orders WHERE id = $1 FOR UPDATE`,
				orderID,
			).Scan(&orderStatus)
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
			}
			if err != nil {
				return Order{}, fmt.Errorf("lock order %s: %w", orderID, err)
			}
			if orderStatus != "PICKING" {
				return Order{}, fmt.Errorf("%w: cannot pick items while order status is %s", ErrConflict, orderStatus)
			}

			var productID string
			var qty int
			var itemStatus string
			err = tx.QueryRowContext(
				ctx,
				`SELECT product_id, qty, status
				FROM order_items
				WHERE id = $1 AND order_id = $2
				FOR UPDATE`,
				itemID,
				orderID,
			).Scan(&productID, &qty, &itemStatus)
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, fmt.Errorf("%w: item %q not found in order %q", ErrNotFound, itemID, orderID)
			}
			if err != nil {
				return Order{}, fmt.Errorf("lock item %s: %w", itemID, err)
			}
			if itemStatus != "PENDING" {
				return Order{}, fmt.Errorf("%w: item %q is already in status %s", ErrConflict, itemID, itemStatus)
			}

			stockRes, err := tx.ExecContext(
				ctx,
				`UPDATE products
				SET total = total - $1,
					reserved = reserved - $1
				WHERE id = $2
					AND total >= $1
					AND reserved >= $1`,
				qty,
				productID,
			)
			if err != nil {
				return Order{}, fmt.Errorf("consume stock for %s: %w", productID, err)
			}
			stockRow, err := stockRes.RowsAffected()
			if err != nil {
				return Order{}, fmt.Errorf("consume stock rows affected: %w", err)
			}
			if stockRow != 1 {
				return Order{}, fmt.Errorf("%w: insufficient stock or reservation for product %q", ErrConflict, productID)
			}

			if _, err := tx.ExecContext(
				ctx,
				`UPDATE order_items SET status = 'PICKED', version = version + 1, picked_at = now() WHERE id = $1`,
				itemID,
			); err != nil {
				return Order{}, fmt.Errorf("mark item %s picked: %w", itemID, err)
			}

			if _, err := tx.ExecContext(
				ctx,
				`UPDATE orders SET updated_at = now() WHERE id = $1`,
				orderID,
			); err != nil {
				return Order{}, fmt.Errorf("touch order %s updated_at: %w", orderID, err)
			}

			return getOrderTx(ctx, tx, orderID)
		},
	)
}

// CompletePicking transitions a PICKING order to PICKED once zero items remain PENDING.
func (s *Service) CompletePicking(ctx context.Context, actionID, actorRole, orderID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return Order{}, fmt.Errorf("%w: order_id is required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actorRole,
		orderActionPayload{Action: "COMPLETE_PICKING", OrderID: orderID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			var orderStatus string
			err := tx.QueryRowContext(
				ctx,
				`SELECT status FROM orders WHERE id = $1 FOR UPDATE`,
				orderID,
			).Scan(&orderStatus)
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
			}
			if err != nil {
				return Order{}, fmt.Errorf("lock order %s: %w", orderID, err)
			}
			if orderStatus != "PICKING" {
				return Order{}, fmt.Errorf("%w: cannot complete picking order in status %s", ErrConflict, orderStatus)
			}

			var pendingCount int
			if err := tx.QueryRowContext(
				ctx,
				`SELECT COUNT(*) FROM order_items WHERE order_id = $1 AND status = 'PENDING'`,
				orderID,
			).Scan(&pendingCount); err != nil {
				return Order{}, fmt.Errorf("count pending items for %s: %w", orderID, err)
			}
			if pendingCount > 0 {
				return Order{}, fmt.Errorf("%w: cannot complete picking with %d pending item(s)", ErrConflict, pendingCount)
			}

			if _, err := tx.ExecContext(
				ctx,
				`UPDATE orders SET status = 'READY', updated_at = now() WHERE id = $1`,
				orderID,
			); err != nil {
				return Order{}, fmt.Errorf("complete picking udpate %s: %w", orderID, err)
			}

			return getOrderTx(ctx, tx, orderID)
		},
	)
}

func getOrderTx(ctx context.Context, tx *sql.Tx, orderID string) (Order, error) {
	var o Order
	err := tx.QueryRowContext(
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
		return Order{}, fmt.Errorf("get order tx %s: %w", orderID, err)
	}

	rows, err := tx.QueryContext(
		ctx,
		`SELECT oi.id, oi.order_id, oi.original_product_id, oi.product_id, p.name,
			p.zone, p.aisle, oi.qty, oi.price_cents, oi.status, oi.version
		FROM order_items oi
		JOIN products p ON p.id = oi.product_id
		WHERE oi.order_id = $1`,
		orderID,
	)
	if err != nil {
		return Order{}, fmt.Errorf("list order items tx %s: %w", orderID, err)
	}
	defer rows.Close()

	items := make([]OrderItem, 0)
	for rows.Next() {
		var it OrderItem
		if err := rows.Scan(
			&it.ID, &it.OrderID, &it.OriginalID, &it.ProductID, &it.ProductName,
			&it.Zone, &it.Aisle, &it.Qty, &it.Price, &it.Status, &it.Version, 
		); err != nil {
			return Order{}, fmt.Errorf("scan order item tx: %w", err)
		}
		items = append(items, it)
	}
	if err := rows.Err(); err != nil {
		return Order{}, fmt.Errorf("iterate order items tx: %w", err)
	}

	SortOrderItems(items)
	o.Items = items
	return o, nil
}

// MarkItemMissing marks a PENDIGN item as MISSING, releases its reservation, and recalculates the order total.
func (s *Service) MarkItemMissing(ctx context.Context, actionID, actorRole, orderID, itemID string, in MarkItemMissingInput) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	itemID = strings.TrimSpace(itemID)
	if orderID == "" || itemID == "" {
		return Order{}, fmt.Errorf("%w: order_id and item_id are required", ErrBadRequest)
	}
	if in.Version == nil || *in.Version < 0 {
		return Order{}, fmt.Errorf("%w: non-negative version is required", ErrBadRequest)
	}
	expectedVersion := *in.Version

	return Execute[Order](
		ctx,
		s,
		actionID,
		actorRole,
		markMissingPayload{
			Action:	"MARK_ITEM_MISSING",
			OrderID: orderID,
			ItemID: itemID,
			Version: expectedVersion,
		},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			var orderStatus OrderStatus
			err := tx.QueryRowContext(
				ctx,
				`SELECT status FROM orders WHERE id = $1 FOR UPDATE`,
				orderID,
			).Scan(&orderStatus)
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
			}
			if err != nil {
				return Order{}, fmt.Errorf("lock order %s: %w", orderID, err)
			}
			if orderStatus != OrderPicking {
				return Order{}, fmt.Errorf("%w: cannot mark item missing while order stauts is %s", ErrConflict, orderStatus)
			}

			var productID string
			var qty int
			var itemStatus ItemStatus
			var currentVersion int
			err = tx.QueryRowContext(
				ctx,
				`SELECT product_id, qty, status, version
				FROM order_items
				WHERE id = $1 AND order_id = $2
				FOR UPDATE`,
				itemID,
				orderID,
			).Scan(&productID, &qty, &itemStatus, &currentVersion)
			if errors.Is(err, sql.ErrNoRows) {
				return Order{}, fmt.Errorf("%w: item %q not found in order %q", ErrNotFound, itemID, orderID)
			}
			if err != nil {
				return Order{}, fmt.Errorf("lock item %s: %w", itemID, err)
			}
			if currentVersion != expectedVersion {
				return Order{}, fmt.Errorf("%w: version mismatch for item %q (got %d, current %d)", ErrConflict, itemID, expectedVersion, currentVersion)
			}
			if itemStatus != ItemPending {
				return Order{}, fmt.Errorf("%w: cannot mark item %q missing from status %s", ErrConflict, itemID, itemStatus)
			}

			res, err := tx.ExecContext(
				ctx,
				`UPDATE products
				SET reserved = reserved - $1
				WHERE id = $2 AND reserved >= $1`,
				qty,
				productID,
			)
			if err != nil {
				return Order{}, fmt.Errorf("release reservation for %s: %w", productID, err)
			}
			if rows, err := res.RowsAffected(); err != nil || rows != 1 {
				return Order{}, fmt.Errorf("%w: failed to release reservation for %q", ErrConflict, productID) 
			}

			if _, err := tx.ExecContext(
				ctx,
				`UPDATE order_items
				SET status = 'MISSING', version = version  + 1
				WHERE id = $1`,
				itemID,
			); err != nil {
				return Order{}, fmt.Errorf("mark item %s missing: %w", itemID, err)
			}

			return recalculateAndGetOrderTx(ctx, tx, orderID)
		},
	)
}

func recalculateAndGetOrderTx(ctx context.Context, tx *sql.Tx, orderID string) (Order, error) {
	o, err := getOrderTx(ctx, tx, orderID)
	if err != nil {
		return Order{}, err
	}
	newTotal := RecalculateTotal(o.Items)
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE orders SET total_cents = $1, updated_at = now() WHERE id = $2`,
		newTotal,
		orderID,
	); err != nil {
		return Order{}, fmt.Errorf("update recalculated total for %s: %w", orderID, err)
	}
	return getOrderTx(ctx, tx, orderID)
}