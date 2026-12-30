package app

import (
	"context"
	"database/sql"
	"fmt"
	"log/slog"
	"time"
)

const (
	// ExpirySweepInterval is how often the server looks for expired orders.
	ExpirySweepInterval = time.Minute

	expiryBatchSize = 100

	// actionRetention is how long a saved response stays available for retries.
	actionRetention = 24 * time.Hour
)

// RunExpiryWorker releases expired orders and deletes old idempotency records immediately,
// and then on every interval until ctx is canceled.
func (s *Service) RunExpiryWorker(ctx context.Context, interval time.Duration, logger *slog.Logger) {
	ticker := time.NewTicker(interval)
	defer ticker.Stop()

	for {
		released, err := s.ReleaseExpiredOrders(ctx)
		if err != nil && ctx.Err() == nil {
			logger.Error("release expired orders", "err", err)
		}
		if released > 0 {
			logger.Info("released expired orders", "count", released)
		}

		if err := s.DeleteOldActions(ctx); err != nil && ctx.Err() == nil {
			logger.Error("delete old actions", "err", err)
		}

		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
	}
}

// DeleteOldActions deletes idempotency records older than actionRetention.
// A key sent again after that is treated as a new request.
func (s *Service) DeleteOldActions(ctx context.Context) error {
	if _, err := s.DB.ExecContext(
		ctx,
		`DELETE FROM actions WHERE created_at < now() - make_interval(secs => $1)`,
		actionRetention.Seconds(),
	); err != nil {
		return fmt.Errorf("delete old actions: %w", err)
	}
	return nil
}

// ReleaseExpiredOrders cancels every expired CREATED order and returns its reserved stock.
// It works in batches, so the returned count can be non-zero even when a later batch fails.
func (s *Service) ReleaseExpiredOrders(ctx context.Context) (int, error) {
	released := 0
	for {
		n, err := s.releaseExpiredBatch(ctx, expiryBatchSize)
		released += n
		if err != nil {
			return released, err
		}
		if n < expiryBatchSize {
			return released, nil
		}
	}
}

// releaseExpiredBatch cancels up to limit expired orders and releases their stock in one transaction.
func (s *Service) releaseExpiredBatch(ctx context.Context, limit int) (int, error) {
	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return 0, fmt.Errorf("begin expiry tx: %w", err)
	}
	defer tx.Rollback()

	// 1. Lock the expired orders. SKIP LOCKED leaves out orders another transaction is already changing.
	orderIDs, err := lockExpiredOrders(ctx, tx, limit)
	if err != nil {
		return 0, err
	}
	if len(orderIDs) == 0 {
		return 0, nil
	}

	// 2. Release stock in ascending product ID order, matching CreateOrder's lock order to prevent deadlocks.
	reservations, err := sumReservations(ctx, tx, orderIDs)
	if err != nil {
		return 0, err
	}
	for _, r := range reservations {
		if _, err := tx.ExecContext(
			ctx,
			`UPDATE products SET reserved = reserved - $1 WHERE id = $2`,
			r.Qty, r.ProductID,
		); err != nil {
			return 0, fmt.Errorf("release expired reservation for %s: %w", r.ProductID, err)
		}
	}

	// 3. Cancel the orders so their stock can never be released twice.
	if _, err := tx.ExecContext(
		ctx,
		`UPDATE orders SET status = $1, updated_at = now() WHERE id = ANY($2)`,
		OrderCancelled, orderIDs,
	); err != nil {
		return 0, fmt.Errorf("cancel expired orders: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return 0, fmt.Errorf("commit expiry tx: %w", err)
	}
	return len(orderIDs), nil
}

func lockExpiredOrders(ctx context.Context, tx *sql.Tx, limit int) ([]string, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT id
		FROM orders
		WHERE status = 'CREATED' AND expires_at <= now()
		ORDER BY expires_at
		LIMIT $1
		FOR UPDATE SKIP LOCKED`,
		limit,
	)
	if err != nil {
		return nil, fmt.Errorf("lock expired orders: %w", err)
	}
	defer rows.Close()

	var ids []string
	for rows.Next() {
		var id string
		if err := rows.Scan(&id); err != nil {
			return nil, fmt.Errorf("scan expired order: %w", err)
		}
		ids = append(ids, id)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired orders: %w", err)
	}
	return ids, nil
}

// sumReservations totals the reserved quantity per product across orders, sorted by product ID.
func sumReservations(ctx context.Context, tx *sql.Tx, orderIDs []string) ([]OrderLineInput, error) {
	rows, err := tx.QueryContext(
		ctx,
		`SELECT product_id, SUM(qty)
		FROM order_items
		WHERE order_id = ANY($1) AND status = 'PENDING'
		GROUP BY product_id
		ORDER BY product_id`,
		orderIDs,
	)
	if err != nil {
		return nil, fmt.Errorf("sum expired reservations: %w", err)
	}
	defer rows.Close()

	var out []OrderLineInput
	for rows.Next() {
		var r OrderLineInput
		if err := rows.Scan(&r.ProductID, &r.Qty); err != nil {
			return nil, fmt.Errorf("scan expired reservation: %w", err)
		}
		out = append(out, r)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate expired reservations: %w", err)
	}
	return out, nil
}
