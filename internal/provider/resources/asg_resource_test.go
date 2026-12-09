package resources

import (
	"context"
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// asgPanel is a minimal panel-main for one auto scaling group, id 61.
type asgPanel struct {
	mu       sync.Mutex
	group    map[string]any // nil: no group
	policy   map[string]any // nil: no policy
	userData string
	bodies   []string // "METHOD path body" of every write
	drains   int      // GETs that still find a deleting group
	// foreignNetwork makes network 7 belong to another project.
	foreignNetwork bool
}

func (p *asgPanel) client(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		var body map[string]any
		if r.Method != http.MethodGet {
			raw := new(strings.Builder)
			_ = json.NewDecoder(r.Body).Decode(&body)
			b, _ := json.Marshal(body)
			raw.Write(b)
			p.bodies = append(p.bodies, r.Method+" "+r.URL.Path+" "+raw.String())
		}
		if r.URL.Query().Get("projectTag") != "proj" {
			t.Errorf("%s %s without ?projectTag=proj", r.Method, r.URL.RequestURI())
		}
		ok := func(v any) {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v})
		}
		notFound := func() {
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":789,"message":"Auto scaling group not found"}]}`))
		}
		const base = "/panel-main/api/v2/auto-scaling-groups"
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base:
			tmpl, _ := body["memberTemplate"].(map[string]any)
			if s, _ := tmpl["userData"].(string); s != "" {
				p.userData = s
			}
			delete(tmpl, "userData")
			p.group = map[string]any{"id": 61, "name": body["name"], "status": "ACTIVE", "region": "TEST", "localNetworkId": body["localNetworkId"],
				"imageId": body["imageId"], "minSize": body["minSize"], "maxSize": body["maxSize"], "desiredSize": body["minSize"],
				"currentSize": 0, "memberTemplate": tmpl, "hasUserData": p.userData != "", "templateVersion": 1, "dateCreated": "2026-12-09T10:00:00"}
			if d, ok := body["desiredSize"]; ok {
				p.group["desiredSize"] = d
			}
			if pol, ok := body["scalingPolicy"].(map[string]any); ok {
				p.policy = map[string]any{"targetPercent": pol["targetPercent"], "cooldownSeconds": 300, "warmupSeconds": 120, "enabled": pol["enabled"]}
			}
			ok(p.group)
		case r.Method == http.MethodGet && r.URL.Path == "/panel-main/api/v2/local-networks/7":
			if r.URL.Query().Get("region") != "TEST" {
				t.Errorf("network check without the region: %s", r.URL.RequestURI())
			}
			if p.foreignNetwork {
				w.Header().Set("Content-Type", "application/json")
				w.WriteHeader(http.StatusNotFound)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":703,"message":"not found"}]}`))
				return
			}
			ok(map[string]any{"id": 7, "name": "app", "cidr": "10.0.0.0/24", "gateway": "10.0.0.1"})
		case p.group == nil:
			notFound()
		case r.Method == http.MethodGet && r.URL.Path == base+"/61":
			if p.group["status"] == "DELETING" {
				if p.drains == 0 {
					p.group = nil
					notFound()
					return
				}
				p.drains--
			}
			ok(p.group)
		case r.Method == http.MethodPatch && r.URL.Path == base+"/61":
			for _, k := range []string{"name", "description", "minSize", "maxSize", "desiredSize"} {
				if v, set := body[k]; set {
					p.group[k] = v
				}
			}
			// The panel pulls desired into the new range (AsgService.updateAsg, Math.clamp).
			num := func(k string) float64 {
				switch v := p.group[k].(type) {
				case float64:
					return v
				case int:
					return float64(v)
				}
				return 0
			}
			p.group["desiredSize"] = min(max(num("desiredSize"), num("minSize")), num("maxSize"))
			if tmpl, set := body["memberTemplate"].(map[string]any); set {
				if s, isStr := tmpl["userData"].(string); isStr {
					p.userData = s
				}
				delete(tmpl, "userData")
				p.group["memberTemplate"] = tmpl
				p.group["hasUserData"] = p.userData != ""
				if v, isInt := p.group["templateVersion"].(int); isInt {
					p.group["templateVersion"] = v + 1
				}
			}
			ok(p.group)
		case r.Method == http.MethodDelete && r.URL.Path == base+"/61":
			p.group["status"] = "DELETING"
			ok(nil)
		case r.URL.Path == base+"/61/scaling-policy":
			switch r.Method {
			case http.MethodGet:
				ok(p.policy)
			case http.MethodPut:
				p.policy = map[string]any{"targetPercent": body["targetPercent"], "cooldownSeconds": 300, "warmupSeconds": 120, "enabled": body["enabled"]}
				if v, set := body["cooldownSeconds"]; set {
					p.policy["cooldownSeconds"] = v
				}
				ok(p.policy)
			case http.MethodDelete:
				p.policy = nil
				ok(nil)
			}
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func asgSchemaType(t *testing.T) (tftypes.Object, resource.SchemaResponse) {
	t.Helper()
	var sr resource.SchemaResponse
	(&AsgResource{}).Schema(context.Background(), resource.SchemaRequest{}, &sr)
	typ, ok := sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	return typ, sr
}

type asgCfg struct {
	cpu, desired, policyTarget int64
	userData, description      string
	policy                     bool
}

func asgPlan(t *testing.T, c asgCfg) (tftypes.Value, resource.SchemaResponse) {
	t.Helper()
	typ, sr := asgSchemaType(t)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	str := func(s string) tftypes.Value {
		if s == "" {
			return tftypes.NewValue(tftypes.String, nil)
		}
		return tftypes.NewValue(tftypes.String, s)
	}
	unknownInt := tftypes.NewValue(tftypes.Number, tftypes.UnknownValue)
	for _, k := range []string{"id", "current_size", "template_version"} {
		vals[k] = unknownInt
	}
	for _, k := range []string{"status", "config_error_reason", "date_created", "region", "project_tag"} {
		vals[k] = tftypes.NewValue(tftypes.String, tftypes.UnknownValue)
	}
	vals["has_user_data"] = tftypes.NewValue(tftypes.Bool, tftypes.UnknownValue)
	vals["name"], vals["image_id"], vals["network_id"] = str("web"), nirNum(5), nirNum(7)
	vals["description"] = str(c.description)
	vals["min_size"], vals["max_size"] = nirNum(1), nirNum(4)
	vals["desired_size"] = unknownInt
	if c.desired > 0 {
		vals["desired_size"] = nirNum(c.desired)
	}
	tt, ok := typ.AttributeTypes["member_template"].(tftypes.Object)
	if !ok {
		t.Fatal("member_template is not an object")
	}
	vals["member_template"] = tftypes.NewValue(tt, map[string]tftypes.Value{
		"cpu_cores": nirNum(c.cpu), "ram": nirNum(2), "disk_size": nirNum(20), "disk_type": str("SSD"),
		"ssh_public_key": str(""), "user_data": str(c.userData), "dns": str(""), "description": str(""),
		"security_group_id": tftypes.NewValue(tftypes.Number, nil), "extra_disk_size": tftypes.NewValue(tftypes.Number, nil)})
	if c.policy {
		pt, ok := typ.AttributeTypes["scaling_policy"].(tftypes.Object)
		if !ok {
			t.Fatal("scaling_policy is not an object")
		}
		vals["scaling_policy"] = tftypes.NewValue(pt, map[string]tftypes.Value{"target_percent": nirNum(c.policyTarget),
			"cooldown_seconds": unknownInt, "warmup_seconds": unknownInt, "enabled": tftypes.NewValue(tftypes.Bool, true)})
	}
	return tftypes.NewValue(typ, vals), sr
}

func asgCreate(t *testing.T, r *AsgResource, c asgCfg) tfsdk.State {
	t.Helper()
	plan, sr := asgPlan(t, c)
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(plan.Type(), nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("create: %v", resp.Diagnostics)
	}
	return resp.State
}

func asgModel(t *testing.T, st tfsdk.State) asgResourceModel {
	t.Helper()
	var m asgResourceModel
	if d := st.Get(context.Background(), &m); d.HasError() {
		t.Fatal(d)
	}
	return m
}

func TestAsgCreate_StateIsWhatThePanelHolds(t *testing.T) {
	p := &asgPanel{}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2, userData: "#cloud-config", policy: true, policyTarget: 60})
	m := asgModel(t, st)
	if m.ID.ValueInt64() != 61 || m.DesiredSize.ValueInt64() != 1 || m.Status.ValueString() != "ACTIVE" || !m.HasUserData.ValueBool() ||
		m.MemberTemplate.UserData.ValueString() != "#cloud-config" || m.ScalingPolicy == nil || m.ScalingPolicy.CooldownSeconds.ValueInt64() != 300 {
		t.Errorf("state: %+v template %+v policy %+v", m, m.MemberTemplate, m.ScalingPolicy)
	}
	if m.Region.ValueString() != "TEST" || m.ProjectTag.ValueString() != "proj" {
		t.Errorf("scope: %v %v", m.Region, m.ProjectTag)
	}
	if !strings.Contains(p.bodies[0], `"start":true`) || !strings.Contains(p.bodies[0], `"targetPercent":60`) {
		t.Errorf("create body: %s", p.bodies[0])
	}
}

func asgUpdate(t *testing.T, r *AsgResource, st tfsdk.State, c asgCfg) tfsdk.State {
	t.Helper()
	plan, sr := asgPlan(t, c)
	// The plan of an existing group carries its id and scope, as UseStateForUnknown would.
	var vals map[string]tftypes.Value
	if err := plan.As(&vals); err != nil {
		t.Fatal(err)
	}
	var prior map[string]tftypes.Value
	if err := st.Raw.As(&prior); err != nil {
		t.Fatal(err)
	}
	for _, k := range []string{"id", "region", "project_tag", "date_created"} {
		vals[k] = prior[k]
	}
	if c.desired == 0 {
		vals["desired_size"] = prior["desired_size"]
	}
	plan = tftypes.NewValue(plan.Type(), vals)
	resp := resource.UpdateResponse{State: st}
	r.Update(context.Background(), resource.UpdateRequest{State: st, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	return resp.State
}

// A template change is sent whole; a removed script is sent empty, so the panel removes it
// instead of keeping it (its reading of a missing one).
func TestAsgUpdate_TemplateAndScript(t *testing.T) {
	p := &asgPanel{}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2, userData: "#cloud-config"})
	p.bodies = nil
	st = asgUpdate(t, r, st, asgCfg{cpu: 4})
	if len(p.bodies) != 1 || !strings.Contains(p.bodies[0], `"cpuCores":4`) || !strings.Contains(p.bodies[0], `"userData":""`) {
		t.Errorf("patch: %v", p.bodies)
	}
	if m := asgModel(t, st); m.HasUserData.ValueBool() || !m.MemberTemplate.UserData.IsNull() || m.TemplateVersion.ValueInt64() != 2 {
		t.Errorf("state: %+v %+v", m, m.MemberTemplate)
	}
}

// The script is kept on a PATCH that does not touch the template, and an unchanged group sends
// nothing at all.
func TestAsgUpdate_SizesOnlyLeaveTheTemplate(t *testing.T) {
	p := &asgPanel{}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2, userData: "#cloud-config"})
	p.bodies = nil
	st = asgUpdate(t, r, st, asgCfg{cpu: 2, userData: "#cloud-config"})
	if len(p.bodies) != 0 {
		t.Errorf("an unchanged group sent %v", p.bodies)
	}
	asgUpdate(t, r, st, asgCfg{cpu: 2, userData: "#cloud-config", desired: 3})
	if len(p.bodies) != 1 || strings.Contains(p.bodies[0], "memberTemplate") || !strings.Contains(p.bodies[0], `"desiredSize":3`) {
		t.Errorf("patch: %v", p.bodies)
	}
}

func TestAsgUpdate_PolicyAddedChangedRemoved(t *testing.T) {
	p := &asgPanel{}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2})
	st = asgUpdate(t, r, st, asgCfg{cpu: 2, policy: true, policyTarget: 50})
	if m := asgModel(t, st); m.ScalingPolicy == nil || m.ScalingPolicy.TargetPercent.ValueInt64() != 50 {
		t.Fatalf("policy not set: %+v", m.ScalingPolicy)
	}
	st = asgUpdate(t, r, st, asgCfg{cpu: 2, policy: true, policyTarget: 70})
	if p.policy["targetPercent"] != float64(70) {
		t.Errorf("policy not changed: %v", p.policy)
	}
	st = asgUpdate(t, r, st, asgCfg{cpu: 2})
	if m := asgModel(t, st); m.ScalingPolicy != nil || p.policy != nil {
		t.Errorf("policy not removed: %+v / %v", m.ScalingPolicy, p.policy)
	}
}

// Delete waits for the group to drain its members and disappear.
func TestAsgDelete_WaitsForTheDrain(t *testing.T) {
	prev := asgPollInterval
	asgPollInterval = time.Millisecond
	t.Cleanup(func() { asgPollInterval = prev })
	p := &asgPanel{drains: 3}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2})
	resp := resource.DeleteResponse{State: st}
	r.Delete(context.Background(), resource.DeleteRequest{State: st}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("delete: %v", resp.Diagnostics)
	}
	if p.group != nil || p.drains != 0 {
		t.Errorf("delete returned before the drain: drains left %d", p.drains)
	}
}

func TestAsgRead_GoneOrDeletingIsRemovedFromState(t *testing.T) {
	for _, deleting := range []bool{false, true} {
		p := &asgPanel{drains: 5}
		r := &AsgResource{client: p.client(t)}
		st := asgCreate(t, r, asgCfg{cpu: 2})
		p.mu.Lock()
		if deleting {
			p.group["status"] = "DELETING"
		} else {
			p.group = nil
		}
		p.mu.Unlock()
		resp := resource.ReadResponse{State: st}
		r.Read(context.Background(), resource.ReadRequest{State: st}, &resp)
		if resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
			t.Errorf("deleting=%v: %v, state kept", deleting, resp.Diagnostics)
		}
	}
}

// A min_size raised above the current size: the plan already shows desired_size where the panel
// will put it, so the apply is consistent with it.
func TestAsgModifyPlan_DesiredFollowsTheNewMinimum(t *testing.T) {
	typ, sr := asgSchemaType(t)
	p := &asgPanel{}
	r := &AsgResource{client: p.client(t)}
	st := asgCreate(t, r, asgCfg{cpu: 2})
	cfg, _ := asgPlan(t, asgCfg{cpu: 2})
	var vals map[string]tftypes.Value
	if err := cfg.As(&vals); err != nil {
		t.Fatal(err)
	}
	vals["min_size"] = nirNum(3)
	vals["desired_size"] = tftypes.NewValue(tftypes.Number, nil)
	config := tftypes.NewValue(typ, vals)
	var prior map[string]tftypes.Value
	if err := st.Raw.As(&prior); err != nil {
		t.Fatal(err)
	}
	planVals := maps.Clone(vals) // NewValue keeps the map: the config must not see the plan's value
	planVals["desired_size"] = prior["desired_size"]
	plan := tfsdk.Plan{Schema: sr.Schema, Raw: tftypes.NewValue(typ, planVals)}
	resp := resource.ModifyPlanResponse{Plan: plan}
	r.ModifyPlan(context.Background(), resource.ModifyPlanRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: config}, State: st, Plan: plan}, &resp)
	var m asgResourceModel
	resp.Plan.Get(context.Background(), &m)
	if m.DesiredSize.ValueInt64() != 3 {
		t.Errorf("planned desired_size %v, want 3 (%v)", m.DesiredSize, resp.Diagnostics)
	}
}

func TestAsgCreate_RefusesANetworkOutsideTheScope(t *testing.T) {
	p := &asgPanel{foreignNetwork: true}
	r := &AsgResource{client: p.client(t)}
	plan, sr := asgPlan(t, asgCfg{cpu: 2})
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(plan.Type(), nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	if !resp.Diagnostics.HasError() || p.group != nil {
		t.Fatalf("want a refusal before the create: %v / %v", resp.Diagnostics, p.group)
	}
}
