package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// volumePanel is a minimal panel for POST/GET /api/v2/volumes. createReplies are the POST
// answers in order (the last repeats); listAfter is how many list calls return nothing before
// the listed volumes appear.
type volumePanel struct {
	mu            sync.Mutex
	createReplies [][2]any
	listed        []map[string]any
	listAfter     int
	posts, lists  int
}

func newVolumePanel(t *testing.T, p *volumePanel) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/panel-main/api/v2/volumes":
			reply := p.createReplies[min(p.posts, len(p.createReplies)-1)]
			p.posts++
			w.WriteHeader(reply[0].(int))
			_, _ = w.Write([]byte(reply[1].(string)))
		case r.Method == http.MethodGet && r.URL.Path == "/panel-main/api/v2/volumes":
			p.lists++
			data := []map[string]any{}
			if p.lists > p.listAfter {
				data = p.listed
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data, "errors": nil})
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
	return c
}

func v2Error(code int) string {
	b, _ := json.Marshal(map[string]any{"success": false, "data": nil,
		"errors": []map[string]any{{"code": code, "message": "panel says no"}}})
	return string(b)
}

const volumeCreated = `{"success":true,"data":{"id":41,"name":"data","type":"SSD","size":20},"errors":null}`

func createVolume(t *testing.T, c *client.Client) resource.CreateResponse {
	t.Helper()
	r := &VolumeResource{client: c}
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	typ := sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	vals["name"] = tftypes.NewValue(tftypes.String, "data")
	vals["type"] = tftypes.NewValue(tftypes.String, "SSD")
	vals["size"] = tftypes.NewValue(tftypes.Number, 20)
	if _, ok := vals["id"]; ok {
		vals["id"] = tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	}
	plan := tftypes.NewValue(typ, vals)
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	return resp
}

func fastVolumeAwait(t *testing.T) {
	t.Helper()
	interval, timeout := volumeAwaitInterval, volumeAwaitTimeout
	volumeAwaitInterval, volumeAwaitTimeout = 10*time.Millisecond, 2*time.Second
	t.Cleanup(func() { volumeAwaitInterval, volumeAwaitTimeout = interval, timeout })
}

func TestVolumeCreate_StillRunningIsAwaitedNotResent(t *testing.T) {
	fastVolumeAwait(t)
	p := &volumePanel{
		createReplies: [][2]any{{http.StatusServiceUnavailable, v2Error(366870)}},
		listed:        []map[string]any{{"id": 41, "name": "data", "type": "SSD", "size": 20}},
		listAfter:     2,
	}
	resp := createVolume(t, newVolumePanel(t, p))
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	var id types.Int64
	if d := resp.State.GetAttribute(context.Background(), path.Root("id"), &id); d.HasError() || id.ValueInt64() != 41 {
		t.Errorf("id = %d (%v), want the awaited volume 41", id, d)
	}
	if p.posts != 1 {
		t.Errorf("POST sent %d times; a still-running creation must not be sent again", p.posts)
	}
}

func TestVolumeCreate_StillRunningThenAnotherVolumeOfThatName(t *testing.T) {
	fastVolumeAwait(t)
	p := &volumePanel{
		createReplies: [][2]any{{http.StatusServiceUnavailable, v2Error(366870)}},
		listed:        []map[string]any{{"id": 41, "name": "data", "type": "HDD", "size": 20}},
	}
	resp := createVolume(t, newVolumePanel(t, p))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "instead of") {
		t.Fatalf("a mismatched volume must not be taken: %v", resp.Diagnostics)
	}
}

func TestVolumeCreate_StillRunningNeverReady(t *testing.T) {
	fastVolumeAwait(t)
	p := &volumePanel{createReplies: [][2]any{{http.StatusServiceUnavailable, v2Error(366870)}}, listAfter: 1 << 30}
	resp := createVolume(t, newVolumePanel(t, p))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "not ready") {
		t.Fatalf("want a not-ready error, got %v", resp.Diagnostics)
	}
	if p.posts != 1 {
		t.Errorf("POST sent %d times", p.posts)
	}
}

func TestVolumeCreate_NothingReservedIsRetried(t *testing.T) {
	p := &volumePanel{createReplies: [][2]any{{http.StatusServiceUnavailable, v2Error(744)}, {http.StatusOK, volumeCreated}}}
	resp := createVolume(t, newVolumePanel(t, p))
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	if p.posts != 2 {
		t.Errorf("POST sent %d times, want a retry after the capacity 503", p.posts)
	}
}

func TestVolumeCreate_NameTakenSaysHowToImport(t *testing.T) {
	p := &volumePanel{createReplies: [][2]any{{http.StatusConflict, v2Error(614)}}}
	resp := createVolume(t, newVolumePanel(t, p))
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "terraform import") {
		t.Fatalf("want import guidance, got %v", resp.Diagnostics)
	}
}
