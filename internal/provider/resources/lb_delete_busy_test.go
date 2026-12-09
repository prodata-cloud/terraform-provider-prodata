package resources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// A newer panel answers a delete with 503 while the load balancer's backends are being
// rebuilt (backend-selector fence); the delete must be sent again, not fail the destroy.
func TestLbDelete_RetriesWhileTheBackendsAreRebuilt(t *testing.T) {
	var mu sync.Mutex
	deletes := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/panel-main/api/loadbalancer/deleteLoadbalancer/9":
			deletes++
			if deletes == 1 {
				w.Header().Set("Retry-After", "1")
				w.Header().Set("X-Prodata-Retry-Safe", "lb-backend-selector-fence-v1")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":806,"message":"busy"}]}`))
				return
			}
			_, _ = w.Write([]byte(`{"error":0,"errMessage":null,"data":null}`))
		case r.Method == http.MethodGet && r.URL.Path == "/panel-main/api/loadbalancer/getLoadBalancer":
			_, _ = w.Write([]byte(`{"error":0,"errMessage":null,"data":{"id":9,"name":"lb","status":{"name":"DELETED"}}}`))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}

	r := &LbResource{c: c}
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	typ := sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	vals["id"] = nirNum(9)
	vals["source"] = nirStr(client.LbSourceFrontend)
	vals["region"] = nirStr("TEST")
	vals["project_tag"] = nirStr("proj")
	st := tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, vals)}
	resp := resource.DeleteResponse{State: st}
	r.Delete(context.Background(), resource.DeleteRequest{State: st}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	mu.Lock()
	defer mu.Unlock()
	if deletes != 2 {
		t.Errorf("delete sent %d times, want a retry after the busy 503", deletes)
	}
}
