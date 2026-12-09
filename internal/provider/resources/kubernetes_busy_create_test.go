package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// poolPanel is a panel with cluster 313 (SUCCESS) whose createNewNodePool records pool 77 and
// then answers with createReply. Once recorded, pool 77 is listed and reads with poolStatus.
type poolPanel struct {
	mu          sync.Mutex
	createReply cannedReply
	poolStatus  string
	refused     bool // the create is refused before anything is recorded
	listFails   int  // that many pool listings after the create fail with HTTP 503
	recorded    bool
	posts       int
}

func newPoolPanel(t *testing.T, p *poolPanel) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/panel-main/api/kubernetes"
		p.mu.Lock()
		defer p.mu.Unlock()
		pool := map[string]any{
			"id": 77, "poolName": "workers", "nodeCount": 2, "cpu": 2, "ram": 4, "ssd": 20,
			"status": map[string]any{"name": p.poolStatus}, "clusterId": 313, "autoscaleEnabled": false,
		}
		var data any
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/getCluster/313":
			data = map[string]any{"id": 313, "name": "tfc", "status": map[string]any{"name": "SUCCESS"}}
		case r.Method == http.MethodGet && r.URL.Path == base+"/getClusters":
			data = []any{map[string]any{"id": 313, "name": "tfc", "status": map[string]any{"name": "SUCCESS"}}}
		case r.Method == http.MethodGet && r.URL.Path == base+"/getNodePoolsByClusters/313":
			if p.recorded && p.listFails > 0 {
				p.listFails--
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusServiceUnavailable)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":503,"message":"restarting"}]}`))
				return
			}
			pools := []any{}
			if p.recorded {
				pools = append(pools, pool)
			}
			data = pools
		case r.Method == http.MethodPost && r.URL.Path == base+"/createNewNodePool":
			p.posts++
			p.recorded = !p.refused
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(p.createReply.status)
			_, _ = w.Write([]byte(p.createReply.body))
			return
		case r.Method == http.MethodGet && r.URL.Path == base+"/getK8SNodePool/77":
			data = pool
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": data})
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c
}

func createPool(t *testing.T, c *client.Client) resource.CreateResponse {
	t.Helper()
	r := &K8sNodePoolResource{c: c}
	typ, sr := schemaObjectType(t, r)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	for k, v := range map[string]tftypes.Value{
		"cluster_id": nirNum(313), "name": nirStr("workers"), "vcpu": nirNum(2), "ram": nirNum(4),
		"disk_size": nirNum(20), "node_count": nirNum(2), "id": nirNumUnknown(),
		"status": nirStrUnknown(), "node_subnet": nirNumUnknown(),
	} {
		vals[k] = v
	}
	plan := tftypes.NewValue(typ, vals)
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	return resp
}

const poolRecoverable = `{"success":false,"data":null,"errors":[{"code":961,"message":"Pool creation remains recoverable using request UUID 1"}]}`

func TestPoolCreate_RecordedDespiteA503IsNotSentAgain(t *testing.T) {
	p := &poolPanel{createReply: cannedReply{http.StatusServiceUnavailable, poolRecoverable}, poolStatus: "SUCCESS"}
	resp := createPool(t, newPoolPanel(t, p))
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	if p.posts != 1 {
		t.Errorf("createNewNodePool sent %d times; a recorded pool must not be created again", p.posts)
	}
}

func TestPoolCreate_FailedPoolEndsTheWait(t *testing.T) {
	p := &poolPanel{createReply: cannedReply{http.StatusOK, `{"error":0,"errMessage":null,"data":null}`}, poolStatus: "FAIL"}
	resp := createPool(t, newPoolPanel(t, p))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "FAIL") {
		t.Fatalf("want a failed-pool error, got %v", resp.Diagnostics)
	}
}

func TestPoolCreate_SwitchedOffIsNotRetried(t *testing.T) {
	p := &poolPanel{createReply: cannedReply{http.StatusServiceUnavailable,
		`{"success":false,"data":null,"errors":[{"code":503,"message":"Durable pool lifecycle is disabled until the pinned controller and all services are upgraded"}]}`}}
	p.refused = true
	resp := createPool(t, newPoolPanel(t, p))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "switched off") {
		t.Fatalf("want the switched-off error, got %v", resp.Diagnostics)
	}
	if p.posts != 1 {
		t.Errorf("createNewNodePool sent %d times; a switched-off operation must not be retried", p.posts)
	}
}

func TestPoolCreate_NotSentAgainWhileThePoolsCannotBeListed(t *testing.T) {
	p := &poolPanel{createReply: cannedReply{http.StatusServiceUnavailable, poolRecoverable}, poolStatus: "SUCCESS", listFails: 1}
	resp := createPool(t, newPoolPanel(t, p))
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	if p.posts != 1 {
		t.Errorf("createNewNodePool sent %d times", p.posts)
	}
}
