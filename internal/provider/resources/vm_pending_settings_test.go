package resources

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// The panel reports settings as pending while any cloud-init change of the VM waits for a restart,
// a new SSH key included. A refresh must go on: an error would block every plan, destroy too.

func wantOnlyRestartWarning(t *testing.T, diags diag.Diagnostics) {
	t.Helper()
	if diags.HasError() {
		t.Fatalf("a pending change must not fail the refresh: %v", diags)
	}
	if diags.WarningsCount() != 1 || !strings.Contains(diags.Warnings()[0].Detail(), "stop and start the virtual machine") {
		t.Fatalf("want one warning that names the restart, got %v", diags)
	}
}

func TestVmRead_PendingChangeDoesNotFailTheRefresh(t *testing.T) {
	for _, tc := range []struct{ name, actual string }{
		{"the DNS is the one of the state", "192.0.2.53"},
		{"the DNS is another one", "192.0.2.99"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newUpdateHarness(t, "RUNNING")
			previous := h.panel.extra
			h.panel.extra = func(w http.ResponseWriter, req *http.Request) bool {
				if req.URL.Path != vmPanelBase+"/dns" {
					return previous(w, req)
				}
				h.panel.ok(w, map[string]any{"nameserver": tc.actual, "configured": true, "pending": true,
					"reconcileRequired": false, "requiresGuestConfiguration": false})
				return true
			}
			resp := readVM(t, h, vmState().with("dns", vmStr("192.0.2.53")))
			wantOnlyRestartWarning(t, resp.Diagnostics)
			var after VmResourceModel
			if d := resp.State.Get(context.Background(), &after); d.HasError() {
				t.Fatal(d)
			}
			if after.DNS.ValueString() != tc.actual {
				t.Fatalf("dns in state %v, want %s", after.DNS, tc.actual)
			}
		})
	}
}

func TestVmGatewayRead_PendingChangeDoesNotFailTheRefresh(t *testing.T) {
	for _, tc := range []struct {
		name, actual string
		want         types.String
	}{
		{"the gateway is the one of the state", "192.0.2.1", types.StringValue("192.0.2.1")},
		{"the gateway is another one", "192.0.2.2", types.StringNull()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c, panel := newGatewayTestPanel(t, "RUNNING", &tc.actual)
			panel.vm.extra = func(w http.ResponseWriter, _ *http.Request) bool {
				panel.vm.ok(w, map[string]any{"interfaceId": 91, "networkId": 42, "gateway": tc.actual, "present": true,
					"pending": true, "reconcileRequired": false, "otherGatewayActive": false, "requiresGuestConfiguration": false})
				return true
			}
			state := gatewayState(t, "192.0.2.1", "192.0.2.1")
			resp := resource.ReadResponse{State: state}
			(&VmGatewayResource{client: c}).Read(context.Background(), resource.ReadRequest{State: state}, &resp)
			wantOnlyRestartWarning(t, resp.Diagnostics)
			var after VmGatewayResourceModel
			if d := resp.State.Get(context.Background(), &after); d.HasError() {
				t.Fatal(d)
			}
			if !after.Gateway.Equal(tc.want) || after.OwnedGateway.ValueString() != "192.0.2.1" {
				t.Fatalf("state %+v, want gateway %v", after, tc.want)
			}
		})
	}
}
