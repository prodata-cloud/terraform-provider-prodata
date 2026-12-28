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

// lbFeaturePanel answers a frontend load balancer's create, read and delete. reportsProxy makes it
// a panel that knows PROXY protocol (and reports it); otherwise it is an older one that ignores it.
type lbFeaturePanel struct {
	mu           sync.Mutex
	reportsProxy bool
	proxy        bool
	created      map[string]any
	deleteURI    string
}

func (p *lbFeaturePanel) client(t *testing.T) *client.Client {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		lb := map[string]any{"id": 9, "name": "lb", "isPublic": true, "status": map[string]any{"name": "SUCCESS"},
			"userNet": 7, "protocol": "TCP", "source": "FRONTEND", "ports": []any{map[string]any{"srcPort": 80, "dstPort": 8080}},
			"backends": []any{map[string]any{"ip": "10.0.0.5", "status": map[string]any{"name": "SUCCESS"}, "userVM": map[string]any{"guid": "vm-1"}}}}
		if p.reportsProxy {
			lb["proxyProtocol"] = p.proxy
		}
		reply := func(data any) {
			_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": data})
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == "/panel-main/api/loadbalancer/createLoadbalancer":
			_ = json.NewDecoder(r.Body).Decode(&p.created)
			if on, ok := p.created["proxyProtocol"].(bool); ok && p.reportsProxy {
				p.proxy = on
				lb["proxyProtocol"] = on
			}
			reply(lb)
		case r.Method == http.MethodGet && r.URL.Path == "/panel-main/api/loadbalancer/getLoadBalancer":
			if p.deleteURI != "" {
				lb["status"] = map[string]any{"name": "DELETED"}
			}
			reply(lb)
		case r.Method == http.MethodPost && strings.HasPrefix(r.URL.Path, "/panel-main/api/loadbalancer/deleteLoadbalancer/"):
			p.deleteURI = r.URL.RequestURI()
			reply(nil)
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

// lbValue is a frontend load balancer object of the schema with the given attributes on top.
func lbValue(t *testing.T, r *LbResource, set map[string]tftypes.Value) (tftypes.Value, resource.SchemaResponse) {
	t.Helper()
	typ, sr := schemaObjectType(t, r)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	var portElem tftypes.Type
	switch pt := typ.AttributeTypes["port"].(type) {
	case tftypes.List:
		portElem = pt.ElementType
	case tftypes.Set:
		portElem = pt.ElementType
	default:
		t.Fatalf("port is a %T", pt)
	}
	portType, ok := portElem.(tftypes.Object)
	if !ok {
		t.Fatal("port element is not an object")
	}
	bgType, ok := typ.AttributeTypes["backend_group"].(tftypes.Object)
	if !ok {
		t.Fatal("backend_group is not an object")
	}
	vals["name"] = nirStr("lb")
	vals["type"] = nirStr(client.LbTypeExternal)
	vals["protocol"] = nirStr("TCP")
	vals["network_id"] = nirNum(7)
	vals["port"] = tftypes.NewValue(typ.AttributeTypes["port"], []tftypes.Value{tftypes.NewValue(portType, map[string]tftypes.Value{
		"port": nirNum(80), "target_port": nirNum(8080)})})
	vals["backend_group"] = tftypes.NewValue(bgType, map[string]tftypes.Value{
		"vm_ids":       tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, []tftypes.Value{nirStr("vm-1")}),
		"node_pool_id": tftypes.NewValue(tftypes.Number, nil),
		"asg_id":       tftypes.NewValue(tftypes.Number, nil),
	})
	vals["proxy_protocol"] = tftypes.NewValue(tftypes.Bool, false)
	vals["keep_public_ip_on_destroy"] = tftypes.NewValue(tftypes.Bool, false)
	for k, v := range set {
		vals[k] = v
	}
	return tftypes.NewValue(typ, vals), sr
}

func lbCreate(t *testing.T, r *LbResource, plan tftypes.Value, sr resource.SchemaResponse) resource.CreateResponse {
	t.Helper()
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(plan.Type(), nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	return resp
}

func TestLbCreate_SendsProxyProtocolAndTheReservedIP(t *testing.T) {
	p := &lbFeaturePanel{reportsProxy: true}
	r := &LbResource{c: p.client(t)}
	plan, sr := lbValue(t, r, map[string]tftypes.Value{"proxy_protocol": tftypes.NewValue(tftypes.Bool, true), "reserved_ip_pool_id": nirNum(31)})
	resp := lbCreate(t, r, plan, sr)
	if resp.Diagnostics.HasError() {
		t.Fatalf("diagnostics: %v", resp.Diagnostics)
	}
	if p.created["proxyProtocol"] != true || p.created["reservedIpPoolId"] != float64(31) {
		t.Errorf("create body: %v", p.created)
	}
	var m LbResourceModel
	resp.State.Get(context.Background(), &m)
	if !m.ProxyProtocol.ValueBool() || m.ReservedIPPoolID.ValueInt64() != 31 {
		t.Errorf("state: proxy=%v reserved=%v", m.ProxyProtocol, m.ReservedIPPoolID)
	}
}

// An older panel creates the load balancer and ignores PROXY protocol: a warning, not an error that
// would taint the load balancer and build it again on every apply.
func TestLbCreate_ProxyProtocolOnAnOlderPanelWarns(t *testing.T) {
	p := &lbFeaturePanel{}
	r := &LbResource{c: p.client(t)}
	plan, sr := lbValue(t, r, map[string]tftypes.Value{"proxy_protocol": tftypes.NewValue(tftypes.Bool, true)})
	resp := lbCreate(t, r, plan, sr)
	if resp.Diagnostics.HasError() || len(resp.Diagnostics.Warnings()) != 1 || !strings.Contains(resp.Diagnostics.Warnings()[0].Summary(), "PROXY") {
		t.Fatalf("want one PROXY protocol warning, got %v", resp.Diagnostics)
	}
	var m LbResourceModel
	resp.State.Get(context.Background(), &m)
	if m.ID.ValueInt64() != 9 {
		t.Errorf("the created load balancer must be in state: %+v", m)
	}
}

func TestLbCreate_WithoutProxyProtocolOnAnOlderPanel(t *testing.T) {
	p := &lbFeaturePanel{}
	r := &LbResource{c: p.client(t)}
	plan, sr := lbValue(t, r, nil)
	resp := lbCreate(t, r, plan, sr)
	if resp.Diagnostics.HasError() {
		t.Fatalf("diagnostics: %v", resp.Diagnostics)
	}
	if _, sent := p.created["proxyProtocol"]; sent {
		t.Errorf("an older panel must not be sent proxyProtocol: %v", p.created)
	}
}

func TestLbDelete_KeepsThePublicIPWhenAsked(t *testing.T) {
	for _, keep := range []bool{false, true} {
		p := &lbFeaturePanel{}
		r := &LbResource{c: p.client(t)}
		st, sr := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "source": nirStr(client.LbSourceFrontend),
			"region": nirStr("TEST"), "project_tag": nirStr("proj"), "keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, keep)})
		state := tfsdk.State{Schema: sr.Schema, Raw: st}
		resp := resource.DeleteResponse{State: state}
		r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
		if resp.Diagnostics.HasError() {
			t.Fatalf("delete: %v", resp.Diagnostics)
		}
		// Without keep the parameter is left out: an explicit false would drop a reservation made in the panel.
		if got := strings.Contains(p.deleteURI, "keepPublicIp=true"); got != keep || strings.Contains(p.deleteURI, "keepPublicIp=false") {
			t.Errorf("delete %q with keep=%v", p.deleteURI, keep)
		}
	}
}

func TestLbValidateConfig_FrontendOnlySettings(t *testing.T) {
	r := &LbResource{}
	typ, sr := schemaObjectType(t, r)
	bgType, ok := typ.AttributeTypes["backend_group"].(tftypes.Object)
	if !ok {
		t.Fatal("backend_group is not an object")
	}
	cfg, _ := lbValue(t, r, map[string]tftypes.Value{
		"backend_group": tftypes.NewValue(bgType, map[string]tftypes.Value{
			"vm_ids": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, nil), "node_pool_id": nirNum(3),
			"asg_id": tftypes.NewValue(tftypes.Number, nil)}),
		"proxy_protocol": tftypes.NewValue(tftypes.Bool, true), "reserved_ip_pool_id": nirNum(31),
		"keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, true),
	})
	resp := resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: cfg}}, &resp)
	if n := len(resp.Diagnostics.Errors()); n != 3 {
		t.Errorf("want three errors for a node pool load balancer, got %v", resp.Diagnostics)
	}
	for _, d := range resp.Diagnostics.Errors() {
		if !strings.Contains(d.Detail(), "applies to load balancers with backend_group.vm_ids or backend_group.asg_id only.") {
			t.Errorf("the refusal must name both kinds of backends: %q", d.Detail())
		}
	}

	// An auto scaling group takes all three, as vm_ids does.
	cfg, _ = lbValue(t, r, map[string]tftypes.Value{
		"backend_group": tftypes.NewValue(bgType, map[string]tftypes.Value{
			"vm_ids":       tftypes.NewValue(tftypes.Set{ElementType: tftypes.String}, nil),
			"node_pool_id": tftypes.NewValue(tftypes.Number, nil), "asg_id": nirNum(61)}),
		"proxy_protocol": tftypes.NewValue(tftypes.Bool, true), "reserved_ip_pool_id": nirNum(31),
		"keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, true),
	})
	resp = resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: cfg}}, &resp)
	if len(resp.Diagnostics) != 0 {
		t.Errorf("an auto scaling group load balancer must take all three: %v", resp.Diagnostics)
	}
}

// Changing only keep_public_ip_on_destroy sends nothing to the panel.
func TestLbUpdate_KeepOnlyChangeSendsNothing(t *testing.T) {
	p := &lbFeaturePanel{reportsProxy: true}
	r := &LbResource{c: p.client(t)}
	base := map[string]tftypes.Value{"id": nirNum(9), "source": nirStr(client.LbSourceFrontend), "region": nirStr("TEST"),
		"project_tag": nirStr("proj"), "status": nirStr("SUCCESS"), "date_created": nirStr("2026-12-09")}
	st, sr := lbValue(t, r, base)
	base["keep_public_ip_on_destroy"] = tftypes.NewValue(tftypes.Bool, true)
	pl, _ := lbValue(t, r, base)
	resp := resource.UpdateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: st}}
	r.Update(context.Background(), resource.UpdateRequest{State: tfsdk.State{Schema: sr.Schema, Raw: st}, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: pl}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	var m LbResourceModel
	resp.State.Get(context.Background(), &m)
	if !m.KeepPublicIPOnDestroy.ValueBool() {
		t.Errorf("keep_public_ip_on_destroy not recorded: %+v", m)
	}
}

func TestOnlyRecordedSettingsChange(t *testing.T) {
	r := &LbResource{}
	st, _ := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9)})
	keep, _ := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "keep_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, true), "reserved_ip_pool_id": nirNum(4)})
	renamed, _ := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "name": nirStr("other")})
	proxy, _ := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "proxy_protocol": tftypes.NewValue(tftypes.Bool, true)})
	unknown, _ := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "status": tftypes.NewValue(tftypes.String, tftypes.UnknownValue)})
	if !onlyRecordedSettingsChange(st, keep) {
		t.Error("keep/reserved only must not reconfigure")
	}
	for name, v := range map[string]tftypes.Value{"name": renamed, "proxy": proxy, "unknown": unknown} {
		if onlyRecordedSettingsChange(st, v) {
			t.Errorf("%s change must reconfigure", name)
		}
	}
}

func TestLbValidateConfig_ProxyProtocolNeedsTCP(t *testing.T) {
	r := &LbResource{}
	_, sr := schemaObjectType(t, r)
	cfg, _ := lbValue(t, r, map[string]tftypes.Value{"protocol": nirStr("UDP"), "proxy_protocol": tftypes.NewValue(tftypes.Bool, true)})
	resp := resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: cfg}}, &resp)
	if len(resp.Diagnostics.Errors()) != 1 {
		t.Errorf("want the TCP-only error, got %v", resp.Diagnostics)
	}
}

// A load balancer given a reserved IP is deleted without keepPublicIp=false: that would drop the
// reservation, and a replacement taking the same reserved_ip_pool_id would then be refused.
func TestLbDelete_LeavesAReservedIPReserved(t *testing.T) {
	p := &lbFeaturePanel{}
	r := &LbResource{c: p.client(t)}
	st, sr := lbValue(t, r, map[string]tftypes.Value{"id": nirNum(9), "source": nirStr(client.LbSourceFrontend),
		"region": nirStr("TEST"), "project_tag": nirStr("proj"), "reserved_ip_pool_id": nirNum(31)})
	state := tfsdk.State{Schema: sr.Schema, Raw: st}
	resp := resource.DeleteResponse{State: state}
	r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
	if resp.Diagnostics.HasError() || p.deleteURI == "" || strings.Contains(p.deleteURI, "keepPublicIp") {
		t.Fatalf("delete %q: %v", p.deleteURI, resp.Diagnostics)
	}
}

// An internal load balancer has no public IP, so it takes no reserved one.
func TestLbValidateConfig_ReservedIPNeedsAnExternalLoadBalancer(t *testing.T) {
	r := &LbResource{}
	_, sr := schemaObjectType(t, r)
	cfg, _ := lbValue(t, r, map[string]tftypes.Value{"type": nirStr(client.LbTypeInternal), "reserved_ip_pool_id": nirNum(31)})
	resp := resource.ValidateConfigResponse{}
	r.ValidateConfig(context.Background(), resource.ValidateConfigRequest{Config: tfsdk.Config{Schema: sr.Schema, Raw: cfg}}, &resp)
	if errs := resp.Diagnostics.Errors(); len(errs) != 1 || errs[0].Summary() != "Only for an external load balancer" {
		t.Errorf("want the refusal of reserved_ip_pool_id on an internal load balancer, got %v", resp.Diagnostics)
	}
}
