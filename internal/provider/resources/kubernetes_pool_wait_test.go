package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"terraform-provider-prodata/internal/client"
)

// Newer panels report a failed pool and a pool being removed: the wait ends on them at once.
func TestWaitForPoolReady_EndsOnTerminalStatuses(t *testing.T) {
	for _, status := range []string{"FAIL", "DELETING", "DELETED"} {
		t.Run(status, func(t *testing.T) {
			srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.URL.Path != "/panel-main/api/kubernetes/getK8SNodePool/77" {
					t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
					http.NotFound(w, r)
					return
				}
				w.Header().Set("Content-Type", "application/json")
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": map[string]any{
					"id": 77, "poolName": "workers", "nodeCount": 2, "cpu": 2, "ram": 4, "ssd": 20,
					"status": map[string]any{"name": status}, "clusterId": 313, "autoscaleEnabled": false,
				}})
			}))
			t.Cleanup(srv.Close)
			c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
			if err != nil {
				t.Fatalf("client.New: %v", err)
			}
			pool, err := (&K8sNodePoolResource{c: c}).waitForPoolReady(context.Background(), 77, nil, nil)
			if err == nil || pool == nil || !strings.Contains(err.Error(), status) {
				t.Fatalf("want an error naming %s, got pool=%v err=%v", status, pool, err)
			}
		})
	}
}
