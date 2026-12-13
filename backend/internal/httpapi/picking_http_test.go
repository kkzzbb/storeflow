package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"storeflow/backend/internal/app"
)

func TestHTTPPickingFlowAndRoleGuards(t *testing.T) {
	ts := setupTestServer(t)

	resp := doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "http-pick-ord-1", `{"lines":[{"product_id":"milk","qty":1}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /orders = %d, want 201", resp.StatusCode)
	}

	var order app.Order
	if err := json.NewDecoder(resp.Body).Decode(&order); err != nil {
		t.Fatalf("decode order: %v", err)
	}

	forbidResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/start-picking", "cust-tok", "http-start-forbid", "")
	forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST start-picking as customer = %d, want 403", forbidResp.StatusCode)
	}

	startResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/start-picking", "pick-tok", "http-start-1", "")
	startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("POST start-picking as picker = %d, want 200", startResp.StatusCode)
	}

	itemID := order.Items[0].ID
	pickResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/items/"+itemID+"/pick", "pick-tok", "http-item-1", "")
	pickResp.Body.Close()
	if pickResp.StatusCode != http.StatusOK {
		t.Fatalf("POST pick item = %d, want 200", pickResp.StatusCode)
	}

	comResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/complete-picking", "pick-tok", "http-comp-1", "")
	defer comResp.Body.Close()
	if comResp.StatusCode != http.StatusOK {
		t.Fatalf("POST complete-picking = %d, want 200", comResp.StatusCode)
	}

	var completed app.Order
	if err := json.NewDecoder(comResp.Body).Decode(&completed); err != nil {
		t.Fatalf("decode completed order: %v", err)
	}
	if completed.Status != "READY" {
		t.Fatalf("completed order status = %s, want PICKED", completed.Status)
	}
}

func TestHTTPMarkItemMissingGuardsAndFlow(t *testing.T) {
	ts := setupTestServer(t)

	resp := doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "hmiss-ord", `{"lines":[{"product_id":"milk","qty":2},{"product_id":"apple","qty":1}]}`)
	defer resp.Body.Close()
	if resp.StatusCode != http.StatusCreated {
		t.Fatalf("POST /orders = %d, want 201", resp.StatusCode)
	}
	var order app.Order
	if err := json.NewDecoder(resp.Body).Decode(&order); err != nil {
		t.Fatalf("decode order: %v", err)
	}

	startResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/start-picking", "pick-tok", "hmiss-start", "")
	startResp.Body.Close()
	if startResp.StatusCode != http.StatusOK {
		t.Fatalf("POST start-picking = %d, want 200", startResp.StatusCode)
	}

	var milkID string
	for _, it := range order.Items {
		if it.ProductID == "milk" {
			milkID = it.ID
		}
	}

	forbidResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/items/"+milkID+"/missing", "cust-tok", "hmiss-forbid", `{"version":0}`)
	forbidResp.Body.Close()
	if forbidResp.StatusCode != http.StatusForbidden {
		t.Fatalf("POST missing as customer = %d, want 403", forbidResp.StatusCode)
	}

	badResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/items/"+milkID+"/missing", "pick-tok", "hmiss-bad", `{}`)
	badResp.Body.Close()
	if badResp.StatusCode != http.StatusBadRequest {
		t.Fatalf("POST missing without version = %d, want 400", badResp.StatusCode)
	}

	staleResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/items/"+milkID+"/missing", "pick-tok", "hmiss-stale", `{"version":5}`)
	staleResp.Body.Close()
	if staleResp.StatusCode != http.StatusConflict {
		t.Fatalf("POST missing stale version = %d, want 409", staleResp.StatusCode)
	}	

	okResp := doReq(t, http.MethodPost, ts.URL+"/orders/"+order.ID+"/items/"+milkID+"/missing", "pick-tok", "hmiss-ok", `{"version":0}`)
	defer okResp.Body.Close()
	if okResp.StatusCode != http.StatusOK {
		t.Fatalf("POST missing valid = %d, want 200", okResp.StatusCode)
	}
	var updated app.Order
	if err := json.NewDecoder(okResp.Body).Decode(&updated); err != nil {
		t.Fatalf("decode updated order: %v", err)
	}
	if updated.Total != 300 {
		t.Fatalf("updated total = %d, want 300", updated.Total)
	}
}