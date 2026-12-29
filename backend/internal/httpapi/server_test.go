package httpapi

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"testing"

	"storeflow/backend/internal/app"
	"storeflow/backend/internal/db"
)

func setupTestServer(t *testing.T) *httptest.Server {
	t.Helper()

	dsn := os.Getenv("DATABASE_URL")
	if dsn == "" {
		t.Skip("DATABASE_URL not set: skipping httpapi integration test")
	}

	ctx := context.Background()
	pool, err := db.Open(ctx, dsn)
	if err != nil {
		t.Fatalf("open db: %v", err)
	}
	t.Cleanup(func() { _ = pool.Close() })

	if _, err := pool.ExecContext(ctx, `DROP SCHEMA public CASCADE; CREATE SCHEMA public;`); err != nil {
		t.Fatalf("reset schema: %v", err)
	}
	if err := db.Migrate(ctx, pool, "../../migrations"); err != nil {
		t.Fatalf("migrate: %v", err)
	}

	tokens := map[string]app.Actor{
		"cust-tok":  {ID: "customer-1", Role: app.RoleCustomer},
		"cust2-tok": {ID: "customer-2", Role: app.RoleCustomer},
		"pick-tok":  {ID: "picker-1", Role: app.RolePicker},
		"pick2-tok": {ID: "picker-2", Role: app.RolePicker},
		"magr-tok":  {ID: "manager-1", Role: app.RoleManager},
	}

	ts := httptest.NewServer(NewHandler(app.NewService(pool), pool, tokens))
	t.Cleanup(ts.Close)
	return ts
}

func doReq(t *testing.T, method, url, token, idempotencyKey, body string) *http.Response {
	t.Helper()
	var buf *bytes.Buffer
	if body != "" {
		buf = bytes.NewBufferString(body)
	} else {
		buf = &bytes.Buffer{}
	}
	req, err := http.NewRequest(method, url, buf)
	if err != nil {
		t.Fatalf("new request: %v", err)
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if idempotencyKey != "" {
		req.Header.Set("Idempotency-Key", idempotencyKey)
	}
	if body != "" {
		req.Header.Set("Content-Type", "application/json")
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatalf("do request %s %s: %v", method, url, err)
	}
	return resp
}

func TestHTTPAuthAndValidation(t *testing.T) {
	ts := setupTestServer(t)

	resp := doReq(t, http.MethodGet, ts.URL+"/readyz", "", "", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("GET /readyz = %d, want 200", resp.StatusCode)
	}

	resp = doReq(t, http.MethodGet, ts.URL+"/products", "", "", "")
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("GET /products without auth = %d, want 401", resp.StatusCode)
	}

	resp = doReq(t, http.MethodPost, ts.URL+"/orders", "pick-tok", "k1", `{"lines":[{"product_id":"milk","qty":1}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST /orders as picker = %d, want 403", resp.StatusCode)
	}

	resp = doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "", `{"lines":[{"product_id":"milk","qty":1}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /orders without Idempotency-Key = %d, want 400", resp.StatusCode)
	}

	resp = doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "k2", `{"line":[{"product_id":"milk","qty":1}]}`)
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST /orders with unknown field = %d. watn 400", resp.StatusCode)
	}
}

func TestHTTPOrderLifecycle(t *testing.T) {
	ts := setupTestServer(t)

	body := `{"lines":[{"product_id":"milk","qty":2},{"product_id":"apple","qty":3}]}`
	resp := doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "order-key-1", body)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /orders = %d, want 201", resp.StatusCode)
	}

	var created app.Order
	if err := json.NewDecoder(resp.Body).Decode(&created); err != nil {
		t.Fatalf("decode created order: %v", err)
	}
	if created.ID == "" || len(created.Items) != 2 {
		t.Fatalf("unexpected created order: %+v", created)
	}

	conflictResp := doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "order-key-1", `{"lines":[{"product_id":"milk","qty":9}]}`)
	conflictResp.Body.Close()
	if conflictResp.StatusCode != http.StatusConflict {
		t.Fatalf("POST /orders conflict = %d, want 409", conflictResp.StatusCode)
	}

	getResp := doReq(t, http.MethodGet, ts.URL+"/orders/"+created.ID, "pick-tok", "", "")
	defer getResp.Body.Close()
	if getResp.StatusCode != http.StatusOK {
		t.Fatalf("GET /orders/%s = %d, want 200", created.ID, getResp.StatusCode)
	}

	notFoundResp := doReq(t, http.MethodGet, ts.URL+"/orders/ord_does_not_exist", "cust-tok", "", "")
	notFoundResp.Body.Close()
	if notFoundResp.StatusCode != http.StatusNotFound {
		t.Fatalf("GET unknown order = %d, want 404", notFoundResp.StatusCode)
	}
}
