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
func (s *Service) StartPicking(ctx context.Context, actionID string, actor Actor, orderID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return Order{}, fmt.Errorf("%w: order_id is required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actor,
		orderActionPayload{Action: "START_PICKING", OrderID: orderID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			res, err := tx.ExecContext(
				ctx,
				`UPDATE orders
				SET status = 'PICKING', picker_id = $2, updated_at = now()
				WHERE id = $1
					AND status = 'CREATED'
					AND expires_at > now()`,
				orderID,
				actor.ID,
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

			return getOrder(ctx, tx, orderID)
		},
	)
}

// PickItem marks a PENDING order item as PICKED and consumes reserved shelf stock.
func (s *Service) PickItem(ctx context.Context, actionID string, actor Actor, orderID, itemID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	itemID = strings.TrimSpace(itemID)
	if orderID == "" || itemID == "" {
		return Order{}, fmt.Errorf("%w: order_id and item_id are required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actor,
		pickItemPayload{Action: "PICK_ITEM", OrderID: orderID, ItemID: itemID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			if err := lockOrderForPicking(ctx, tx, actor, orderID); err != nil {
				return Order{}, err
			}

			var productID string
			var qty int
			var itemStatus string
			err := tx.QueryRowContext(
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

			return getOrder(ctx, tx, orderID)
		},
	)
}

// CompletePicking transitions a PICKING order to PICKED once zero items remain PENDING.
func (s *Service) CompletePicking(ctx context.Context, actionID string, actor Actor, orderID string) (Order, error) {
	orderID = strings.TrimSpace(orderID)
	if orderID == "" {
		return Order{}, fmt.Errorf("%w: order_id is required", ErrBadRequest)
	}

	return Execute[Order](
		ctx,
		s,
		actionID,
		actor,
		orderActionPayload{Action: "COMPLETE_PICKING", OrderID: orderID},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			if err := lockOrderForPicking(ctx, tx, actor, orderID); err != nil {
				return Order{}, err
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

			return getOrder(ctx, tx, orderID)
		},
	)
}

// lockOrderForPicking locks a PICKING order and checks that actor may work on it.
// Pickers may only work on orders they started; managers may take over any order.
func lockOrderForPicking(ctx context.Context, tx *sql.Tx, actor Actor, orderID string) error {
	var status OrderStatus
	var pickerID sql.NullString
	err := tx.QueryRowContext(
		ctx,
		`SELECT status, picker_id FROM orders WHERE id = $1 FOR UPDATE`,
		orderID,
	).Scan(&status, &pickerID)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Errorf("%w: order %q not found", ErrNotFound, orderID)
	}
	if err != nil {
		return fmt.Errorf("lock order %s: %w", orderID, err)
	}
	if status != OrderPicking {
		return fmt.Errorf("%w: order %q must be PICKING, but is %s", ErrConflict, orderID, status)
	}
	if actor.Role != RoleManager && pickerID.String != actor.ID {
		return fmt.Errorf("%w: order %q is assigned to another picker", ErrForbidden, orderID)
	}
	return nil
}

// MarkItemMissing marks a PENDIGN item as MISSING, releases its reservation, and recalculates the order total.
func (s *Service) MarkItemMissing(ctx context.Context, actionID string, actor Actor, orderID, itemID string, in MarkItemMissingInput) (Order, error) {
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
		actor,
		markMissingPayload{
			Action:	"MARK_ITEM_MISSING",
			OrderID: orderID,
			ItemID: itemID,
			Version: expectedVersion,
		},
		func(ctx context.Context, tx *sql.Tx) (Order, error) {
			if err := lockOrderForPicking(ctx, tx, actor, orderID); err != nil {
				return Order{}, err
			}

			var productID string
			var qty int
			var itemStatus ItemStatus
			var currentVersion int
			err := tx.QueryRowContext(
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
	o, err := getOrder(ctx, tx, orderID)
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
	return getOrder(ctx, tx, orderID)
}