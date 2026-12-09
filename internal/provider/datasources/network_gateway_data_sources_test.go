package datasources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

func gatewayDSClient(t *testing.T, h http.HandlerFunc) *client.Client {
	t.Helper()
	srv := httptest.NewServer(h)
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	return c
}

func readDataSource(t *testing.T, d datasource.DataSource, set map[string]tftypes.Value) datasource.ReadResponse {
	t.Helper()
	var sr datasource.SchemaResponse
	d.Schema(context.Background(), datasource.SchemaRequest{}, &sr)
	typ, ok := sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	vals := map[string]tftypes.Value{}
	for k, at := range typ.AttributeTypes {
		vals[k] = tftypes.NewValue(at, nil)
	}
	for k, v := range set {
		vals[k] = v
	}
	cfg := tfsdk.Config{Schema: sr.Schema, Raw: tftypes.NewValue(typ, vals)}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, nil)}}
	d.Read(context.Background(), datasource.ReadRequest{Config: cfg}, &resp)
	return resp
}

func TestGatewayCandidates_ListsTheNetworksRouters(t *testing.T) {
	c := gatewayDSClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel-main/api/v2/local-networks/7/gateway-candidates" || r.URL.Query().Get("type") != "ROUTER" || r.URL.Query().Get("projectTag") != "p-7" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":[
			{"type":"ROUTER","id":41,"name":"edge","role":"ROUTER","status":"STATUS_RUNNING","interfaceId":9,"address":"10.0.0.1","unavailableReason":null},
			{"type":"ROUTER","id":42,"name":"cold","role":"ROUTER","status":"STATUS_STOPPED","interfaceId":null,"address":"10.0.0.2","unavailableReason":"NOT_RUNNING"}]}`))
	})
	resp := readDataSource(t, &GatewayCandidatesDataSource{client: c}, map[string]tftypes.Value{
		"network_id": tftypes.NewValue(tftypes.Number, 7), "type": tftypes.NewValue(tftypes.String, "ROUTER"),
		"project_tag": tftypes.NewValue(tftypes.String, "p-7")})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var m gatewayCandidatesModel
	resp.State.Get(context.Background(), &m)
	if len(m.Candidates) != 2 || !m.Candidates[0].Available.ValueBool() || m.Candidates[0].InterfaceID.ValueInt64() != 9 ||
		m.Candidates[1].Available.ValueBool() || m.Candidates[1].UnavailableReason.ValueString() != "NOT_RUNNING" || !m.Candidates[1].InterfaceID.IsNull() {
		t.Errorf("candidates = %+v", m.Candidates)
	}
}

func TestLocalNetworkConnectivity(t *testing.T) {
	c := gatewayDSClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/panel-main/api/v2/local-networks/7/connectivity" {
			t.Errorf("unexpected request %s", r.URL.RequestURI())
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"success":true,"data":{"routerConnected":true,"routerHasPublicIp":true,"internetEnabled":false}}`))
	})
	resp := readDataSource(t, &LocalNetworkConnectivityDataSource{client: c}, map[string]tftypes.Value{"network_id": tftypes.NewValue(tftypes.Number, 7)})
	if resp.Diagnostics.HasError() {
		t.Fatal(resp.Diagnostics)
	}
	var m localNetworkConnectivityModel
	resp.State.Get(context.Background(), &m)
	if !m.RouterConnected.ValueBool() || !m.RouterHasPublicIP.ValueBool() || m.InternetEnabled.ValueBool() {
		t.Errorf("connectivity = %+v", m)
	}
}
