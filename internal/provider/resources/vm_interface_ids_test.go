package resources

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflogtest"
)

// Tests for primary_interface_id and public_interface_id of prodata_vm.

const (
	nicMain   = int64(91)  // the interface in the VM's own network
	nicMoved  = int64(92)  // the one the move creates in the new network
	nicExtra  = int64(95)  // an additional interface that has the gateway
	nicPublic = int64(501) // the public interface
)

// idPanel is the movePanel with the interfaces of the VM.
type idPanel struct {
	*movePanel

	publicInterface any  // publicInterfaceId of the VM answers; nil for null
	olderPanel      bool // the VM answers have no publicInterfaceId at all
}

// newIDHarness is an updateHarness whose VM has a main interface, an additional one with the
// gateway, and no public interface.
func newIDHarness(t *testing.T, status string) (*updateHarness, *idPanel) {
	t.Helper()
	h := newUpdateHarness(t, status)
	p := &idPanel{movePanel: h.panel}
	fill := p.bodyExtra
	p.bodyExtra = func(body map[string]any) {
		fill(body)
		if !p.olderPanel {
			body["publicInterfaceId"] = p.publicInterface
		}
	}
	p.localNetworks = func() []map[string]any {
		main := nicMain
		if p.networkID == vmNetNew {
			main = nicMoved
		}
		return []map[string]any{
			{"id": nicExtra, "networkId": 999, "ip": "10.9.0.5", "gateway": "10.9.0.1", "primary": true},
			{"id": main, "networkId": p.networkID, "ip": p.privateIP, "primary": true},
		}
	}
	return h, p
}

func (p *idPanel) set(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

func (p *idPanel) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.requests)
}

const localNetworksRequest = "GET /api/v2/vms/7/local-networks"

// attrInt is a number attribute of a state, null and unknown included.
func attrInt(t *testing.T, state tfsdk.State, name string) types.Int64 {
	t.Helper()
	var v types.Int64
	if d := state.GetAttribute(context.Background(), path.Root(name), &v); d.HasError() {
		t.Fatalf("reading %s: %v", name, d)
	}
	return v
}

func wantID(t *testing.T, state tfsdk.State, name string, want int64) {
	t.Helper()
	wantResultID(t, attrInt(t, state, name), name, want)
}

// vmStateWithIDs is vmState as this version of the provider keeps it, with the main interface and
// the public one, 0 for none.
func vmStateWithIDs(public int64) vmValues {
	state := vmState().with("primary_interface_id", vmNum(nicMain))
	if public == 0 {
		return state.with("public_interface_id", vmNullN)
	}
	return state.with("public_interface_id", vmNum(public))
}

func readVM(t *testing.T, h *updateHarness, prior vmValues) resource.ReadResponse {
	t.Helper()
	resp, _ := readVMLogged(t, h, prior)
	return resp
}

// readVMLogged is readVM that also returns what the Read wrote to the provider log.
func readVMLogged(t *testing.T, h *updateHarness, prior vmValues) (resource.ReadResponse, string) {
	t.Helper()
	var log bytes.Buffer
	state := tfsdk.State{Schema: vmSchema(t), Raw: h.planner.object(prior)}
	resp := resource.ReadResponse{State: state}
	h.resource.Read(tflogtest.RootLogger(context.Background(), &log), resource.ReadRequest{State: state}, &resp)
	return resp, log.String()
}

// wantListWarning checks that the log warns about the list of interfaces, and whether it says that
// the VM is in another network.
func wantListWarning(t *testing.T, log string, anotherNetwork bool) {
	t.Helper()
	if !strings.Contains(log, "Unable to list the interfaces of the virtual machine") {
		t.Errorf("the log has no warning about the list of interfaces:\n%s", log)
	}
	if got := strings.Contains(log, "another network"); got != anotherNetwork {
		t.Errorf("the log speaks of another network = %v, want %v:\n%s", got, anotherNetwork, log)
	}
}

func TestVmInterfaceIDs_Schema(t *testing.T) {
	s := vmSchema(t)
	for _, name := range []string{"primary_interface_id", "public_interface_id"} {
		a, ok := s.Attributes[name]
		if !ok {
			t.Errorf("prodata_vm has no %s", name)
			continue
		}
		if !a.IsComputed() || a.IsOptional() || a.IsRequired() {
			t.Errorf("%s must be Computed only", name)
		}
	}
	description := s.Attributes["public_interface_id"]
	if description == nil {
		return
	}
	// What the value is when it is null, and that it does not follow public_ip.
	for _, want := range []string{"`interface_id`", "`public_ip` and `public_ip_id` are empty", "attached to the VM in the panel",
		"null when the VM has no public interface or the panel does not report"} {
		if !strings.Contains(description.GetMarkdownDescription(), want) {
			t.Errorf("description of public_interface_id does not say %q: %s", want, description.GetMarkdownDescription())
		}
	}
}

// A refresh fills both ids from the panel, which is also the upgrade from a state of 0.33.0.
func TestVmInterfaceIDs_Read(t *testing.T) {
	for _, tc := range []struct {
		name            string
		prior           vmValues
		publicInterface any
		publicIP        bool
		wantPublic      int64
	}{
		{"a VM with a public IP, state of 0.33.0", vmState(), nicPublic, true, nicPublic},
		{"a VM without a public IP", vmState(), nil, false, 0},
		{"the address was attached in the panel: no publicIp, no publicIpId", vmState(), nicPublic, false, nicPublic},
		{"the public interface is gone", vmStateWithIDs(nicPublic), nil, false, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() {
				p.publicInterface = tc.publicInterface
				if tc.publicIP {
					p.publicIPID = pipPublicIPID
				}
			})

			resp := readVM(t, h, tc.prior)

			if len(resp.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			wantID(t, resp.State, "primary_interface_id", nicMain)
			wantID(t, resp.State, "public_interface_id", tc.wantPublic)
			var m VmResourceModel
			if d := resp.State.Get(context.Background(), &m); d.HasError() {
				t.Fatal(d)
			}
			if tc.publicIP {
				if m.PublicIP.ValueString() != vmPanelAddress {
					t.Errorf("public_ip = %v, want %s", m.PublicIP, vmPanelAddress)
				}
			} else if !m.PublicIP.IsNull() || !m.PublicIPID.IsNull() {
				t.Errorf("public_ip = %v, public_ip_id = %v, want both null", m.PublicIP, m.PublicIPID)
			}
			sent := p.sent()
			if len(sent) != 2 || sent[0] != "GET /api/v2/vms/7/status" || sent[1] != localNetworksRequest {
				t.Errorf("requests = %v, want the status read and then the local networks", sent)
			}
		})
	}
}

// After a refresh the plan is empty; and the new ids change nothing in the plan of a VM of
// 0.33.0.
func TestVmInterfaceIDs_PlanIsEmpty(t *testing.T) {
	p := newVMPlanner(t)
	for name, state := range map[string]vmValues{
		"a VM without a public IP": vmStateWithIDs(0),
		"a public interface":       vmStateWithIDs(nicPublic),
		"a state of 0.33.0":        vmState(),
	} {
		t.Run(name, func(t *testing.T) {
			for _, attribute := range []string{"primary_interface_id", "public_interface_id"} {
				if _, ok := p.typ.AttributeTypes[attribute]; !ok {
					t.Fatalf("prodata_vm has no %s", attribute)
				}
			}
			planned := p.plan(state, vmConfig())
			if len(planned.requiresReplace) != 0 || len(planned.errors) != 0 {
				t.Fatalf("plan replaces %v, errors %v", planned.requiresReplace, planned.errors)
			}
			if !p.object(planned.planned).Equal(p.object(state)) {
				t.Errorf("the plan changes the VM: %v", planned.planned)
			}
		})
	}
}

// A move to another network leaves primary_interface_id for apply to say, and only it of the
// two ids; any other change keeps both.
func TestVmInterfaceIDs_PlanOfAMove(t *testing.T) {
	p := newVMPlanner(t)
	state := vmStateWithIDs(nicPublic)
	for _, tc := range []struct {
		name    string
		config  vmValues
		unknown bool
	}{
		{"another network", vmConfig().with("local_network_id", vmNum(vmNetNew)), true},
		{"a network known only at apply", vmConfig().with("local_network_id", vmUnkN), true},
		{"a rename", vmConfig().with("name", vmStr("web-2")), false},
		{"more cpu", vmConfig().with("cpu_cores", vmNum(4)), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planned := p.plan(state, tc.config)
			if len(planned.errors) != 0 {
				t.Fatalf("errors %v", planned.errors)
			}
			primary, ok := planned.planned["primary_interface_id"]
			if !ok {
				t.Fatal("prodata_vm has no primary_interface_id")
			}
			if tc.unknown && primary.IsKnown() {
				t.Errorf("primary_interface_id is planned as %v, want unknown", primary)
			}
			if !tc.unknown && !primary.Equal(vmNum(nicMain)) {
				t.Errorf("primary_interface_id is planned as %v, want %d", primary, nicMain)
			}
			if public := planned.planned["public_interface_id"]; !public.Equal(vmNum(nicPublic)) {
				t.Errorf("public_interface_id is planned as %v, want %d", public, nicPublic)
			}
		})
	}
}

// Update of a move records the id of the interface in the new network.
func TestVmInterfaceIDs_UpdateWithAMove(t *testing.T) {
	for _, status := range []string{"RUNNING", "STOPPED"} {
		t.Run(status, func(t *testing.T) {
			h, p := newIDHarness(t, status)
			p.set(func() { p.publicInterface = nicPublic })

			result := h.apply(vmStateWithIDs(nicPublic), vmConfig().with("local_network_id", vmNum(vmNetNew)))

			if result.failed() {
				t.Fatalf("Update failed: %q", result.errs)
			}
			if len(result.warnings) != 0 {
				t.Errorf("unexpected warnings: %q", result.warnings)
			}
			wantResultID(t, result.state.PrimaryInterfaceID, "primary_interface_id", nicMoved)
			wantResultID(t, result.state.PublicInterfaceID, "public_interface_id", nicPublic)
		})
	}
}

func wantResultID(t *testing.T, got types.Int64, name string, want int64) {
	t.Helper()
	if want == 0 {
		if !got.IsNull() {
			t.Errorf("%s = %v, want null", name, got)
		}
		return
	}
	if got.IsNull() || got.IsUnknown() || got.ValueInt64() != want {
		t.Errorf("%s = %v, want %d", name, got, want)
	}
}

// Without a move Update does not read the local networks: the planned id stays.
func TestVmInterfaceIDs_UpdateWithoutAMoveDoesNotReadTheInterfaces(t *testing.T) {
	h, p := newIDHarness(t, "RUNNING")
	p.set(func() { p.publicInterface = nicPublic })

	result := h.apply(vmStateWithIDs(nicPublic), vmConfig().with("name", vmStr("web-2")))

	result.wantOK(t)
	wantResultID(t, result.state.PrimaryInterfaceID, "primary_interface_id", nicMain)
	wantResultID(t, result.state.PublicInterfaceID, "public_interface_id", nicPublic)
	if slices.Contains(p.sent(), localNetworksRequest) {
		t.Errorf("Update read the local networks: %v", p.sent())
	}
}

// The plan holds the id of the state and the panel answers another one or none, as after an address
// was attached or detached outside Terraform: Update keeps the planned one, as Terraform refuses
// anything else; the next refresh records the new one.
func TestVmInterfaceIDs_UpdateKeepsThePlannedPublicInterface(t *testing.T) {
	for _, tc := range []struct {
		name            string
		publicInterface any
		olderPanel      bool
	}{
		{"another interface", nicPublic + 1, false},
		{"no public interface any more", nil, false},
		{"a panel without the field", nil, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.publicInterface, p.olderPanel = tc.publicInterface, tc.olderPanel })

			result := h.apply(vmStateWithIDs(nicPublic), vmConfig().with("name", vmStr("web-2")))

			result.wantOK(t)
			wantResultID(t, result.state.PublicInterfaceID, "public_interface_id", nicPublic)
		})
	}
}

// A public_interface_id that the plan does not know is taken from the VM that Update reads back.
func TestVmInterfaceIDs_UpdateRecordsThePublicInterfaceOfTheAnswer(t *testing.T) {
	h, p := newIDHarness(t, "RUNNING")
	p.set(func() { p.publicInterface = nicPublic })
	planned := vmStateWithIDs(0).with("name", vmStr("web-2")).with("public_interface_id", vmUnkN)

	result := h.update(vmStateWithIDs(0), planned)

	result.wantOK(t)
	wantResultID(t, result.state.PublicInterfaceID, "public_interface_id", nicPublic)
}

// A state without the ids that was not refreshed promises null for them; Update keeps the promise,
// as Terraform refuses anything else.
func TestVmInterfaceIDs_UpdateOfAnUnrefreshedOlderState(t *testing.T) {
	h, p := newIDHarness(t, "RUNNING")
	p.set(func() { p.publicInterface = nicPublic })

	result := h.apply(vmState(), vmConfig().with("name", vmStr("web-2")))

	result.wantOK(t)
	wantResultID(t, result.state.PrimaryInterfaceID, "primary_interface_id", 0)
	wantResultID(t, result.state.PublicInterfaceID, "public_interface_id", 0)
}

// A network that is known only at apply and is the one the VM is in already: the interface stays,
// and Update does not read the list.
func TestVmInterfaceIDs_UpdateToTheSameNetwork(t *testing.T) {
	h, p := newIDHarness(t, "RUNNING")
	p.set(func() { p.publicInterface = nicPublic })
	planned := vmStateWithIDs(nicPublic).with("primary_interface_id", vmUnkN).with("status", vmUnkS)

	result := h.update(vmStateWithIDs(nicPublic), planned)

	result.wantOK(t)
	wantResultID(t, result.state.PrimaryInterfaceID, "primary_interface_id", nicMain)
	if slices.Contains(p.sent(), localNetworksRequest) {
		t.Errorf("Update read the local networks: %v", p.sent())
	}
}

// The outcomes of a failed read of the local networks.
func TestVmInterfaceIDs_LocalNetworksFail(t *testing.T) {
	failures := []struct {
		name    string
		answer  answer
		warning bool // a Terraform warning from Create and from Update of a move
	}{
		{"the panel fails", panelRefusal, true},
		{"404 without a panel code: a panel without the call", answer{http.StatusNotFound, 0}, false},
	}
	for _, f := range failures {
		t.Run(f.name+"/Read keeps the id of the state", func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.localNetworksFailure = &f.answer })

			resp := readVM(t, h, vmStateWithIDs(0))

			if len(resp.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			wantID(t, resp.State, "primary_interface_id", nicMain)
			if !slices.Contains(p.sent(), localNetworksRequest) {
				t.Errorf("the local networks were not asked for: %v", p.sent())
			}
		})
		// The VM was moved to another network outside Terraform: the id of the state is one of an
		// interface that the VM has no more.
		t.Run(f.name+"/Read of a VM in another network nulls the id", func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.localNetworksFailure, p.networkID = &f.answer, vmNetNew })

			resp, log := readVMLogged(t, h, vmStateWithIDs(0))

			if len(resp.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			wantID(t, resp.State, "primary_interface_id", 0)
			wantID(t, resp.State, "local_network_id", vmNetNew)
			wantListWarning(t, log, true)
			if !slices.Contains(p.sent(), localNetworksRequest) {
				t.Errorf("the local networks were not asked for: %v", p.sent())
			}
		})
		// An imported VM: the state has its id and no network to compare with.
		t.Run(f.name+"/Read after an import", func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.localNetworksFailure = &f.answer })

			resp, log := readVMLogged(t, h, vmValues{"id": vmNum(7)})

			if len(resp.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			wantID(t, resp.State, "primary_interface_id", 0)
			wantID(t, resp.State, "local_network_id", vmNetOld)
			wantListWarning(t, log, false)
			if !slices.Contains(p.sent(), localNetworksRequest) {
				t.Errorf("the local networks were not asked for: %v", p.sent())
			}
		})
		t.Run(f.name+"/Update of a move", func(t *testing.T) {
			h, p := newIDHarness(t, "STOPPED")
			p.set(func() { p.localNetworksFailure = &f.answer })

			result := h.apply(vmStateWithIDs(0), vmConfig().with("local_network_id", vmNum(vmNetNew)))

			if result.failed() {
				t.Fatalf("Update failed: %q", result.errs)
			}
			wantResultID(t, result.state.PrimaryInterfaceID, "primary_interface_id", 0)
			wantPrimaryWarning(t, result.warnings, f.warning)
		})
		t.Run(f.name+"/Create", func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.localNetworksFailure = &f.answer })

			state, errs, warnings := createVM(t, h, p)

			if len(errs) != 0 {
				t.Fatalf("Create failed: %q", errs)
			}
			wantID(t, state, "primary_interface_id", 0)
			wantPrimaryWarning(t, warnings, f.warning)
		})
	}
}

const primaryWarning = "The id of the main network interface is not known"

func wantPrimaryWarning(t *testing.T, warnings []string, want bool) {
	t.Helper()
	got := slices.ContainsFunc(warnings, func(w string) bool { return strings.HasPrefix(w, primaryWarning) })
	if got != want {
		t.Errorf("warning about primary_interface_id = %v, want %v: %q", got, want, warnings)
	}
}

// A panel that lists no interface in the VM's network: null, without a warning.
func TestVmInterfaceIDs_NoInterfaceInTheNetwork(t *testing.T) {
	h, p := newIDHarness(t, "RUNNING")
	p.set(func() { p.localNetworks = nil })

	resp := readVM(t, h, vmStateWithIDs(0))

	if len(resp.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	wantID(t, resp.State, "primary_interface_id", 0)
}

// A panel without publicInterfaceId: null, without a warning, whatever the state held, and every
// other attribute as with the new panel.
func TestVmInterfaceIDs_OlderPanel(t *testing.T) {
	read := func(older bool) resource.ReadResponse {
		h, p := newIDHarness(t, "RUNNING")
		p.set(func() { p.olderPanel, p.publicInterface, p.publicIPID = older, nicPublic, pipPublicIPID })
		return readVM(t, h, vmStateWithIDs(nicPublic))
	}
	newer, older := read(false), read(true)

	if len(older.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %v", older.Diagnostics)
	}
	wantID(t, newer.State, "public_interface_id", nicPublic)
	wantID(t, older.State, "public_interface_id", 0)
	wantID(t, older.State, "primary_interface_id", nicMain)

	var a, b map[string]tftypes.Value
	if err := newer.State.Raw.As(&a); err != nil {
		t.Fatal(err)
	}
	if err := older.State.Raw.As(&b); err != nil {
		t.Fatal(err)
	}
	for name := range a {
		if name != "public_interface_id" && !a[name].Equal(b[name]) {
			t.Errorf("%s = %v with an older panel, %v with the new one", name, b[name], a[name])
		}
	}
}

// createVM runs Create of prodata_vm through the framework, as Terraform does, and returns the state
// and the diagnostics.
func createVM(t *testing.T, h *updateHarness, p *idPanel) (state tfsdk.State, errs, warnings []string) {
	t.Helper()
	previous := p.extra
	p.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.Method == http.MethodPost && r.URL.Path == "/panel-main/api/v2/vms" {
			var body map[string]any
			_ = json.NewDecoder(r.Body).Decode(&body)
			p.ok(w, p.vmBody())
			return true
		}
		return previous(w, r)
	}

	planner := newVMPlannerWith(t, h.resource.client)
	config := vmConfig().with("name", vmStr("web-1")).with("password", vmStr("secret-Passw0rd"))
	planned := vmValues{}
	for name, value := range config {
		planned[name] = value
	}
	for name := range planner.computed {
		if _, given := config[name]; !given {
			planned[name] = tftypes.NewValue(planner.typ.AttributeTypes[name], tftypes.UnknownValue)
		}
	}
	null, err := tfprotov6.NewDynamicValue(planner.typ, tftypes.NewValue(planner.typ, nil))
	if err != nil {
		t.Fatal(err)
	}
	resp, err := planner.server.ApplyResourceChange(context.Background(), &tfprotov6.ApplyResourceChangeRequest{
		TypeName:     "prodata_vm",
		PriorState:   &null,
		PlannedState: planner.dynamic(planned),
		Config:       planner.dynamic(config),
	})
	if err != nil {
		t.Fatalf("ApplyResourceChange: %v", err)
	}
	for _, d := range resp.Diagnostics {
		text := d.Summary + ": " + d.Detail
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			errs = append(errs, text)
		} else {
			warnings = append(warnings, text)
		}
	}
	raw, err := resp.NewState.Unmarshal(planner.typ)
	if err != nil {
		t.Fatalf("decoding the state: %v", err)
	}
	return tfsdk.State{Schema: vmSchema(t), Raw: raw}, errs, warnings
}

// Create records both ids.
func TestVmInterfaceIDs_Create(t *testing.T) {
	for _, tc := range []struct {
		name            string
		publicInterface any
		wantPublic      int64
	}{
		{"with a public interface", nicPublic, nicPublic},
		{"without a public IP", nil, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h, p := newIDHarness(t, "RUNNING")
			p.set(func() { p.publicInterface = tc.publicInterface })

			state, errs, warnings := createVM(t, h, p)

			if len(errs) != 0 || len(warnings) != 0 {
				t.Fatalf("diagnostics: %q %q", errs, warnings)
			}
			wantID(t, state, "primary_interface_id", nicMain)
			wantID(t, state, "public_interface_id", tc.wantPublic)
			sent := p.sent()
			status, nics := slices.Index(sent, "GET /api/v2/vms/7/status"), slices.Index(sent, localNetworksRequest)
			if status < 0 || nics < status {
				t.Errorf("requests = %v, want the local networks after the status read", sent)
			}
		})
	}
}

// A VM that did not become ready has one thing to say, the error: Create does not ask for its
// interfaces.
func TestVmInterfaceIDs_CreateOfAVMThatIsNotReady(t *testing.T) {
	h, p := newIDHarness(t, "ERROR")

	state, errs, warnings := createVM(t, h, p)

	if len(errs) != 1 || !strings.HasPrefix(errs[0], "Virtual Machine Not Ready") {
		t.Fatalf("errors = %q, want only that the VM is not ready", errs)
	}
	wantPrimaryWarning(t, warnings, false)
	wantID(t, state, "primary_interface_id", 0)
	if slices.Contains(p.sent(), localNetworksRequest) {
		t.Errorf("Create asked for the local networks: %v", p.sent())
	}
}
