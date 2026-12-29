package httpapi

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"time"

	"storeflow/backend/internal/app"
)

const maxBodyBytes = 1 << 20

type actorCtxKey struct{}

type Server struct {
	svc    *app.Service
	db     *sql.DB
	tokens map[string]app.Actor
}

// NewHandler wires all HTTP routes, auth checks, and health probes.
func NewHandler(svc *app.Service, db *sql.DB, tokens map[string]app.Actor) http.Handler {
	s := &Server{
		svc:    svc,
		db:     db,
		tokens: tokens,
	}

	mux := http.NewServeMux()

	mux.HandleFunc("GET /healthz", s.handleHealthz)
	mux.HandleFunc("GET /readyz", s.handleReadyz)

	mux.HandleFunc("GET /products", s.requireRole(s.handleListProducts, app.RoleCustomer, app.RolePicker, app.RoleManager))
	mux.HandleFunc("POST /orders", s.requireRole(s.handleCreateOrder, app.RoleCustomer))
	mux.HandleFunc("GET /orders/{id}", s.requireRole(s.handleGetOrder, app.RoleCustomer, app.RolePicker, app.RoleManager))

	mux.HandleFunc("POST /orders/{id}/start-picking", s.requireRole(s.handleStartPicking, app.RolePicker, app.RoleManager))
	mux.HandleFunc("POST /orders/{id}/items/{itemId}/pick", s.requireRole(s.handlePickItem, app.RolePicker, app.RoleManager))
	mux.HandleFunc("POST /orders/{id}/complete-picking", s.requireRole(s.handleCompletePicking, app.RolePicker, app.RoleManager))
	mux.HandleFunc("POST /orders/{id}/items/{itemId}/missing", s.requireRole(s.handleMarkItemMissing, app.RolePicker, app.RoleManager))
	return mux
}

func (s *Server) handleHealthz(w http.ResponseWriter, r *http.Request) {
	writeJSON(w, http.StatusOK, map[string]string{"status": "ok"})
}

func (s *Server) handleReadyz(w http.ResponseWriter, r *http.Request) {
	ctx, cancel := context.WithTimeout(r.Context(), 2*time.Second)
	defer cancel()

	if err := s.db.PingContext(ctx); err != nil {
		writeJSON(w, http.StatusServiceUnavailable, map[string]string{"status": "unavailable"})
		return
	}
	writeJSON(w, http.StatusOK, map[string]string{"status": "ready"})
}

func (s *Server) handleListProducts(w http.ResponseWriter, r *http.Request) {
	products, err := s.svc.ListProducts(r.Context())
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{"products": products})
}

func (s *Server) handleCreateOrder(w http.ResponseWriter, r *http.Request) {
	actionID := strings.TrimSpace(r.Header.Get("Idempotency-key"))
	if actionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "Idempotency-Key header is required",
		})
		return
	}

	var in app.CreateOrderInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}

	actor := actorFromContext(r.Context())
	order, err := s.svc.CreateOrder(r.Context(), actionID, actor, in)
	if err != nil {
		writeError(w, err)
		return
	}

	writeJSON(w, http.StatusCreated, order)
}

func (s *Server) handleGetOrder(w http.ResponseWriter, r *http.Request) {
	orderID := r.PathValue("id")
	order, err := s.svc.GetOrder(r.Context(), actorFromContext(r.Context()), orderID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

func (s *Server) handleStartPicking(w http.ResponseWriter, r *http.Request) {
	actionID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if actionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "Idempotency-Key header is required",
		})
		return
	}

	orderID := r.PathValue("id")
	actor := actorFromContext(r.Context())
	order, err := s.svc.StartPicking(r.Context(), actionID, actor, orderID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

func (s *Server) handlePickItem(w http.ResponseWriter, r *http.Request) {
	actionID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if actionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "Idempotency-Key header is required",
		})
		return
	}

	orderID := r.PathValue("id")
	itemID := r.PathValue("itemId")
	actor := actorFromContext(r.Context())
	order, err := s.svc.PickItem(r.Context(), actionID, actor, orderID, itemID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

func (s *Server) handleCompletePicking(w http.ResponseWriter, r *http.Request) {
	actionID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if actionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{
			"error": "Idempotency-Key header is required",
		})
		return
	}

	orderID := r.PathValue("id")
	actor := actorFromContext(r.Context())
	order, err := s.svc.CompletePicking(r.Context(), actionID, actor, orderID)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

func (s *Server) handleMarkItemMissing(w http.ResponseWriter, r *http.Request) {
	actionID := strings.TrimSpace(r.Header.Get("Idempotency-Key"))
	if actionID == "" {
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": "Idempotency-Key header is required"})
		return
	}

	var in app.MarkItemMissingInput
	if err := decodeJSON(w, r, &in); err != nil {
		writeDecodeError(w, err)
		return
	}

	order, err := s.svc.MarkItemMissing(
		r.Context(),
		actionID,
		actorFromContext(r.Context()),
		r.PathValue("id"),
		r.PathValue("itemId"),
		in,
	)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, order)
}

// requireRole enforces Bearer token authentication and role authorization.
func (s *Server) requireRole(next http.HandlerFunc, allowed ...app.Role) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		auth := r.Header.Get("Authorization")
		token, ok := strings.CutPrefix(auth, "Bearer ")
		if !ok || token == "" {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "missing or invalid authorization header"})
			return
		}

		actor, valid := s.tokens[token]
		if !valid {
			writeJSON(w, http.StatusUnauthorized, map[string]string{"error": "invalid token"})
			return
		}

		if !slices.Contains(allowed, actor.Role) {
			writeJSON(w, http.StatusForbidden, map[string]string{"error": "forbidden for role " + string(actor.Role)})
			return
		}

		ctx := context.WithValue(r.Context(), actorCtxKey{}, actor)
		next(w, r.WithContext(ctx))
	}
}

func actorFromContext(ctx context.Context) app.Actor {
	actor, _ := ctx.Value(actorCtxKey{}).(app.Actor)
	return actor
}

func decodeJSON(w http.ResponseWriter, r *http.Request, dst any) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxBodyBytes)

	dec := json.NewDecoder(r.Body)
	dec.DisallowUnknownFields()

	if err := dec.Decode(dst); err != nil {
		return err
	}

	if err := dec.Decode(&struct{}{}); !errors.Is(err, io.EOF) {
		return errors.New("request body must contain a single JSON object")
	}
	return nil
}

func writeDecodeError(w http.ResponseWriter, err error) {
	var maxBytesErr *http.MaxBytesError
	if errors.As(err, &maxBytesErr) {
		writeJSON(w, http.StatusRequestEntityTooLarge, map[string]string{"error": "request body too large"})
		return
	}
	writeJSON(w, http.StatusBadRequest, map[string]string{"error": "invalid JSON: " + err.Error()})
}

func writeError(w http.ResponseWriter, err error) {
	switch {
	case errors.Is(err, app.ErrBadRequest):
		writeJSON(w, http.StatusBadRequest, map[string]string{"error": err.Error()})
	case errors.Is(err, app.ErrForbidden):
		writeJSON(w, http.StatusForbidden, map[string]string{"error": err.Error()})
	case errors.Is(err, app.ErrNotFound):
		writeJSON(w, http.StatusNotFound, map[string]string{"error": err.Error()})
	case errors.Is(err, app.ErrConflict):
		writeJSON(w, http.StatusConflict, map[string]string{"error": err.Error()})
	default:
		slog.Error("internal server error", "err", err)
		writeJSON(w, http.StatusInternalServerError, map[string]string{"error": "internal server error"})
	}
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	if err := json.NewEncoder(w).Encode(payload); err != nil {
		slog.Error("encode json response", "err", err)
	}
}
