package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// routerPanel is a panel with one router (id 41) once it is created. The router reads STATUS_NEW
// until newReads reads have passed, then finalStatus.
type routerPanel struct {
	mu          sync.Mutex
	router      *client.Router
	newReads    int
	finalStatus string
	createReply *cannedReply
	calls       []string
	created     client.CreateRouterRequest
	updates     []client.UpdateRouterRequest
	deleteQuery string
}

func (p *routerPanel) serve(t *testing.T) http.HandlerFunc {
	return func(w http.ResponseWriter, r *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		const base = "/panel-main/api/v2/routers"
		p.calls = append(p.calls, r.Method+" "+strings.TrimPrefix(r.URL.Path, base))
		if r.URL.Query().Get("projectTag") != "proj" {
			t.Errorf("%s %s without projectTag", r.Method, r.URL.Path)
		}
		w.Header().Set("Content-Type", "application/json")
		ok := func() { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": p.router}) }
		notFound := func() {
			w.WriteHeader(http.StatusNotFound)
			_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":703,"message":"Not found"}]}`))
		}
		switch {
		case r.Method == http.MethodPost && r.URL.Path == base:
			if p.createReply != nil {
				w.WriteHeader(p.createReply.status)
				_, _ = w.Write([]byte(p.createReply.body))
				return
			}
			_ = json.NewDecoder(r.Body).Decode(&p.created)
			p.router = &client.Router{ID: 41, Name: p.created.Name, Region: "TEST", ProjectTag: "proj", Status: client.RouterStatusNew, PublicIPID: p.created.PublicIPID}
			if p.created.PublicIPID != nil {
				p.router.PublicIP = "203.0.113.9"
			}
			for _, n := range p.created.Networks {
				p.router.Networks = append(p.router.Networks, routerNet(n))
			}
			ok()
		case p.router == nil:
			notFound()
		case r.Method == http.MethodGet && r.URL.Path == base+"/41":
			if p.newReads > 0 {
				p.newReads--
			} else if p.router.Status == client.RouterStatusNew {
				p.router.Status = p.finalStatus
			}
			ok()
		case r.Method == http.MethodPatch && r.URL.Path == base+"/41":
			var u client.UpdateRouterRequest
			_ = json.NewDecoder(r.Body).Decode(&u)
			p.updates = append(p.updates, u)
			if u.PublicIPID != nil && p.router.PublicIPID != nil && *p.router.PublicIPID != *u.PublicIPID {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":937,"message":"router has a public IP"}]}`))
				return
			}
			if u.PublicIPID != nil {
				id := *u.PublicIPID
				p.router.PublicIPID, p.router.PublicIP = &id, "203.0.113.10"
			}
			if u.RemovePublicIP != nil && *u.RemovePublicIP {
				for _, n := range p.router.Networks {
					if n.OutboundInternet {
						w.WriteHeader(http.StatusConflict)
						_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":938,"message":"outbound on"}]}`))
						return
					}
				}
				p.router.PublicIPID, p.router.PublicIP = nil, ""
			}
			if u.Name != "" {
				p.router.Name = u.Name
			}
			p.router.Networks = slices.DeleteFunc(p.router.Networks, func(n client.RouterNetwork) bool {
				return slices.Contains(u.RemoveNetworks, n.UserNetID)
			})
			for _, spec := range u.AddNetworks {
				i := slices.IndexFunc(p.router.Networks, func(n client.RouterNetwork) bool { return n.UserNetID == spec.NetworkID })
				if i >= 0 {
					p.router.Networks[i] = routerNet(spec)
				} else {
					p.router.Networks = append(p.router.Networks, routerNet(spec))
				}
			}
			ok()
		case r.Method == http.MethodPatch && strings.HasPrefix(r.URL.Path, base+"/41/networks/"):
			var body struct {
				OutboundInternet bool `json:"outboundInternet"`
			}
			_ = json.NewDecoder(r.Body).Decode(&body)
			if body.OutboundInternet && p.router.PublicIPID == nil {
				w.WriteHeader(http.StatusConflict)
				_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":939,"message":"no public IP"}]}`))
				return
			}
			for i := range p.router.Networks {
				if fmt.Sprintf("%s/41/networks/%d", base, p.router.Networks[i].UserNetID) == r.URL.Path {
					p.router.Networks[i].OutboundInternet = body.OutboundInternet
				}
			}
			ok()
		case r.Method == http.MethodDelete && r.URL.Path == base+"/41":
			p.deleteQuery = r.URL.RawQuery
			p.router = nil
			_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": nil})
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			notFound()
		}
	}
}

func routerNet(spec client.RouterNetworkSpec) client.RouterNetwork {
	ip, gw := spec.IP, fmt.Sprintf("10.%d.0.1", spec.NetworkID)
	if ip == "" {
		ip = gw
	}
	return client.RouterNetwork{UserNetID: spec.NetworkID, Name: fmt.Sprintf("net%d", spec.NetworkID),
		CIDR: fmt.Sprintf("10.%d.0.0/24", spec.NetworkID), Gateway: gw, RouterIP: ip, IsSubnetGateway: ip == gw}
}

func newRouterPanel(t *testing.T, p *routerPanel) *RouterResource {
	t.Helper()
	poll := routerPollInterval
	routerPollInterval = time.Millisecond
	t.Cleanup(func() { routerPollInterval = poll })
	srv := httptest.NewServer(p.serve(t))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return &RouterResource{client: c}
}

type routerNetCfg struct {
	id       int64
	ip       string
	outbound bool
}

// routerValue builds a full object of the router schema with the given attributes; the rest null.
func routerValue(t *testing.T, r *RouterResource, set map[string]tftypes.Value, nets []routerNetCfg) (tftypes.Value, resource.SchemaResponse) {
	t.Helper()
	typ, sr := schemaObjectType(t, r)
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	for k, v := range set {
		vals[k] = v
	}
	setType, ok := typ.AttributeTypes["network"].(tftypes.Set)
	if !ok {
		t.Fatal("network is not a set")
	}
	elemType, ok := setType.ElementType.(tftypes.Object)
	if !ok {
		t.Fatal("network element is not an object")
	}
	if nets != nil {
		elems := []tftypes.Value{}
		for _, n := range nets {
			ip := tftypes.NewValue(tftypes.String, nil)
			if n.ip != "" {
				ip = tftypes.NewValue(tftypes.String, n.ip)
			}
			elems = append(elems, tftypes.NewValue(elemType, map[string]tftypes.Value{
				"network_id": nirNum(n.id), "ip": ip, "outbound_internet": tftypes.NewValue(tftypes.Bool, n.outbound),
			}))
		}
		vals["network"] = tftypes.NewValue(setType, elems)
	}
	if _, has := set["delete_public_ip_on_destroy"]; !has {
		vals["delete_public_ip_on_destroy"] = tftypes.NewValue(tftypes.Bool, false)
	}
	return tftypes.NewValue(typ, vals), sr
}

func routerModel(t *testing.T, st tfsdk.State) (RouterResourceModel, []routerNetworkModel) {
	t.Helper()
	var m RouterResourceModel
	if d := st.Get(context.Background(), &m); d.HasError() {
		t.Fatalf("state: %v", d)
	}
	var nets []routerNetworkModel
	if !m.Network.IsNull() {
		if d := m.Network.ElementsAs(context.Background(), &nets, false); d.HasError() {
			t.Fatalf("network: %v", d)
		}
	}
	slices.SortFunc(nets, func(a, b routerNetworkModel) int { return int(a.NetworkID.ValueInt64() - b.NetworkID.ValueInt64()) })
	return m, nets
}

func routerCreate(t *testing.T, r *RouterResource, plan tftypes.Value, sr resource.SchemaResponse) resource.CreateResponse {
	t.Helper()
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(plan.Type(), nil)}}
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan{Schema: sr.Schema, Raw: plan}}, &resp)
	return resp
}

func TestRouterCreate_WaitsForTheRouterAndSetsOutboundInternet(t *testing.T) {
	p := &routerPanel{newReads: 2, finalStatus: client.RouterStatusRunning}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "public_ip_id": nirNum(5)},
		[]routerNetCfg{{id: 7, outbound: true}, {id: 8, ip: "10.8.0.20"}})
	resp := routerCreate(t, r, plan, sr)
	if resp.Diagnostics.HasError() {
		t.Fatalf("diagnostics: %v", resp.Diagnostics)
	}
	if len(p.created.Networks) != 2 || p.created.Networks[1].IP != "10.8.0.20" || p.created.Networks[0].IP != "" || *p.created.PublicIPID != 5 {
		t.Errorf("create body: %+v", p.created)
	}
	if !slices.Contains(p.calls, "PATCH /41/networks/7") || slices.Contains(p.calls, "PATCH /41/networks/8") {
		t.Errorf("outbound calls: %v", p.calls)
	}
	m, nets := routerModel(t, resp.State)
	if m.ID.ValueInt64() != 41 || m.Status.ValueString() != client.RouterStatusRunning || m.PublicIP.ValueString() != "203.0.113.9" {
		t.Errorf("state: %+v", m)
	}
	if len(nets) != 2 || !nets[0].IP.IsNull() || !nets[0].OutboundInternet.ValueBool() || nets[1].IP.ValueString() != "10.8.0.20" {
		t.Errorf("networks: %+v", nets)
	}
	if len(m.AttachedNetworks.Elements()) != 2 {
		t.Errorf("attached networks: %v", m.AttachedNetworks)
	}
}

func TestRouterCreate_NameTakenSaysImport(t *testing.T) {
	p := &routerPanel{createReply: &cannedReply{http.StatusConflict, `{"success":false,"data":null,"errors":[{"code":614,"message":"exists"}]}`}}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge")}, nil)
	resp := routerCreate(t, r, plan, sr)
	if !resp.Diagnostics.HasError() || !strings.Contains(resp.Diagnostics.Errors()[0].Detail(), "terraform import") {
		t.Fatalf("diagnostics: %v", resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		t.Error("a refused create must leave no state")
	}
}

func TestRouterCreate_FailedRouterStaysInState(t *testing.T) {
	p := &routerPanel{finalStatus: client.RouterStatusError}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge")}, nil)
	resp := routerCreate(t, r, plan, sr)
	if !resp.Diagnostics.HasError() {
		t.Fatal("want an error for a router in STATUS_ERROR")
	}
	if m, _ := routerModel(t, resp.State); m.ID.ValueInt64() != 41 {
		t.Errorf("the router must stay in state to be destroyed: %+v", m)
	}
}

func TestRouterUpdate_TurnsOutboundOffBeforeRemovingThePublicIP(t *testing.T) {
	p := &routerPanel{finalStatus: client.RouterStatusRunning}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "public_ip_id": nirNum(5)},
		[]routerNetCfg{{id: 7, outbound: true}, {id: 8}})
	created := routerCreate(t, r, plan, sr)
	if created.Diagnostics.HasError() {
		t.Fatalf("create: %v", created.Diagnostics)
	}
	p.calls = nil

	next, _ := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge2"), "id": nirNum(41),
		"region": nirStr("TEST"), "project_tag": nirStr("proj")}, []routerNetCfg{{id: 8, ip: "10.8.0.30"}, {id: 9}})
	resp := resource.UpdateResponse{State: created.State}
	r.Update(context.Background(), resource.UpdateRequest{State: created.State, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: next}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v (calls %v)", resp.Diagnostics, p.calls)
	}
	if len(p.calls) < 3 || p.calls[1] != "PATCH /41/networks/7" || p.calls[2] != "PATCH /41" {
		t.Errorf("want outbound off before the router PATCH: %v", p.calls)
	}
	u := p.updates[len(p.updates)-1]
	if u.Name != "edge2" || u.RemovePublicIP == nil || !*u.RemovePublicIP || !slices.Equal(u.RemoveNetworks, []int64{7}) ||
		len(u.AddNetworks) != 2 || u.AddNetworks[0].IP != "10.8.0.30" || u.AddNetworks[1].NetworkID != 9 {
		t.Errorf("update body: %+v", u)
	}
	m, nets := routerModel(t, resp.State)
	if m.Name.ValueString() != "edge2" || !m.PublicIPID.IsNull() || len(nets) != 2 || nets[0].IP.ValueString() != "10.8.0.30" {
		t.Errorf("state after update: %+v %+v", m, nets)
	}
}

func TestRouterRead_GoneRouterLeavesState(t *testing.T) {
	r := newRouterPanel(t, &routerPanel{})
	st, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "id": nirNum(41), "project_tag": nirStr("proj")}, nil)
	state := tfsdk.State{Schema: sr.Schema, Raw: st}
	resp := resource.ReadResponse{State: state}
	r.Read(context.Background(), resource.ReadRequest{State: state}, &resp)
	if resp.Diagnostics.HasError() || !resp.State.Raw.IsNull() {
		t.Fatalf("want the router removed from state: %v", resp.Diagnostics)
	}
}

func TestRouterDelete_DeletesThePublicIPOnlyWhenAsked(t *testing.T) {
	for _, del := range []bool{false, true} {
		t.Run(fmt.Sprint(del), func(t *testing.T) {
			p := &routerPanel{router: &client.Router{ID: 41, Status: client.RouterStatusRunning}}
			r := newRouterPanel(t, p)
			st, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "id": nirNum(41), "project_tag": nirStr("proj"),
				"delete_public_ip_on_destroy": tftypes.NewValue(tftypes.Bool, del)}, nil)
			state := tfsdk.State{Schema: sr.Schema, Raw: st}
			resp := resource.DeleteResponse{State: state}
			r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("delete: %v", resp.Diagnostics)
			}
			if strings.Contains(p.deleteQuery, "deletePublicIp=true") != del {
				t.Errorf("delete query %q", p.deleteQuery)
			}
			// A second delete finds it gone (703) and succeeds.
			r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
			if resp.Diagnostics.HasError() {
				t.Fatalf("delete of a gone router: %v", resp.Diagnostics)
			}
		})
	}
}

// Changing the public IP detaches the old one (outbound internet off everywhere first) and attaches
// the new one after: the panel refuses to attach to a router that holds one (937).
func TestRouterUpdate_ChangesThePublicIP(t *testing.T) {
	p := &routerPanel{finalStatus: client.RouterStatusRunning}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "public_ip_id": nirNum(5)},
		[]routerNetCfg{{id: 7, outbound: true}})
	created := routerCreate(t, r, plan, sr)
	if created.Diagnostics.HasError() {
		t.Fatalf("create: %v", created.Diagnostics)
	}
	p.calls = nil
	next, _ := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "public_ip_id": nirNum(6), "id": nirNum(41),
		"region": nirStr("TEST"), "project_tag": nirStr("proj")}, []routerNetCfg{{id: 7, outbound: true}})
	resp := resource.UpdateResponse{State: created.State}
	r.Update(context.Background(), resource.UpdateRequest{State: created.State, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: next}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v (calls %v)", resp.Diagnostics, p.calls)
	}
	m, nets := routerModel(t, resp.State)
	if m.PublicIPID.ValueInt64() != 6 || len(nets) != 1 || !nets[0].OutboundInternet.ValueBool() {
		t.Errorf("state: %+v %+v (calls %v)", m, nets, p.calls)
	}
}

// A network whose configured address is dropped goes back to the gateway address.
func TestRouterUpdate_DroppedAddressGoesBackToTheGateway(t *testing.T) {
	p := &routerPanel{finalStatus: client.RouterStatusRunning}
	r := newRouterPanel(t, p)
	plan, sr := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge")}, []routerNetCfg{{id: 8, ip: "10.8.0.20"}})
	created := routerCreate(t, r, plan, sr)
	if created.Diagnostics.HasError() {
		t.Fatalf("create: %v", created.Diagnostics)
	}
	next, _ := routerValue(t, r, map[string]tftypes.Value{"name": nirStr("edge"), "id": nirNum(41),
		"region": nirStr("TEST"), "project_tag": nirStr("proj")}, []routerNetCfg{{id: 8}})
	resp := resource.UpdateResponse{State: created.State}
	r.Update(context.Background(), resource.UpdateRequest{State: created.State, Plan: tfsdk.Plan{Schema: sr.Schema, Raw: next}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("update: %v", resp.Diagnostics)
	}
	_, nets := routerModel(t, resp.State)
	if len(nets) != 1 || !nets[0].IP.IsNull() || p.router.Networks[0].RouterIP != "10.8.0.1" {
		t.Errorf("want the router back on the gateway: %+v / %+v", nets, p.router.Networks)
	}
}

// After an import, a router off the gateway address shows its address, so a configuration naming
// it plans no change.
func TestRouterRead_ShowsAnAddressOffTheGateway(t *testing.T) {
	p := &routerPanel{router: &client.Router{ID: 41, Name: "edge", Status: client.RouterStatusRunning,
		Networks: []client.RouterNetwork{routerNet(client.RouterNetworkSpec{NetworkID: 8, IP: "10.8.0.20"}), routerNet(client.RouterNetworkSpec{NetworkID: 9})}}}
	r := newRouterPanel(t, p)
	st, sr := routerValue(t, r, map[string]tftypes.Value{"id": nirNum(41)}, nil)
	state := tfsdk.State{Schema: sr.Schema, Raw: st}
	resp := resource.ReadResponse{State: state}
	r.Read(context.Background(), resource.ReadRequest{State: state}, &resp)
	_, nets := routerModel(t, resp.State)
	if len(nets) != 2 || nets[0].IP.ValueString() != "10.8.0.20" || !nets[1].IP.IsNull() {
		t.Errorf("networks after import: %+v", nets)
	}
}
