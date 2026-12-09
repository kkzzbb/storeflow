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
