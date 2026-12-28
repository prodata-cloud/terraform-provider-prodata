package datasources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// readVMDataSource reads data.prodata_vm of VM 7 against a panel that answers the VM with the
// fields of extra added, and the local networks with nics, or with the status nicsStatus when that
// is not 0.
func readVMDataSource(t *testing.T, extra map[string]any, nics []map[string]any, nicsStatus int, nicsBody string) datasource.ReadResponse {
	t.Helper()
	answer := func(w http.ResponseWriter, data any) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	}
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.Method + " " + r.URL.Path {
		case "GET /panel-main/api/v2/vms/7":
			vm := map[string]any{"id": 7, "name": "web", "status": "RUNNING", "localNetworkId": 42, "privateIp": "192.0.2.10"}
			for k, v := range extra {
				vm[k] = v
			}
			answer(w, vm)
		case "GET /panel-main/api/v2/vms/7/local-networks":
			if r.URL.RawQuery != "projectTag=chosen&region=OVERRIDE" {
				t.Errorf("local networks asked with %q, want the region and project of the data source", r.URL.RawQuery)
			}
			if nicsStatus != 0 {
				w.WriteHeader(nicsStatus)
				_, _ = w.Write([]byte(nicsBody))
				return
			}
			answer(w, nics)
		default:
			t.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(server.Close)
	c, err := client.New(client.Config{APIBaseURL: server.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatal(err)
	}

	var sch datasource.SchemaResponse
	NewVmDataSource().Schema(context.Background(), datasource.SchemaRequest{}, &sch)
	typ, ok := sch.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("the schema type is not an object")
	}
	values := map[string]tftypes.Value{}
	for name, at := range typ.AttributeTypes {
		values[name] = tftypes.NewValue(at, nil)
	}
	values["id"] = tftypes.NewValue(tftypes.Number, 7)
	values["region"] = tftypes.NewValue(tftypes.String, "OVERRIDE")
	values["project_tag"] = tftypes.NewValue(tftypes.String, "chosen")

	d := &VmDataSource{client: c}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: sch.Schema, Raw: tftypes.NewValue(typ, nil)}}
	d.Read(context.Background(), datasource.ReadRequest{Config: tfsdk.Config{Schema: sch.Schema, Raw: tftypes.NewValue(typ, values)}}, &resp)
	return resp
}

func TestVmDataSource_InterfaceIDs(t *testing.T) {
	nics := []map[string]any{
		{"id": 95, "networkId": 999, "ip": "10.9.0.5", "gateway": "10.9.0.1", "primary": true},
		{"id": 91, "networkId": 42, "ip": "192.0.2.10", "primary": true},
	}
	for _, tc := range []struct {
		name       string
		extra      map[string]any
		nics       []map[string]any
		status     int
		body       string
		primary    int64 // 0 for null
		public     int64
		publicIP   string
		warnAboutP bool
	}{
		{name: "a public IP", extra: map[string]any{"publicIp": "203.0.113.10", "publicIpId": 42, "publicInterfaceId": 501},
			nics: nics, primary: 91, public: 501, publicIP: "203.0.113.10"},
		{name: "no public IP", extra: map[string]any{"publicInterfaceId": nil}, nics: nics, primary: 91},
		{name: "an address attached in the panel", extra: map[string]any{"publicIp": nil, "publicIpId": nil, "publicInterfaceId": 501},
			nics: nics, primary: 91, public: 501},
		{name: "an older panel", extra: map[string]any{"publicIp": "203.0.113.10", "publicIpId": 42},
			nics: nics, primary: 91, publicIP: "203.0.113.10"},
		{name: "no interface in the network", nics: []map[string]any{}},
		{name: "the local networks fail", status: http.StatusInternalServerError,
			body: `{"success":false,"errors":[{"code":627,"message":"unavailable"}]}`, warnAboutP: true},
		{name: "a panel without the local networks", status: http.StatusNotFound, body: "not found"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := readVMDataSource(t, tc.extra, tc.nics, tc.status, tc.body)

			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected errors: %v", resp.Diagnostics)
			}
			warnings := resp.Diagnostics.Warnings()
			if tc.warnAboutP {
				if len(warnings) != 1 || !strings.Contains(warnings[0].Detail(), "primary_interface_id") {
					t.Errorf("warnings = %v, want one about primary_interface_id", warnings)
				}
			} else if len(warnings) != 0 {
				t.Errorf("unexpected warnings: %v", warnings)
			}
			for name, want := range map[string]int64{"primary_interface_id": tc.primary, "public_interface_id": tc.public} {
				var got types.Int64
				if d := resp.State.GetAttribute(context.Background(), path.Root(name), &got); d.HasError() {
					t.Fatalf("reading %s: %v", name, d)
				}
				if (want == 0 && !got.IsNull()) || (want != 0 && got.ValueInt64() != want) {
					t.Errorf("%s = %v, want %d (0 for null)", name, got, want)
				}
			}
			var ip types.String
			if d := resp.State.GetAttribute(context.Background(), path.Root("public_ip"), &ip); d.HasError() {
				t.Fatal(d)
			}
			if ip.ValueString() != tc.publicIP {
				t.Errorf("public_ip = %v, want %q", ip, tc.publicIP)
			}
		})
	}
}

// The description says what public_interface_id is and when it is null.
func TestVmDataSource_PublicInterfaceIDDescription(t *testing.T) {
	var sch datasource.SchemaResponse
	NewVmDataSource().Schema(context.Background(), datasource.SchemaRequest{}, &sch)
	for _, name := range []string{"primary_interface_id", "public_interface_id"} {
		a, ok := sch.Schema.Attributes[name]
		if !ok {
			t.Fatalf("data.prodata_vm has no %s", name)
		}
		if !a.IsComputed() || a.IsOptional() || a.IsRequired() {
			t.Errorf("%s must be Computed only", name)
		}
	}
	text := sch.Schema.Attributes["public_interface_id"].GetMarkdownDescription()
	for _, want := range []string{"`interface_id`", "`public_ip` is empty", "attached to the VM in the panel",
		"null when the VM has no public interface or the panel does not report"} {
		if !strings.Contains(text, want) {
			t.Errorf("description of public_interface_id does not say %q: %s", want, text)
		}
	}
}
