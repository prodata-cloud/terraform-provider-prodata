package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// A node pool load balancer is created and changed with these fields and no others: its backends are
// the pool's nodes, so nothing about backends is sent.
func TestLb_NodePoolRequests(t *testing.T) {
	sent := map[string]map[string]any{}
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/panel-main/api/ccm/loadbalancer/create", "/panel-main/api/ccm/loadbalancer/configureLoadbalancer/9":
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			sent[r.URL.Path] = body
		case "/panel-main/api/loadbalancer/getLoadBalancer":
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": map[string]any{
			"id": 9, "name": "lb", "isPublic": true, "status": map[string]any{"name": "SUCCESS"}, "userNet": 7,
			"protocol": "TCP", "source": "CCM", "ports": []any{map[string]any{"srcPort": 80, "dstPort": 8080}}}})
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST"})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	r := &LbResource{c: c}

	set := map[string]tftypes.Value{}
	typ, _ := schemaObjectType(t, r)
	bgType, ok := typ.AttributeTypes["backend_group"].(tftypes.Object)
	if !ok {
		t.Fatal("backend_group is not an object")
	}
	set["backend_group"] = tftypes.NewValue(bgType, map[string]tftypes.Value{
		"vm_ids": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, nil), "node_pool_id": nirNum(7),
		"asg_id": tftypes.NewValue(tftypes.Number, nil)})
	plan, sr := lbValue(t, r, set)
	if resp := lbCreate(t, r, plan, sr); resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}

	set["id"], set["source"], set["status"] = nirNum(9), nirStr(client.LbSourceCCM), nirStr("SUCCESS")
	set["region"], set["date_created"] = nirStr("TEST"), nirStr("2026-12-09")
	old, _ := lbValue(t, r, set)
	set["name"] = nirStr("renamed")
	changed, _ := lbValue(t, r, set)
	state := tfsdk.State{Schema: sr.Schema, Raw: old}
	update := resource.UpdateResponse{State: state}
	r.Update(context.Background(), resource.UpdateRequest{State: state, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: changed}}, &update)
	if update.Diagnostics.HasError() {
		t.Fatalf("update: %v", update.Diagnostics)
	}

	ports := []any{map[string]any{"balancerPort": float64(80), "backendPort": float64(8080)}}
	want := map[string]map[string]any{
		"/panel-main/api/ccm/loadbalancer/create": {
			"name": "lb", "nodePoolId": float64(7), "isPublic": true, "protocol": "TCP", "ports": ports},
		"/panel-main/api/ccm/loadbalancer/configureLoadbalancer/9": {
			"name": "renamed", "isPublic": true, "protocol": "TCP", "userNetId": float64(7), "ports": ports},
	}
	if !reflect.DeepEqual(sent, want) {
		t.Errorf("sent %v, want %v", sent, want)
	}
}
