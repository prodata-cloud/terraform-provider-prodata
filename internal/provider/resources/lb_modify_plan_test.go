package resources

import (
	"context"
	"maps"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

var (
	lbVMIDsType = tftypes.Set{ElementType: tftypes.String}

	lbGroupType = tftypes.Object{AttributeTypes: map[string]tftypes.Type{
		"vm_ids":       lbVMIDsType,
		"node_pool_id": tftypes.Number,
		"asg_id":       tftypes.Number,
	}}
)

// lbGroup is backend_group as Terraform hands it over: whole says whether the block is absent
// (cfgNull), present (cfgKnown, then vms, pool and asg describe its three attributes) or unknown
// as a whole (cfgUnknown) — a conditional on a value known only after apply.
type lbGroup struct {
	whole, vms, pool, asg int
}

func lbBlock(vms, pool int) lbGroup { return lbGroup{whole: cfgKnown, vms: vms, pool: pool} }

// lbASGBlock is a backend_group that names an auto scaling group, or neither it nor anything else.
func lbASGBlock(asg int) lbGroup {
	return lbGroup{whole: cfgKnown, vms: cfgNull, pool: cfgNull, asg: asg}
}

var lbUnknownBlock = lbGroup{whole: cfgUnknown}

func (g lbGroup) raw() tftypes.Value {
	switch g.whole {
	case cfgNull:
		return tftypes.NewValue(lbGroupType, nil)
	case cfgUnknown:
		return tftypes.NewValue(lbGroupType, tftypes.UnknownValue)
	}
	vms := tftypes.NewValue(lbVMIDsType, nil)
	switch g.vms {
	case cfgKnown:
		vms = tftypes.NewValue(lbVMIDsType, []tftypes.Value{nirStr("vm-1")})
	case cfgUnknown:
		vms = tftypes.NewValue(lbVMIDsType, tftypes.UnknownValue)
	}
	return tftypes.NewValue(lbGroupType, map[string]tftypes.Value{
		"vm_ids":       vms,
		"node_pool_id": poolIDCfg(g.pool),
		"asg_id":       asgIDCfg(g.asg),
	})
}

func asgIDCfg(kind int) tftypes.Value {
	switch kind {
	case cfgKnown:
		return nirNum(61)
	case cfgUnknown:
		return nirNumUnknown()
	}
	return tftypes.NewValue(tftypes.Number, nil)
}

func poolIDCfg(kind int) tftypes.Value {
	switch kind {
	case cfgKnown:
		return nirNum(5)
	case cfgUnknown:
		return nirNumUnknown()
	}
	return tftypes.NewValue(tftypes.Number, nil)
}

func descriptionCfg(kind int) tftypes.Value {
	switch kind {
	case cfgKnown:
		return nirStr("my own description")
	case cfgUnknown:
		return nirStrUnknown()
	}
	return nirStrNull()
}

func lbObjType(t *testing.T) (tftypes.Object, schema.Schema) {
	t.Helper()
	var resp resource.SchemaResponse
	NewLbResource().Schema(context.Background(), resource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema: %v", resp.Diagnostics)
	}
	obj, ok := resp.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	return obj, resp.Schema
}

// lbRaw builds a load balancer object in which every attribute is null except those in set.
func lbRaw(t *testing.T, set map[string]tftypes.Value) tftypes.Value {
	t.Helper()
	obj, _ := lbObjType(t)
	vals := make(map[string]tftypes.Value, len(obj.AttributeTypes))
	for k, typ := range obj.AttributeTypes {
		vals[k] = tftypes.NewValue(typ, nil)
	}
	for k, v := range set {
		if _, ok := vals[k]; !ok {
			t.Fatalf("unknown attribute %q", k)
		}
		vals[k] = v
	}
	return tftypes.NewValue(obj, vals)
}

// lbPlan is what the plan and the configuration carry for the attributes ModifyPlan reads.
type lbPlan struct {
	group       lbGroup
	description int  // the configuration: cfgNull / cfgKnown / cfgUnknown
	portUnknown bool // port is unknown as a whole

	// carriedDescription is a description the plan has but the configuration does not: on an
	// update plan the provider carries the panel's value over from state (UseStateForUnknown).
	carriedDescription string

	// recorded is what an existing balancer has in the state besides backend_group, and an update
	// plan carries over; changed is what the plan has instead.
	recorded, changed map[string]tftypes.Value
}

// runLbModifyPlan runs LbResource.ModifyPlan with the plan equal to the configuration, except
// for carriedDescription, recorded and changed. A nil state is a create plan.
func runLbModifyPlan(t *testing.T, state *lbGroup, plan lbPlan) resource.ModifyPlanResponse {
	t.Helper()
	obj, sch := lbObjType(t)
	configured := map[string]tftypes.Value{
		"description":   descriptionCfg(plan.description),
		"backend_group": plan.group.raw(),
	}
	if plan.portUnknown {
		configured["port"] = tftypes.NewValue(obj.AttributeTypes["port"], tftypes.UnknownValue)
	}
	configRaw := lbRaw(t, configured)

	planned := maps.Clone(configured)
	if plan.carriedDescription != "" {
		planned["description"] = nirStr(plan.carriedDescription)
	}
	maps.Copy(planned, plan.recorded)
	maps.Copy(planned, plan.changed)
	planRaw := lbRaw(t, planned)

	stateRaw := tftypes.NewValue(obj, nil)
	if state != nil {
		recorded := map[string]tftypes.Value{"backend_group": state.raw()}
		maps.Copy(recorded, plan.recorded)
		stateRaw = lbRaw(t, recorded)
	}
	req := resource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: configRaw},
		Plan:   tfsdk.Plan{Schema: sch, Raw: planRaw},
		State:  tfsdk.State{Schema: sch, Raw: stateRaw},
	}
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: sch, Raw: planRaw}}
	(&LbResource{}).ModifyPlan(context.Background(), req, &resp)
	return resp
}

// A balancer in node-pool (CCM) mode must not carry a description. The pool of a balancer
// created together with its pool is not known at plan time, but that does not make the
// balancer any less a CCM one — unless the other mode is in use, or nothing can be told yet.
func TestLbModifyPlan_CCMDescription(t *testing.T) {
	const wantErr = "description not configurable for CCM load balancers"
	descPath := path.Root("description")

	tests := []struct {
		name string
		plan lbPlan
		want string // error summary; "" = plan accepted
	}{
		{"vm_ids with description", lbPlan{group: lbBlock(cfgKnown, cfgNull), description: cfgKnown}, ""},
		{"known pool with description", lbPlan{group: lbBlock(cfgNull, cfgKnown), description: cfgKnown}, wantErr},
		{"known pool without description", lbPlan{group: lbBlock(cfgNull, cfgKnown)}, ""},

		// node_pool_id known only after apply
		{"pool unknown, vm_ids absent, description set",
			lbPlan{group: lbBlock(cfgNull, cfgUnknown), description: cfgKnown}, wantErr},
		{"pool unknown, vm_ids absent, no description", lbPlan{group: lbBlock(cfgNull, cfgUnknown)}, ""},
		{"pool unknown, vm_ids absent, description unknown",
			lbPlan{group: lbBlock(cfgNull, cfgUnknown), description: cfgUnknown}, ""},
		{"pool unknown, vm_ids set, description set",
			lbPlan{group: lbBlock(cfgKnown, cfgUnknown), description: cfgKnown}, ""},

		// vm_ids known only after apply
		{"vm_ids unknown, pool absent, description set",
			lbPlan{group: lbBlock(cfgUnknown, cfgNull), description: cfgKnown}, ""},
		{"vm_ids unknown, pool known, description set",
			lbPlan{group: lbBlock(cfgUnknown, cfgKnown), description: cfgKnown}, wantErr},

		// nothing can be told
		{"backend_group absent, description set", lbPlan{group: lbGroup{}, description: cfgKnown}, ""},
		{"both modes unknown, description set",
			lbPlan{group: lbBlock(cfgUnknown, cfgUnknown), description: cfgKnown}, ""},
		{"backend_group unknown as a whole, description set",
			lbPlan{group: lbUnknownBlock, description: cfgKnown}, ""},
		{"backend_group unknown as a whole, port unknown as a whole",
			lbPlan{group: lbUnknownBlock, description: cfgKnown, portUnknown: true}, ""},
		{"port unknown as a whole next to a CCM balancer",
			lbPlan{group: lbBlock(cfgNull, cfgKnown), description: cfgKnown, portUnknown: true}, wantErr},
		{"port unknown as a whole next to a vm_ids balancer",
			lbPlan{group: lbBlock(cfgKnown, cfgNull), portUnknown: true}, ""},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := runLbModifyPlan(t, nil, tc.plan)
			assertValidateDiags(t, resp.Diagnostics, tc.want, descPath)
		})
	}
}

// The rule is about what the user wrote. On an update plan of a CCM balancer the plan carries
// the panel's "CCM: <name>" over from state although the configuration has no description;
// reading it from the plan would reject every plan of such a balancer.
func TestLbModifyPlan_CCMDescriptionIsReadFromConfig(t *testing.T) {
	const wantErr = "description not configurable for CCM load balancers"
	poolMode := lbBlock(cfgNull, cfgKnown)

	tests := []struct {
		name string
		plan lbPlan
		want string // error summary; "" = plan accepted
	}{
		{"carried over from state, none configured",
			lbPlan{group: poolMode, carriedDescription: "CCM: lb-1"}, ""},
		{"carried over from state, pool known after apply",
			lbPlan{group: lbBlock(cfgNull, cfgUnknown), carriedDescription: "CCM: lb-1"}, ""},
		{"configured on an existing CCM balancer", lbPlan{group: poolMode, description: cfgKnown}, wantErr},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := runLbModifyPlan(t, &poolMode, tc.plan)
			assertValidateDiags(t, resp.Diagnostics, tc.want, path.Root("description"))
		})
	}
}

// A switch between the two modes replaces the balancer; a change within one mode is an
// ordinary update. A mode that is not known yet counts only when the other is known absent.
func TestLbModifyPlan_ModeSwitch(t *testing.T) {
	vmMode := lbBlock(cfgKnown, cfgNull)
	poolMode := lbBlock(cfgNull, cfgKnown)

	tests := []struct {
		name        string
		state       lbGroup
		plan        lbGroup
		wantReplace bool
	}{
		{"vm_ids to pool", vmMode, poolMode, true},
		{"pool to vm_ids", poolMode, vmMode, true},
		{"vm_ids to vm_ids", vmMode, vmMode, false},
		{"pool to pool", poolMode, poolMode, false},

		{"vm_ids to a pool known after apply", vmMode, lbBlock(cfgNull, cfgUnknown), true},
		{"pool to vm_ids known after apply", poolMode, lbBlock(cfgUnknown, cfgNull), true},
		{"pool to a pool known after apply", poolMode, lbBlock(cfgNull, cfgUnknown), false},
		{"vm_ids to vm_ids known after apply", vmMode, lbBlock(cfgUnknown, cfgNull), false},
		{"vm_ids to vm_ids next to a pool known after apply", vmMode, lbBlock(cfgKnown, cfgUnknown), false},

		{"vm_ids to both unknown", vmMode, lbBlock(cfgUnknown, cfgUnknown), false},
		{"no backend_group in state to a pool", lbGroup{}, poolMode, false},
		{"pool to no backend_group", poolMode, lbGroup{}, false},
		{"pool to backend_group unknown as a whole", poolMode, lbUnknownBlock, false},
		{"vm_ids to backend_group unknown as a whole", vmMode, lbUnknownBlock, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			resp := runLbModifyPlan(t, &tc.state, lbPlan{group: tc.plan})
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			replace := false
			for _, p := range resp.RequiresReplace {
				if p.Equal(path.Root("backend_group")) {
					replace = true
				}
			}
			if replace != tc.wantReplace {
				t.Errorf("RequiresReplace = %v, want backend_group replace = %v", resp.RequiresReplace, tc.wantReplace)
			}
		})
	}
}

// The status after a change in place is SUCCESS, whatever it was: a status recorded as anything
// else is not promised by the plan. A plan that configures nothing keeps it.
func TestLbModifyPlan_StatusOfAnUpdate(t *testing.T) {
	vmMode := lbBlock(cfgKnown, cfgNull)
	rename := map[string]tftypes.Value{"name": nirStr("other")}

	tests := []struct {
		name        string
		status      string // recorded; "" = none
		plan        lbGroup
		changed     map[string]tftypes.Value
		wantUnknown bool
	}{
		{"no difference", "PROCESSING", vmMode, nil, false},
		{"only keep_public_ip_on_destroy", "PROCESSING", vmMode,
			map[string]tftypes.Value{"keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, true)}, false},
		{"replacement", "PROCESSING", lbBlock(cfgNull, cfgKnown), rename, false},
		{"change from PROCESSING", "PROCESSING", vmMode, rename, true},
		{"change from FAIL", "FAIL", vmMode, rename, true},
		{"change from SUCCESS", "SUCCESS", vmMode, rename, false},
		{"change with no status recorded", "", vmMode, rename, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorded := map[string]tftypes.Value{
				"name":                      nirStr("lb-1"),
				"keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, false),
			}
			if tc.status != "" {
				recorded["status"] = nirStr(tc.status)
			}
			resp := runLbModifyPlan(t, &vmMode, lbPlan{group: tc.plan, recorded: recorded, changed: tc.changed})
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			var status types.String
			if diags := resp.Plan.GetAttribute(context.Background(), path.Root("status"), &status); diags.HasError() {
				t.Fatalf("status: %v", diags)
			}
			if status.IsUnknown() != tc.wantUnknown {
				t.Errorf("planned status = %v, want unknown = %v", status, tc.wantUnknown)
			}
		})
	}
}

func replacesBackendGroup(resp resource.ModifyPlanResponse) bool {
	for _, p := range resp.RequiresReplace {
		if p.Equal(path.Root("backend_group")) {
			return true
		}
	}
	return false
}

// An auto scaling group and VMs are one kind of load balancer: a switch between them is an ordinary
// update. A node pool is the other kind: a switch to or from it replaces the balancer.
func TestLbModifyPlan_ASGModeSwitch(t *testing.T) {
	vmMode := lbBlock(cfgKnown, cfgNull)
	poolMode := lbBlock(cfgNull, cfgKnown)
	asgMode := lbASGBlock(cfgKnown)
	asgLater := lbASGBlock(cfgUnknown)
	imported := lbASGBlock(cfgNull) // an imported pool balancer: the panel does not report the pool

	tests := []struct {
		name        string
		source      string // recorded
		state, plan lbGroup
		wantReplace bool
	}{
		{"asg_id to pool", "FRONTEND", asgMode, poolMode, true},
		{"asg_id to a pool known after apply", "FRONTEND", asgMode, lbBlock(cfgNull, cfgUnknown), true},
		{"pool to asg_id", "CCM", poolMode, asgMode, true},
		{"pool to an asg_id known after apply", "CCM", poolMode, asgLater, true},
		{"imported pool balancer to asg_id", "CCM", imported, asgMode, true},
		{"imported pool balancer to an asg_id known after apply", "CCM", imported, asgLater, true},
		{"imported pool balancer keeps its pool", "CCM", imported, poolMode, false},
		{"imported pool balancer to vm_ids", "CCM", imported, vmMode, false},

		{"vm_ids to asg_id", "FRONTEND", vmMode, asgMode, false},
		{"vm_ids to an asg_id known after apply", "FRONTEND", vmMode, asgLater, false},
		{"asg_id to vm_ids", "FRONTEND", asgMode, vmMode, false},
		{"asg_id to vm_ids known after apply", "FRONTEND", asgMode, lbBlock(cfgUnknown, cfgNull), false},
		{"asg_id to an asg_id known after apply", "FRONTEND", asgMode, asgLater, false},
		{"legacy balancer without a source to asg_id", "", vmMode, asgMode, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorded := map[string]tftypes.Value{"source": nirStr(tc.source)}
			resp := runLbModifyPlan(t, &tc.state, lbPlan{group: tc.plan, recorded: recorded})
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			if got := replacesBackendGroup(resp); got != tc.wantReplace {
				t.Errorf("RequiresReplace = %v, want backend_group replace = %v", resp.RequiresReplace, tc.wantReplace)
			}
		})
	}
}

// Backends that the configuration cannot describe are planned to be gone, which makes a difference
// where the configuration alone would show none. The status rule sees that difference.
func TestLbModifyPlan_BackendSelectorDrift(t *testing.T) {
	asgMode := lbASGBlock(cfgKnown)

	tests := []struct {
		name        string
		drift       bool // recorded
		status      string
		wantUnknown bool // status
	}{
		{"recorded as true", true, "SUCCESS", false},
		{"recorded as true on a balancer in PROCESSING", true, "PROCESSING", true},
		{"recorded as false", false, "PROCESSING", false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorded := map[string]tftypes.Value{
				"source":                 nirStr("FRONTEND"),
				"status":                 nirStr(tc.status),
				"backend_selector_drift": tftypes.NewValue(tftypes.Bool, tc.drift),
			}
			resp := runLbModifyPlan(t, &asgMode, lbPlan{group: asgMode, recorded: recorded})
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			var drift types.Bool
			var status types.String
			resp.Diagnostics.Append(resp.Plan.GetAttribute(context.Background(), path.Root("backend_selector_drift"), &drift)...)
			resp.Diagnostics.Append(resp.Plan.GetAttribute(context.Background(), path.Root("status"), &status)...)
			if resp.Diagnostics.HasError() {
				t.Fatalf("plan: %v", resp.Diagnostics)
			}
			if !drift.Equal(types.BoolValue(false)) {
				t.Errorf("planned backend_selector_drift = %v, want false", drift)
			}
			if status.IsUnknown() != tc.wantUnknown {
				t.Errorf("planned status = %v, want unknown = %v", status, tc.wantUnknown)
			}
		})
	}
}

// A block that the plan keeps from the state and that names no single backend is not refused here:
// ModifyPlan sees a destroy and a replacement as it sees a change in place. It only leaves the drift
// as it is, so that the block plans nothing by itself.
func TestLbModifyPlan_BackendGroupKeptFromState(t *testing.T) {
	both := lbGroup{whole: cfgKnown, vms: cfgKnown, pool: cfgNull, asg: cfgKnown}
	none := lbASGBlock(cfgNull)
	rename := map[string]tftypes.Value{"name": nirStr("other")}

	tests := []struct {
		name        string
		source      string // recorded
		state, plan lbGroup
		changed     map[string]tftypes.Value
		wantDrift   bool
	}{
		{"asg_id and vm_ids", "FRONTEND", both, both, rename, true},
		{"none of the three", "FRONTEND", none, none, rename, true},
		{"legacy balancer without a source", "", both, both, rename, true},
		{"no change", "FRONTEND", both, both, nil, true},
		{"another block in the configuration", "FRONTEND", both, lbBlock(cfgKnown, cfgNull), rename, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			recorded := map[string]tftypes.Value{
				"source":                 nirStr(tc.source),
				"name":                   nirStr("lb-1"),
				"type":                   nirStr("external"),
				"backend_selector_drift": tftypes.NewValue(tftypes.Bool, true),
			}
			resp := runLbModifyPlan(t, &tc.state, lbPlan{group: tc.plan, recorded: recorded, changed: tc.changed})
			assertValidateDiags(t, resp.Diagnostics, "", path.Root("backend_group"))
			var drift types.Bool
			if diags := resp.Plan.GetAttribute(context.Background(), path.Root("backend_selector_drift"), &drift); diags.HasError() {
				t.Fatalf("plan: %v", diags)
			}
			if !drift.Equal(types.BoolValue(tc.wantDrift)) {
				t.Errorf("planned backend_selector_drift = %v, want %t", drift, tc.wantDrift)
			}
		})
	}
}

// A destroy plan has nothing to check.
func TestLbModifyPlan_destroyUntouched(t *testing.T) {
	obj, sch := lbObjType(t)
	state := lbRaw(t, map[string]tftypes.Value{"backend_group": lbBlock(cfgNull, cfgKnown).raw()})
	null := tftypes.NewValue(obj, nil)
	req := resource.ModifyPlanRequest{
		Config: tfsdk.Config{Schema: sch, Raw: null},
		Plan:   tfsdk.Plan{Schema: sch, Raw: null},
		State:  tfsdk.State{Schema: sch, Raw: state},
	}
	resp := resource.ModifyPlanResponse{Plan: tfsdk.Plan{Schema: sch, Raw: null}}
	(&LbResource{}).ModifyPlan(context.Background(), req, &resp)
	if len(resp.Diagnostics) != 0 || len(resp.RequiresReplace) != 0 {
		t.Errorf("destroy plan: diagnostics %v, RequiresReplace %v", resp.Diagnostics, resp.RequiresReplace)
	}
}

// backendMode over every combination of vm_ids and node_pool_id being unset, set or not known yet.
func TestLbBackendMode_unknownValues(t *testing.T) {
	vms := func(kind int) types.Set {
		switch kind {
		case cfgKnown:
			return types.SetValueMust(types.StringType, []attr.Value{types.StringValue("vm-1")})
		case cfgUnknown:
			return types.SetUnknown(types.StringType)
		}
		return types.SetNull(types.StringType)
	}
	pool := func(kind int) types.Int64 {
		switch kind {
		case cfgKnown:
			return types.Int64Value(5)
		case cfgUnknown:
			return types.Int64Unknown()
		}
		return types.Int64Null()
	}

	tests := []struct {
		name              string
		vms, pool         int
		wantVMs, wantPool bool
	}{
		{"neither", cfgNull, cfgNull, false, false},
		{"vm_ids", cfgKnown, cfgNull, true, false},
		{"pool", cfgNull, cfgKnown, false, true},
		{"both set", cfgKnown, cfgKnown, true, true},

		{"pool unknown, vm_ids absent", cfgNull, cfgUnknown, false, true},
		{"pool unknown, vm_ids set", cfgKnown, cfgUnknown, true, false},
		{"vm_ids unknown, pool absent", cfgUnknown, cfgNull, true, false},
		{"vm_ids unknown, pool set", cfgUnknown, cfgKnown, false, true},
		{"both unknown", cfgUnknown, cfgUnknown, false, false},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotVMs, gotPool := backendMode(&LbBackendGroupModel{VMIDs: vms(tc.vms), NodePoolID: pool(tc.pool), ASGID: types.Int64Null()})
			if gotVMs != tc.wantVMs || gotPool != tc.wantPool {
				t.Errorf("backendMode = (%v,%v), want (%v,%v)", gotVMs, gotPool, tc.wantVMs, tc.wantPool)
			}
		})
	}
}

// asg_id counts as vm_ids does: the first answer of backendMode means VMs or an auto scaling group.
func TestLbBackendMode_asg(t *testing.T) {
	num := func(kind int) types.Int64 {
		switch kind {
		case cfgKnown:
			return types.Int64Value(5)
		case cfgUnknown:
			return types.Int64Unknown()
		}
		return types.Int64Null()
	}
	tests := []struct {
		name              string
		asg, pool         int
		wantVMs, wantPool bool
	}{
		{"asg_id", cfgKnown, cfgNull, true, false},
		{"asg_id unknown, pool absent", cfgUnknown, cfgNull, true, false},
		{"asg_id unknown, pool set", cfgUnknown, cfgKnown, false, true},
		{"pool unknown, asg_id set", cfgKnown, cfgUnknown, true, false},
		{"pool unknown, asg_id unknown", cfgUnknown, cfgUnknown, false, false},
		{"asg_id set, pool set", cfgKnown, cfgKnown, true, true},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			gotVMs, gotPool := backendMode(&LbBackendGroupModel{VMIDs: types.SetNull(types.StringType), NodePoolID: num(tc.pool), ASGID: num(tc.asg)})
			if gotVMs != tc.wantVMs || gotPool != tc.wantPool {
				t.Errorf("backendMode = (%v,%v), want (%v,%v)", gotVMs, gotPool, tc.wantVMs, tc.wantPool)
			}
		})
	}
}
