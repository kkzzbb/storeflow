package httpapi

import (
	"encoding/json"
	"net/http"
	"testing"

	"storeflow/backend/internal/app"
)

func TestHTTPOwnership(t *testing.T) {
	ts := setupTestServer(t)

	resp := doReq(t, http.MethodPost, ts.URL+"/orders", "cust-tok", "own-ord", `{"lines":[{"product_id":"milk","qty":1}]}`)
	defer resp.Body.Close()
	var order app.Order
	if err := json.NewDecoder(resp.Body).Decode(&order); err != nil {
		t.Fatalf("decode order: %v", err)
	}
	orderURL := ts.URL + "/orders/" + order.ID

	steps := []struct {
		name, method, url, token, key string
		want                          int
	}{
		{"owner reads order", http.MethodGet, orderURL, "cust-tok", "", http.StatusOK},
		{"another customer reads order", http.MethodGet, orderURL, "cust2-tok", "", http.StatusNotFound},
		{"picker reads order", http.MethodGet, orderURL, "pick-tok", "", http.StatusOK},
		{"manager reads order", http.MethodGet, orderURL, "magr-tok", "", http.StatusOK},
		{"picker starts picking", http.MethodPost, orderURL + "/start-picking", "pick-tok", "own-start", http.StatusOK},
		{"another picker picks item", http.MethodPost, orderURL + "/items/" + order.Items[0].ID + "/pick", "pick2-tok", "own-pick", http.StatusForbidden},
		{"manager picks item", http.MethodPost, orderURL + "/items/" + order.Items[0].ID + "/pick", "magr-tok", "own-pick", http.StatusOK},
	}
	for _, step := range steps {
		resp := doReq(t, step.method, step.url, step.token, step.key, "")
		resp.Body.Close()
		if resp.StatusCode != step.want {
			t.Fatalf("%s = %d, want %d", step.name, resp.StatusCode, step.want)
		}
	}
}
