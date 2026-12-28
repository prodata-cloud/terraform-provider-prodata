package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// asgUnitPanel answers the create, read, configure and delete of one load balancer, id 42, whose
// groups and machines are what the test says.
type asgUnitPanel struct {
	mu       sync.Mutex
	groups   any // backendGroups; nil: the panel does not report it
	backends []any
	created  map[string]any
	creates  int
	deleted  bool

	configured     []map[string]any // the bodies of the configures
	afterConfigure func()           // what the panel holds from a configure on
	readFails      bool
	noContract     bool
	source         string // "": FRONTEND
}

func (p *asgUnitPanel) resource(t *testing.T) *LbResource {
	t.Helper()
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		if got := req.Header.Get("X-Project-Tag"); got != "project-a" {
			t.Errorf("project header %q", got)
		}
		status := "SUCCESS"
		if p.deleted {
			status = "DELETED"
		}
		source := "FRONTEND"
		if p.source != "" {
			source = p.source
		}
		view := map[string]any{"id": 42, "name": "asg-lb", "description": "desc", "source": source,
			"userNet": 9, "protocol": "TCP", "isPublic": false, "status": map[string]any{"name": status},
			"ports": []any{map[string]any{"srcPort": 80, "dstPort": 8080}}, "backends": p.backends}
		if p.groups != nil {
			view["backendGroups"] = p.groups
			if !p.noContract {
				view["backendSelectorContract"] = "replace-v1"
			}
		}
		var data any = view
		switch req.Method + " " + req.URL.Path {
		case "POST /panel-main/api/loadbalancer/createLoadbalancer":
			p.creates++
			if err := json.NewDecoder(req.Body).Decode(&p.created); err != nil {
				t.Errorf("create body: %v", err)
			}
		case "GET /panel-main/api/loadbalancer/getLoadBalancer":
			if p.readFails {
				w.WriteHeader(http.StatusInternalServerError)
				_ = json.NewEncoder(w).Encode(map[string]any{"error": 500, "errMessage": "the panel cannot read it"})
				return
			}
		case "POST /panel-main/api/loadbalancer/configureLoadbalancer/42",
			"POST /panel-main/api/ccm/loadbalancer/configureLoadbalancer/42":
			var body map[string]any
			if err := json.NewDecoder(req.Body).Decode(&body); err != nil {
				t.Errorf("configure body: %v", err)
			}
			p.configured = append(p.configured, body)
			if p.afterConfigure != nil {
				p.afterConfigure()
			}
		case "POST /panel-main/api/loadbalancer/deleteLoadbalancer/42":
			p.deleted, data = true, nil
		default:
			t.Errorf("unexpected request %s %s", req.Method, req.URL.Path)
			http.NotFound(w, req)
			return
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": data})
	}))
	t.Cleanup(server.Close)
	c, err := client.New(client.Config{APIBaseURL: server.URL, APIKeyID: "fake-key", APISecretKey: "fake-secret",
		Region: "TEST", ProjectTag: "project-a"})
	if err != nil {
		t.Fatal(err)
	}
	return &LbResource{c: c}
}

// asgUnitGroups is backendGroups of the answer: one auto scaling group for each id.
func asgUnitGroups(ids ...int64) []any {
	groups := []any{}
	for _, id := range ids {
		groups = append(groups, map[string]any{"kind": "ASG", "asgId": id})
	}
	return groups
}

// asgUnitMachine is a row of backends; managed says that it is there as a member of a group.
func asgUnitMachine(guid string, managed bool) any {
	return map[string]any{"userVM": map[string]any{"guid": guid}, "managedByGroup": managed}
}

func asgLBPlan(t *testing.T, id int64) (tfsdk.Plan, tfsdk.State) {
	t.Helper()
	return lbUnitPlan(t, tftypes.NewValue(lbVMIDsType, nil), nirNum(id))
}

// lbUnitPlan is the create plan of an internal load balancer with vm_ids or asg_id.
func lbUnitPlan(t *testing.T, vms, asg tftypes.Value) (tfsdk.Plan, tfsdk.State) {
	t.Helper()
	obj, sch := lbObjType(t)
	ports, ok := obj.AttributeTypes["port"].(tftypes.Set)
	if !ok {
		t.Fatal("port must be a set")
	}
	raw := lbRaw(t, map[string]tftypes.Value{
		"id":   tftypes.NewValue(tftypes.Number, tftypes.UnknownValue),
		"name": nirStr("asg-lb"), "description": nirStr("desc"), "region": nirStr("TEST"), "project_tag": nirStr("project-a"),
		"type": nirStr("internal"), "protocol": nirStr("TCP"), "network_id": nirNum(9),
		"port": tftypes.NewValue(ports, []tftypes.Value{tftypes.NewValue(ports.ElementType, map[string]tftypes.Value{
			"port": nirNum(80), "target_port": nirNum(8080),
		})}),
		"backend_group": tftypes.NewValue(lbGroupType, map[string]tftypes.Value{
			"vm_ids": vms, "node_pool_id": tftypes.NewValue(tftypes.Number, nil), "asg_id": asg,
		}),
	})
	return tfsdk.Plan{Schema: sch, Raw: raw}, tfsdk.State{Schema: sch, Raw: tftypes.NewValue(obj, nil)}
}

func checkASGState(t *testing.T, state tfsdk.State, id int64) {
	t.Helper()
	var data LbResourceModel
	if diags := state.Get(context.Background(), &data); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	if data.ID.ValueInt64() != 42 || data.BackendGroup == nil || !data.BackendGroup.ASGID.Equal(types.Int64Value(id)) ||
		!data.BackendGroup.VMIDs.IsNull() || !data.BackendGroup.NodePoolID.IsNull() {
		t.Errorf("state: id=%v backend_group=%+v, want id 42 with asg_id %d alone", data.ID, data.BackendGroup, id)
	}
}

func TestLbASG_CreateRefreshUpdateImportDelete(t *testing.T) {
	ctx := context.Background()
	p := &asgUnitPanel{groups: asgUnitGroups(7), backends: []any{asgUnitMachine("member", true)}}
	r := p.resource(t)

	plan, empty := asgLBPlan(t, 7)
	create := resource.CreateResponse{State: empty}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &create)
	if len(create.Diagnostics) != 0 {
		t.Fatalf("create: %v", create.Diagnostics)
	}
	checkASGState(t, create.State, 7)
	if want := []any{map[string]any{"asgId": float64(7)}}; !reflect.DeepEqual(p.created["backends"], want) {
		t.Errorf("create backends = %v, want %v", p.created["backends"], want)
	}
	if _, sent := p.created["replaceBackendSelectors"]; sent {
		t.Errorf("a create must not ask to replace the backends: %v", p.created)
	}

	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	if len(read.Diagnostics) != 0 {
		t.Fatalf("read: %v", read.Diagnostics)
	}
	checkASGState(t, read.State, 7)

	next, _ := asgLBPlan(t, 8)
	var data LbResourceModel
	if diags := read.State.Get(ctx, &data); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	data.BackendGroup.ASGID = types.Int64Value(8)
	if diags := next.Set(ctx, &data); diags.HasError() {
		t.Fatalf("plan: %v", diags)
	}
	p.afterConfigure = func() { p.groups = asgUnitGroups(8) }
	updated := resource.UpdateResponse{State: read.State}
	r.Update(ctx, resource.UpdateRequest{Plan: next, State: read.State}, &updated)
	if len(updated.Diagnostics) != 0 {
		t.Fatalf("update: %v", updated.Diagnostics)
	}
	checkASGState(t, updated.State, 8)
	if len(p.configured) != 1 {
		t.Fatalf("%d configure requests", len(p.configured))
	}
	if want := []any{map[string]any{"asgId": float64(8)}}; !reflect.DeepEqual(p.configured[0]["backends"], want) ||
		p.configured[0]["replaceBackendSelectors"] != true {
		t.Errorf("configure body = %v, want backends %v with replaceBackendSelectors", p.configured[0], want)
	}

	imported := resource.ImportStateResponse{State: empty}
	r.ImportState(ctx, resource.ImportStateRequest{ID: "42"}, &imported)
	refreshed := resource.ReadResponse{State: imported.State}
	r.Read(ctx, resource.ReadRequest{State: imported.State}, &refreshed)
	if imported.Diagnostics.HasError() || refreshed.Diagnostics.HasError() {
		t.Fatalf("import: %v %v", imported.Diagnostics, refreshed.Diagnostics)
	}
	checkASGState(t, refreshed.State, 8)

	deleted := resource.DeleteResponse{State: refreshed.State}
	r.Delete(ctx, resource.DeleteRequest{State: refreshed.State}, &deleted)
	if deleted.Diagnostics.HasError() {
		t.Fatalf("delete: %v", deleted.Diagnostics)
	}
	if p.creates != 1 || !p.deleted {
		t.Errorf("creates=%d deleted=%v", p.creates, p.deleted)
	}
}

func TestLbASG_VMAndASGChangeIsInPlace(t *testing.T) {
	vmMode := lbBlock(cfgKnown, cfgNull)
	resp := runLbModifyPlan(t, &vmMode, lbPlan{group: lbASGBlock(cfgKnown)})
	if resp.Diagnostics.HasError() || len(resp.RequiresReplace) != 0 {
		t.Fatalf("vm_ids to asg_id: diagnostics %v, RequiresReplace %v", resp.Diagnostics, resp.RequiresReplace)
	}
}

// What a read of a load balancer writes to backend_group and backend_selector_drift.
func TestLbASG_ReadBackendGroup(t *testing.T) {
	yes, no := true, false
	machine := func(guid string, managed *bool) client.LbBackend {
		return client.LbBackend{Guid: guid, ManagedByGroup: managed}
	}
	asg61 := client.LbBackendGroup{Kind: "ASG", ASGID: 61}
	asg62 := client.LbBackendGroup{Kind: "ASG", ASGID: 62}
	pool := client.LbBackendGroup{Kind: "NODE_POOL", NodePoolID: 7}
	none := []client.LbBackendGroup{}

	guids := func(values ...string) types.Set {
		elements := []attr.Value{}
		for _, v := range values {
			elements = append(elements, types.StringValue(v))
		}
		return types.SetValueMust(types.StringType, elements)
	}
	noGuids := types.SetNull(types.StringType)
	noNum := types.Int64Null()
	num := types.Int64Value
	before := func(vms types.Set, pool, asg types.Int64) *LbBackendGroupModel {
		return &LbBackendGroupModel{VMIDs: vms, NodePoolID: pool, ASGID: asg}
	}
	hadASG := before(noGuids, noNum, num(61))
	hadVMs := before(guids("a"), noNum, noNum)

	tests := []struct {
		name      string
		source    string
		contract  string
		groups    []client.LbBackendGroup
		backends  []client.LbBackend
		before    *LbBackendGroupModel
		want      *LbBackendGroupModel
		wantDrift bool
	}{
		{"groups not reported, asg_id kept", "FRONTEND", "", nil,
			[]client.LbBackend{machine("a", nil)}, hadASG, hadASG, false},
		{"groups not reported, no asg_id", "FRONTEND", "", nil,
			[]client.LbBackend{machine("a", nil), machine("b", nil)}, hadVMs, before(guids("a", "b"), noNum, noNum), false},
		{"no groups: every backend, whatever its mark", "FRONTEND", "replace-v1", none,
			[]client.LbBackend{machine("a", &yes), machine("b", &no)}, hadVMs, before(guids("a", "b"), noNum, noNum), false},
		{"no groups and no backends", "FRONTEND", "replace-v1", none, nil,
			hadASG, before(guids(), noNum, noNum), false},
		{"members of the group are not vm_ids", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", &yes)}, hadASG, hadASG, false},
		{"a group without machines", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61}, nil,
			hadASG, hadASG, false},
		{"import of a balancer with a group", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", &yes)}, nil, hadASG, false},
		{"a VM next to the group", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", &yes), machine("b", &no)}, hadASG, before(guids("b"), noNum, num(61)), true},
		{"a group on a panel that confirms no replacement", "FRONTEND", "", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", &yes), machine("b", &no)}, hadASG, before(guids("b"), noNum, num(61)), true},
		{"a backend without the mark is not a separate VM", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", nil)}, hadASG, hadASG, false},
		{"the configured group is the second one", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg62, asg61}, nil,
			hadASG, hadASG, true},
		{"another group instead of the configured one", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg62}, nil,
			hadASG, before(noGuids, noNum, num(62)), false},
		{"a group added to a vm_ids balancer", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("a", &no), machine("m", &yes)}, hadVMs, before(guids("a"), noNum, num(61)), true},
		{"a pool next to vm_ids", "FRONTEND", "replace-v1", []client.LbBackendGroup{pool},
			[]client.LbBackend{machine("a", &no), machine("n", &yes)}, hadVMs, hadVMs, true},
		{"a pool without nodes next to asg_id", "FRONTEND", "replace-v1", []client.LbBackendGroup{asg61, pool}, nil,
			hadASG, hadASG, true},
		{"a pool in place of the group", "FRONTEND", "replace-v1", []client.LbBackendGroup{pool},
			[]client.LbBackend{machine("n", &yes)}, hadASG, before(noGuids, noNum, noNum), true},
		{"a pool on a panel that confirms no replacement is read as before", "FRONTEND", "", []client.LbBackendGroup{pool},
			[]client.LbBackend{machine("a", &no), machine("n", &yes)}, hadVMs, before(guids("a", "n"), noNum, noNum), false},
		{"legacy balancer without a source and without a group", "", "replace-v1", none,
			[]client.LbBackend{machine("b", &no)}, hadVMs, hadVMs, false},
		{"legacy balancer with a group in the answer", "", "replace-v1", []client.LbBackendGroup{asg61},
			[]client.LbBackend{machine("m", &yes)}, hadVMs, hadASG, false},
		{"legacy balancer that had asg_id", "", "replace-v1", none,
			[]client.LbBackend{machine("b", &no)}, hadASG, before(guids("b"), noNum, noNum), false},
		{"node pool balancer", "CCM", "replace-v1", none,
			[]client.LbBackend{machine("n", &yes)}, before(noGuids, num(7), noNum), before(noGuids, num(7), noNum), false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			m := LbResourceModel{}
			if tc.before != nil {
				group := *tc.before
				m.BackendGroup = &group
			}
			(&LbResource{}).applyServerState(&m, &client.LoadBalancer{ID: 42, Source: tc.source,
				BackendSelectorContract: tc.contract, BackendGroups: tc.groups, Backends: tc.backends}, "TEST", "project-a")
			got := m.BackendGroup
			if got == nil || !got.ASGID.Equal(tc.want.ASGID) || !got.VMIDs.Equal(tc.want.VMIDs) || !got.NodePoolID.Equal(tc.want.NodePoolID) {
				t.Errorf("backend_group = %+v, want %+v", got, tc.want)
			}
			if !m.BackendSelectorDrift.Equal(types.BoolValue(tc.wantDrift)) {
				t.Errorf("backend_selector_drift = %v, want %v", m.BackendSelectorDrift, tc.wantDrift)
			}
		})
	}
}

// A read that finds backends the configuration cannot describe says what they are.
func TestLbASG_ReadWarnsAboutAddedBackends(t *testing.T) {
	ctx := context.Background()
	p := &asgUnitPanel{groups: asgUnitGroups(7), backends: []any{asgUnitMachine("member", true)}}
	r := p.resource(t)
	plan, empty := asgLBPlan(t, 7)
	create := resource.CreateResponse{State: empty}
	r.Create(ctx, resource.CreateRequest{Plan: plan}, &create)
	if create.Diagnostics.HasError() {
		t.Fatalf("create: %v", create.Diagnostics)
	}
	p.groups = append(asgUnitGroups(7, 8), map[string]any{"kind": "NODE_POOL", "nodePoolId": 5})
	p.backends = []any{asgUnitMachine("member", true), asgUnitMachine("own", false)}

	read := resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	if read.Diagnostics.HasError() {
		t.Fatalf("read: %v", read.Diagnostics)
	}
	warning := onlyWarning(t, read.Diagnostics, "Load balancer has backends added outside Terraform")
	for _, want := range []string{"42", "auto scaling groups: 7, 8", "node pools: 5", "VMs attached one by one: 1", "next apply",
		"ignore_changes"} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning %q does not say %q", warning, want)
		}
	}

	// A panel that cannot replace the backends is not promised to remove them.
	p.noContract = true
	read = resource.ReadResponse{State: create.State}
	r.Read(ctx, resource.ReadRequest{State: create.State}, &read)
	warning = onlyWarning(t, read.Diagnostics, "Load balancer has backends added outside Terraform")
	for _, want := range []string{"auto scaling groups: 7, 8", "does not confirm that it can replace the backends",
		"apply cannot change this load balancer", "detach the group in the panel", "upgrade the panel"} {
		if !strings.Contains(warning, want) {
			t.Errorf("warning %q does not say %q", warning, want)
		}
	}
	if strings.Contains(warning, "next apply") {
		t.Errorf("warning %q promises an apply that the panel does not allow", warning)
	}
}

// onlyWarning is the detail of the only diagnostic, a warning with that summary.
func onlyWarning(t *testing.T, diags diag.Diagnostics, summary string) string {
	t.Helper()
	if len(diags) != 1 || diags[0].Severity() != diag.SeverityWarning || diags[0].Summary() != summary {
		t.Errorf("diagnostics %v, want one warning %q", diags, summary)
		return ""
	}
	return diags[0].Detail()
}

// A load balancer that the panel holds with other backends than asked for is kept as configured,
// with a warning: an error would taint it and build it again.
func TestLbASG_CreateWarnsWhenThePanelHoldsOtherBackends(t *testing.T) {
	ownVM := tftypes.NewValue(lbVMIDsType, []tftypes.Value{nirStr("own")})
	noVMs := tftypes.NewValue(lbVMIDsType, nil)
	noASG := tftypes.NewValue(tftypes.Number, nil)

	tests := []struct {
		name     string
		vms, asg tftypes.Value
		groups   any
		backends []any
		want     bool // a warning
	}{
		{"as configured", noVMs, nirNum(61), asgUnitGroups(61), []any{asgUnitMachine("member", true)}, false},
		{"the group was detached before the read", noVMs, nirNum(61), asgUnitGroups(), nil, true},
		{"another group is attached too", noVMs, nirNum(61), asgUnitGroups(61, 62), nil, true},
		{"a VM next to the group", noVMs, nirNum(61), asgUnitGroups(61), []any{asgUnitMachine("own", false)}, true},
		{"the panel does not report groups", noVMs, nirNum(61), nil, []any{asgUnitMachine("member", true)}, false},
		{"vm_ids as configured", ownVM, noASG, asgUnitGroups(), []any{asgUnitMachine("own", false)}, false},
		{"a group next to vm_ids", ownVM, noASG, asgUnitGroups(61),
			[]any{asgUnitMachine("own", false), asgUnitMachine("member", true)}, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			p := &asgUnitPanel{groups: tc.groups, backends: tc.backends}
			r := p.resource(t)
			plan, empty := lbUnitPlan(t, tc.vms, tc.asg)
			resp := resource.CreateResponse{State: empty}
			r.Create(context.Background(), resource.CreateRequest{Plan: plan}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("create: %v", resp.Diagnostics)
			}
			if !tc.want {
				if len(resp.Diagnostics) != 0 {
					t.Errorf("unexpected diagnostics: %v", resp.Diagnostics)
				}
			} else {
				warning := onlyWarning(t, resp.Diagnostics, "Load balancer backends differ from the configuration")
				for _, want := range []string{"was created", "terraform plan"} {
					if !strings.Contains(warning, want) {
						t.Errorf("warning %q does not say %q", warning, want)
					}
				}
			}

			var planned, state LbResourceModel
			resp.Diagnostics.Append(plan.Get(context.Background(), &planned)...)
			resp.Diagnostics.Append(resp.State.Get(context.Background(), &state)...)
			if resp.Diagnostics.HasError() {
				t.Fatalf("state: %v", resp.Diagnostics)
			}
			got, want := state.BackendGroup, planned.BackendGroup
			if got == nil || !got.ASGID.Equal(want.ASGID) || !got.VMIDs.Equal(want.VMIDs) || !got.NodePoolID.IsNull() {
				t.Errorf("backend_group = %+v, want the configured %+v", got, want)
			}
		})
	}
}

// asgUnitUpdate updates the load balancer 42, which the state has with vm_ids "own", to a plan that
// differs in its name.
func asgUnitUpdate(t *testing.T, p *asgUnitPanel) (resource.UpdateResponse, LbResourceModel) {
	t.Helper()
	ctx := context.Background()
	r := p.resource(t)
	plan, _ := lbUnitPlan(t, tftypes.NewValue(lbVMIDsType, []tftypes.Value{nirStr("own")}), tftypes.NewValue(tftypes.Number, nil))
	var data LbResourceModel
	if diags := plan.Get(ctx, &data); diags.HasError() {
		t.Fatalf("plan: %v", diags)
	}
	data.ID, data.Source, data.Status = types.Int64Value(42), types.StringValue("FRONTEND"), types.StringValue("SUCCESS")
	data.DateCreated, data.ProxyProtocol = types.StringValue("2026-12-09"), types.BoolValue(false)
	state := tfsdk.State(plan)
	if diags := state.Set(ctx, &data); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	data.Name = types.StringValue("renamed")
	if diags := plan.Set(ctx, &data); diags.HasError() {
		t.Fatalf("plan: %v", diags)
	}
	resp := resource.UpdateResponse{State: state}
	r.Update(ctx, resource.UpdateRequest{Plan: plan, State: state}, &resp)
	var after LbResourceModel
	if diags := resp.State.Get(ctx, &after); diags.HasError() {
		t.Fatalf("state: %v", diags)
	}
	return resp, after
}

// A balancer of VMs alone is configured as before, without asking to replace the groups it has none
// of.
func TestLbASG_UpdateOfAVMBalancerDoesNotAskToReplace(t *testing.T) {
	p := &asgUnitPanel{groups: asgUnitGroups(), backends: []any{asgUnitMachine("own", false)}}
	resp, _ := asgUnitUpdate(t, p)
	if len(resp.Diagnostics) != 0 {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	if len(p.configured) != 1 {
		t.Fatalf("%d configure requests", len(p.configured))
	}
	if _, sent := p.configured[0]["replaceBackendSelectors"]; sent {
		t.Errorf("configure body = %v, want no replaceBackendSelectors", p.configured[0])
	}
}

// A group attached between the read before the configure and the configure stays: the apply fails,
// and the state has what the panel holds, so that the next apply repairs it.
func TestLbASG_UpdateFailsWhenThePanelHoldsOtherBackends(t *testing.T) {
	p := &asgUnitPanel{groups: asgUnitGroups(), backends: []any{asgUnitMachine("own", false)}}
	p.afterConfigure = func() {
		p.groups = asgUnitGroups(61)
		p.backends = []any{asgUnitMachine("own", false), asgUnitMachine("member", true)}
	}
	resp, after := asgUnitUpdate(t, p)

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "Load balancer backends differ from the plan after update" {
		t.Fatalf("diagnostics %v, want the error about the backends", resp.Diagnostics)
	}
	for _, want := range []string{"auto scaling groups: 61", "VMs attached one by one: 1", "terraform plan"} {
		if !strings.Contains(errs[0].Detail(), want) {
			t.Errorf("error %q does not say %q", errs[0].Detail(), want)
		}
	}
	if after.BackendGroup == nil || !after.BackendGroup.ASGID.Equal(types.Int64Value(61)) ||
		!after.BackendSelectorDrift.ValueBool() || after.Name.ValueString() != "asg-lb" {
		t.Errorf("state: name %v, backend_group %+v, drift %v; want what the panel holds",
			after.Name, after.BackendGroup, after.BackendSelectorDrift)
	}
	if after.DateCreated.ValueString() != "2026-12-09" {
		t.Errorf("date_created = %v, want the recorded one", after.DateCreated)
	}
}

// When the read before the change fails, nothing is sent and the state stays.
func TestLbASG_UpdateSendsNothingWhenTheReadFails(t *testing.T) {
	p := &asgUnitPanel{readFails: true}
	resp, after := asgUnitUpdate(t, p)

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "Unable to update load balancer" {
		t.Fatalf("diagnostics %v, want one update error", resp.Diagnostics)
	}
	for _, want := range []string{"the panel cannot read it", "The load balancer was not changed."} {
		if !strings.Contains(errs[0].Detail(), want) {
			t.Errorf("error %q does not say %q", errs[0].Detail(), want)
		}
	}
	if len(p.configured) != 0 {
		t.Errorf("configured: %v", p.configured)
	}
	if after.Name.ValueString() != "asg-lb" {
		t.Errorf("state name = %v, want the recorded one", after.Name)
	}
}

// A group attached in the panel is enough to need the confirmation, though neither the state nor the
// plan has it.
func TestLbASG_UpdateNeedsConfirmationForAnAttachedGroup(t *testing.T) {
	p := &asgUnitPanel{groups: asgUnitGroups(61), noContract: true, backends: []any{asgUnitMachine("own", false)}}
	resp, after := asgUnitUpdate(t, p)

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "The panel did not confirm backend replacement" {
		t.Fatalf("diagnostics %v, want the error about the confirmation", resp.Diagnostics)
	}
	if len(p.configured) != 0 {
		t.Errorf("configured: %v", p.configured)
	}
	if after.Name.ValueString() != "asg-lb" {
		t.Errorf("state name = %v, want the recorded one", after.Name)
	}
}

// A planned block that names no single backend is one that ignore_changes took, in whole or in part,
// from the state: the change of a VM or auto scaling group load balancer is refused before anything is
// sent, and the state keeps what it has. A node pool load balancer sends no backends, so its block does
// not matter.
func TestLbASG_UpdateOfABlockWithoutASingleBackend(t *testing.T) {
	ownVM := types.SetValueMust(types.StringType, []attr.Value{types.StringValue("own")})
	noVMs := types.SetNull(types.StringType)
	both := &LbBackendGroupModel{VMIDs: ownVM, NodePoolID: types.Int64Null(), ASGID: types.Int64Value(61)}
	none := &LbBackendGroupModel{VMIDs: noVMs, NodePoolID: types.Int64Null(), ASGID: types.Int64Null()}
	vms := &LbBackendGroupModel{VMIDs: ownVM, NodePoolID: types.Int64Null(), ASGID: types.Int64Null()}
	asg := &LbBackendGroupModel{VMIDs: noVMs, NodePoolID: types.Int64Null(), ASGID: types.Int64Value(61)}

	for _, tc := range []struct {
		name, source string
		group        *LbBackendGroupModel // in the state
		planned      *LbBackendGroupModel // nil: as in the state
		refused      bool
	}{
		{"asg_id and vm_ids", "FRONTEND", both, nil, true},
		{"none of the three", "FRONTEND", none, nil, true},
		{"legacy balancer without a source", "", both, nil, true},
		{"ignored asg_id next to configured vm_ids", "FRONTEND", asg, both, true},
		{"ignored vm_ids, none configured next to a group", "FRONTEND", asg, none, true},
		{"ignored vm_ids next to configured asg_id", "FRONTEND", vms, both, true},
		{"node pool balancer without a known pool", "CCM", none, nil, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := context.Background()
			p := &asgUnitPanel{groups: asgUnitGroups(), source: tc.source}
			r := p.resource(t)
			plan, _ := lbUnitPlan(t, tftypes.NewValue(lbVMIDsType, nil), nirNum(61))
			var data LbResourceModel
			if diags := plan.Get(ctx, &data); diags.HasError() {
				t.Fatalf("plan: %v", diags)
			}
			data.ID, data.Source, data.Status = types.Int64Value(42), types.StringValue(tc.source), types.StringValue("SUCCESS")
			data.DateCreated, data.ProxyProtocol = types.StringValue("2026-12-09"), types.BoolValue(false)
			data.BackendGroup, data.BackendSelectorDrift = tc.group, types.BoolValue(tc.refused)
			state := tfsdk.State(plan)
			if diags := state.Set(ctx, &data); diags.HasError() {
				t.Fatalf("state: %v", diags)
			}
			data.Name = types.StringValue("renamed")
			if tc.planned != nil {
				data.BackendGroup = tc.planned
			}
			if diags := plan.Set(ctx, &data); diags.HasError() {
				t.Fatalf("plan: %v", diags)
			}
			resp := resource.UpdateResponse{State: state}
			r.Update(ctx, resource.UpdateRequest{Plan: plan, State: state}, &resp)

			if !tc.refused {
				if resp.Diagnostics.HasError() || len(p.configured) != 1 {
					t.Errorf("diagnostics %v, %d configures; want the change to be sent", resp.Diagnostics, len(p.configured))
				}
				return
			}
			errs := resp.Diagnostics.Errors()
			if len(errs) != 1 || errs[0].Summary() != "backend_group does not describe the backends in the panel" {
				t.Fatalf("diagnostics %v, want the refusal of the block", resp.Diagnostics)
			}
			for _, want := range []string{"lifecycle ignore_changes", "Remove backend_group from ignore_changes"} {
				if !strings.Contains(errs[0].Detail(), want) {
					t.Errorf("error %q does not say %q", errs[0].Detail(), want)
				}
			}
			// A removal in the panel does not clear every such block: a VM removed there leaves an empty
			// vm_ids in the state, which still counts next to asg_id.
			if strings.Contains(errs[0].Detail(), "in the panel, or") {
				t.Errorf("error %q offers a removal in the panel", errs[0].Detail())
			}
			if len(p.configured) != 0 {
				t.Errorf("configured: %v", p.configured)
			}
			if !resp.State.Raw.Equal(state.Raw) {
				t.Errorf("state %v, want the recorded one", resp.State.Raw)
			}
		})
	}
}
