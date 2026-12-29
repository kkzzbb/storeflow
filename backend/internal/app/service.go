package app

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/jackc/pgx/v5/pgconn"
)

// Service coordinates transactional business operations against PostgreSQL
type Service struct {
	DB *sql.DB
}

func NewService(db *sql.DB) *Service {
	return &Service{DB: db}
}

// Execute runs fn inside a single database transaction with idempotency backed by the actions table.
// Keys belong to the actor, so two users can send the same key without affecting each other.
func Execute[T any](
	ctx context.Context,
	s *Service,
	actionID string,
	actor Actor,
	req any,
	fn func(ctx context.Context, tx *sql.Tx) (T, error),
) (T, error) {
	var zero T

	actionID = strings.TrimSpace(actionID)
	if actionID == "" {
		return zero, fmt.Errorf("%w: action_id is required", ErrBadRequest)
	}

	reqJSON, err := json.Marshal(req)
	if err != nil {
		return zero, fmt.Errorf("marshal request: %w", err)
	}
	fingerprint := hashBytes(reqJSON)

	tx, err := s.DB.BeginTx(ctx, nil)
	if err != nil {
		return zero, fmt.Errorf("begin tx: %w", err)
	}
	defer tx.Rollback()

	// Lock the key before checking it, so a concurrent retry waits here and then finds the saved result.
	if _, err := tx.ExecContext(
		ctx,
		`SELECT pg_advisory_xact_lock(hashtextextended($1, 0))`,
		actor.ID+":"+actionID,
	); err != nil {
		return zero, fmt.Errorf("lock action %s: %w", actionID, err)
	}

	savedRes, found, err := checkAction(ctx, tx, actor.ID, actionID, fingerprint)
	if err != nil {
		return zero, err
	}
	if found {
		var out T
		if err := json.Unmarshal(savedRes, &out); err != nil {
			return zero, fmt.Errorf("unmarshal saved action result: %w", err)
		}
		return out, nil
	}

	res, err := fn(ctx, tx)
	if err != nil {
		return zero, err
	}

	resJSON, err := json.Marshal(res)
	if err != nil {
		return zero, fmt.Errorf("marshal result: %w", err)
	}

	_, err = tx.ExecContext(
		ctx,
		`INSERT INTO actions (actor_id, id, role, fingerprint, request, result)
		VALUES ($1, $2, $3, $4, $5, $6)`,
		actor.ID, actionID, actor.Role, fingerprint, reqJSON, resJSON,
	)
	if err != nil {
		if isUniqueViolation(err) {
			_ = tx.Rollback()
			return loadComittedAction[T](ctx, s.DB, actor.ID, actionID, fingerprint)
		}
		return zero, fmt.Errorf("insert action: %w", err)
	}

	if err := tx.Commit(); err != nil {
		return zero, fmt.Errorf("commit tx: %w", err)
	}

	return res, nil
}

func checkAction(ctx context.Context, tx *sql.Tx, actorID, actionID, fingerprint string) ([]byte, bool, error) {
	var savedFingerprint string
	var savedResult []byte

	err := tx.QueryRowContext(
		ctx,
		`SELECT fingerprint, result FROM actions WHERE actor_id = $1 AND id = $2`,
		actorID, actionID,
	).Scan(&savedFingerprint, &savedResult)

	if errors.Is(err, sql.ErrNoRows) {
		return nil, false, nil
	}
	if err != nil {
		return nil, false, fmt.Errorf("query action: %w", err)
	}
	if savedFingerprint != fingerprint {
		return nil, false, fmt.Errorf("%w: action_id %q reused with different payload", ErrConflict, actionID)
	}
	return savedResult, true, nil
}

func loadComittedAction[T any](ctx context.Context, db *sql.DB, actorID, actionID, fingerprint string) (T, error) {
	var zero T
	var savedFingerprint string
	var savedResult []byte

	err := db.QueryRowContext(
		ctx,
		`SELECT fingerprint, result FROM actions WHERE actor_id = $1 AND id = $2`,
		actorID, actionID,
	).Scan(&savedFingerprint, &savedResult)
	if err != nil {
		return zero, fmt.Errorf("reload committed action %s: %w", actionID, err)
	}
	if savedFingerprint != fingerprint {
		return zero, fmt.Errorf("%w: action_id %q reused with different payload", ErrConflict, actionID)
	}

	var out T
	if err := json.Unmarshal(savedResult, &out); err != nil {
		return zero, fmt.Errorf("unmarshal saved action result: %w", err)
	}
	return out, nil
}

func hashBytes(b []byte) string {
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:])
}

func isUniqueViolation(err error) bool {
	var pgErr *pgconn.PgError
	return errors.As(err, &pgErr) && pgErr.Code == "23505"
}

func newID(prefix string) (string, error) {
	b := make([]byte, 8)
	if _, err := rand.Read(b); err != nil {
		return "", fmt.Errorf("generate id: %w", err)
	}
	return prefix + "_" + hex.EncodeToString(b), nil
}
