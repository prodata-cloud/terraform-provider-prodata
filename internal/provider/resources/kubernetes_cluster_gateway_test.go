package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

var k8sGatewayTFType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
	"type": tftypes.String, "id": tftypes.Number, "interface_id": tftypes.Number, "expected_address": tftypes.String,
}}

func k8sGatewayValue(typ string, id, iface int64, addr string) tftypes.Value {
	return tftypes.NewValue(k8sGatewayTFType, map[string]tftypes.Value{
		"type": nirStr(typ), "id": nirNum(id), "interface_id": nirNum(iface), "expected_address": nirStr(addr),
	})
}

func gatewayCreate(t *testing.T, c *client.Client, extra map[string]tftypes.Value) *resource.CreateResponse {
	t.Helper()
	_, sch := k8sObjType(t)
	set := map[string]tftypes.Value{"name": nirStr("tfc"), "kubernetes_version": nirStr("v1.31.4"), "high_availability": credBool(false),
		"network_id": nirNum(7), "pod_cidr": nirStr("10.244.0.0/16"), "master_flavor_id": nirNum(7), "ssh_access_enabled": credBool(false),
		"public_endpoint_enabled": credBool(true), "keep_public_ip_on_destroy": credBool(false),
		"selected_gateway_at_creation": tftypes.NewValue(tftypes.Object{AttributeTypes: map[string]tftypes.Type{
			"network_id": tftypes.Number, "type": tftypes.String, "id": tftypes.Number, "interface_id": tftypes.Number,
			"address": tftypes.String, "name": tftypes.String}}, tftypes.UnknownValue)}
	for k, v := range extra {
		set[k] = v
	}
	plan := k8sRaw(t, set)
	r := &K8sClusterResource{c: c, creationPoll: 1}
	resp := &resource.CreateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(plan.Type(), nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sch, Raw: plan}}, resp)
	return resp
}

func TestClusterCreate_OrdersTheSelectedGatewayAndReadsItBack(t *testing.T) {
	c, p := newCredPanel(t)
	on := true
	p.gatewayOrderable = &on
	p.selected = map[string]any{"networkId": 7, "type": "ROUTER", "id": 41, "interfaceId": 9, "address": "10.0.0.1", "name": "edge"}
	resp := gatewayCreate(t, c, map[string]tftypes.Value{
		"gateway_selection": k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1"), "reserved_ip_pool_id": nirNum(55)})
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	gw, ok := p.reserveBody["gatewaySelection"].(map[string]any)
	if !ok || gw["type"] != "ROUTER" || gw["id"] != float64(41) || gw["interfaceId"] != float64(9) || gw["expectedAddress"] != "10.0.0.1" || len(gw) != 4 {
		t.Errorf("reservation gatewaySelection = %v", p.reserveBody["gatewaySelection"])
	}
	if p.reserveBody["reservedIpPoolId"] != float64(55) {
		t.Errorf("reservedIpPoolId = %v", p.reserveBody["reservedIpPoolId"])
	}
	m := credStateModel(t, resp.State)
	attrs := m.SelectedGatewayAtCreation.Attributes()
	if attrs["id"] == nil || !attrs["id"].Equal(types.Int64Value(41)) || !attrs["name"].Equal(types.StringValue("edge")) {
		t.Errorf("selected_gateway_at_creation = %v", m.SelectedGatewayAtCreation)
	}
}

func TestClusterCreate_WithoutAGatewaySendsNoSelection(t *testing.T) {
	c, p := newCredPanel(t)
	resp := gatewayCreate(t, c, nil)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	if _, sent := p.reserveBody["gatewaySelection"]; sent {
		t.Errorf("the panel refuses a null gatewaySelection; it must be left out: %v", p.reserveBody)
	}
	if m := credStateModel(t, resp.State); !m.SelectedGatewayAtCreation.IsNull() {
		t.Errorf("selected_gateway_at_creation = %v, want null", m.SelectedGatewayAtCreation)
	}
}

// A version without gateway support, or a panel without the capability, refuses the order
// before anything is reserved.
func TestClusterCreate_GatewayRefusedBeforeReservation(t *testing.T) {
	off := false
	for name, orderable := range map[string]*bool{"version without support": &off, "older panel": nil} {
		t.Run(name, func(t *testing.T) {
			c, p := newCredPanel(t)
			p.gatewayOrderable = orderable
			resp := gatewayCreate(t, c, map[string]tftypes.Value{"gateway_selection": k8sGatewayValue("VM", 3, 4, "10.0.0.1")})
			if !resp.Diagnostics.HasError() {
				t.Fatal("want an error")
			}
			if p.reserveBody != nil {
				t.Errorf("reserved despite the refusal: %v", p.reserveBody)
			}
			if !resp.State.Raw.IsNull() {
				t.Error("nothing was reserved, so nothing may stay in state")
			}
		})
	}
}

func gatewayUpgrade(t *testing.T, c *client.Client, stateGW, planGW tftypes.Value) resource.UpdateResponse {
	t.Helper()
	st, plan := credStateAndPlan(t, "null", "null", true)
	for _, a := range []struct {
		v   tftypes.Value
		dst *tftypes.Value
	}{{stateGW, &st.Raw}, {planGW, &plan.Raw}} {
		var m map[string]tftypes.Value
		if err := a.dst.As(&m); err != nil {
			t.Fatal(err)
		}
		m["gateway_selection"] = a.v
		*a.dst = tftypes.NewValue(a.dst.Type(), m)
	}
	plan = credPlanWithVersion(t, plan, "v1.32.1")
	resp := resource.UpdateResponse{State: st}
	(&K8sClusterResource{c: c}).Update(context.Background(), resource.UpdateRequest{State: st, Plan: plan}, &resp)
	return resp
}

// An upgrade carries the gateway only when the selection changed with it.
func TestClusterUpgrade_SendsAChangedGatewayOnly(t *testing.T) {
	on := true
	c, p := newCredPanel(t)
	p.gatewayOrderable = &on
	resp := gatewayUpgrade(t, c, k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1"), k8sGatewayValue("VM", 3, 4, "10.0.0.2"))
	if resp.Diagnostics.HasError() {
		t.Fatalf("upgrade: %v", resp.Diagnostics)
	}
	if len(p.upgradeBodies) != 1 || !strings.Contains(p.upgradeBodies[0], `"gatewaySelection":{"type":"VM","id":3,"interfaceId":4,"expectedAddress":"10.0.0.2"}`) {
		t.Errorf("upgrade bodies = %q", p.upgradeBodies)
	}

	c, p = newCredPanel(t)
	same := k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1")
	resp = gatewayUpgrade(t, c, same, same)
	if resp.Diagnostics.HasError() {
		t.Fatalf("upgrade: %v", resp.Diagnostics)
	}
	if len(p.upgradeBodies) != 1 || p.upgradeBodies[0] != "" {
		t.Errorf("an unchanged selection must not be sent again: %q", p.upgradeBodies)
	}
}

func TestClusterDelete_KeepsThePublicIPWhenAsked(t *testing.T) {
	for _, keep := range []bool{false, true} {
		var mu sync.Mutex
		var deleteURI string
		c := protectionClient(t, func(w http.ResponseWriter, q *http.Request) {
			mu.Lock()
			defer mu.Unlock()
			switch {
			case strings.HasSuffix(q.URL.Path, "/deletion/capabilities"):
				_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"contract": "cluster-deletion-v1",
					"canonicalIdResume": true, "reserveBeforeSubmit": true, "recoverableSubmission": true, "uidPinnedDelete": true}})
			case strings.Contains(q.URL.Path, "/deleteCluster/"):
				deleteURI = q.URL.RequestURI()
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "data": nil})
			default:
				data := map[string]any{"id": 313, "name": "cluster", "status": map[string]any{"name": "SUCCESS"}}
				if deleteURI != "" {
					data["status"] = map[string]any{"name": "DELETED"}
					data["deletionContract"], data["deletionVerified"], data["deletionOperationUuid"] = "cluster-deletion-v1", true, "11111111-1111-4111-8111-111111111111"
				}
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "data": data})
			}
		})
		state := clusterDeletionState(t)
		if d := state.SetAttribute(context.Background(), path.Root("keep_public_ip_on_destroy"), types.BoolValue(keep)); d.HasError() {
			t.Fatal(d)
		}
		deleted := resource.DeleteResponse{State: state}
		(&K8sClusterResource{c: c}).Delete(context.Background(), resource.DeleteRequest{State: state}, &deleted)
		if deleted.Diagnostics.HasError() {
			t.Fatalf("delete: %v", deleted.Diagnostics)
		}
		if got := strings.Contains(deleteURI, "keepPublicIp=true"); got != keep || strings.Contains(deleteURI, "keepPublicIp=false") {
			t.Errorf("delete %q with keep=%v", deleteURI, keep)
		}
	}
}

// A cluster given a reserved IP is deleted without keepPublicIp=false: that would drop the
// reservation, and a replacement taking the same reserved_ip_pool_id would then be refused.
func TestClusterDelete_LeavesAReservedIPReserved(t *testing.T) {
	var deleteURI string
	c := protectionClient(t, func(w http.ResponseWriter, q *http.Request) {
		switch {
		case strings.HasSuffix(q.URL.Path, "/deletion/capabilities"):
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": map[string]any{"contract": "cluster-deletion-v1",
				"canonicalIdResume": true, "reserveBeforeSubmit": true, "recoverableSubmission": true, "uidPinnedDelete": true}})
		case strings.Contains(q.URL.Path, "/deleteCluster/"):
			deleteURI = q.URL.RequestURI()
			_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "data": nil})
		default:
			data := map[string]any{"id": 313, "name": "cluster", "status": map[string]any{"name": "SUCCESS"}}
			if deleteURI != "" {
				data["status"] = map[string]any{"name": "DELETED"}
				data["deletionContract"], data["deletionVerified"], data["deletionOperationUuid"] = "cluster-deletion-v1", true, "11111111-1111-4111-8111-111111111111"
			}
			_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "data": data})
		}
	})
	state := clusterDeletionState(t)
	state.SetAttribute(context.Background(), path.Root("keep_public_ip_on_destroy"), types.BoolValue(false))
	state.SetAttribute(context.Background(), path.Root("reserved_ip_pool_id"), types.Int64Value(55))
	deleted := resource.DeleteResponse{State: state}
	(&K8sClusterResource{c: c}).Delete(context.Background(), resource.DeleteRequest{State: state}, &deleted)
	if deleted.Diagnostics.HasError() || deleteURI == "" || strings.Contains(deleteURI, "keepPublicIp") {
		t.Fatalf("delete %q: %v", deleteURI, deleted.Diagnostics)
	}
}

// A gateway change without a version upgrade would only be recorded and then never sent: it is
// refused, except for adding the very gateway the cluster was ordered with (after an import).
func TestClusterPlan_GatewayChangeNeedsAnUpgrade(t *testing.T) {
	c, p := newCredPanel(t)
	p.selected = map[string]any{"networkId": 7, "type": "ROUTER", "id": 41, "interfaceId": 9, "address": "10.0.0.1", "name": "edge"}
	r := &K8sClusterResource{c: c}
	obj := func(v tftypes.Value) types.Object {
		t.Helper()
		var m K8sClusterModel
		_, sch := k8sObjType(t)
		st := tfsdk.State{Schema: sch, Raw: k8sRaw(t, map[string]tftypes.Value{"gateway_selection": v})}
		if d := st.Get(context.Background(), &m); d.HasError() {
			t.Fatal(d)
		}
		return m.GatewaySelection
	}
	base := K8sClusterModel{ID: types.Int64Value(313), Region: types.StringValue("TEST"), ProjectTag: types.StringValue("proj")}
	for _, tc := range []struct {
		name        string
		state, plan tftypes.Value
		upgrade     bool
		refused     bool
	}{
		{"another gateway", k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1"), k8sGatewayValue("VM", 3, 4, "10.0.0.2"), false, true},
		{"another gateway with an upgrade", k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1"), k8sGatewayValue("VM", 3, 4, "10.0.0.2"), true, false},
		{"the ordered gateway after an import", tftypes.NewValue(k8sGatewayTFType, nil), k8sGatewayValue("ROUTER", 41, 9, "10.0.0.1"), false, false},
		{"another gateway after an import", tftypes.NewValue(k8sGatewayTFType, nil), k8sGatewayValue("VM", 3, 4, "10.0.0.2"), false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			state, plan := base, base
			state.GatewaySelection, plan.GatewaySelection = obj(tc.state), obj(tc.plan)
			var diags diag.Diagnostics
			r.planGatewayChange(context.Background(), plan, state, tc.upgrade, &diags)
			if diags.HasError() != tc.refused {
				t.Errorf("refused=%v, want %v: %v", diags.HasError(), tc.refused, diags)
			}
		})
	}
}
