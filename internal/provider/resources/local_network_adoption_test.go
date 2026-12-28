package resources

import (
	"context"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// Tests of the create of prodata_local_network when the panel answers that the name is taken (614):
// the provider adopts only a network of the project of the resource.

const localNetworkNameTaken = `{"success":false,"errors":[{"code":614,"message":"the name is taken"}]}`

// createTakenLocalNetwork creates "app-net" with 10.0.0.0/24 in the project of projectTag against a
// panel that refuses the name and lists the networks. The project of the provider is another one.
func createTakenLocalNetwork(t *testing.T, projectTag, list string) resource.CreateResponse {
	t.Helper()
	c := securityGroupClient(t, func(w http.ResponseWriter, req *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		if req.URL.Path != "/panel-main/api/v2/local-networks" {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
		switch req.Method {
		case http.MethodPost:
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(localNetworkNameTaken))
		case http.MethodGet:
			if got := req.Header.Get("X-Project-Tag"); got != projectTag {
				t.Errorf("the list is asked of project %q, want %q", got, projectTag)
			}
			_, _ = w.Write([]byte(`{"success":true,"data":[` + list + `]}`))
		default:
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
	})
	r := &LocalNetworkResource{client: c}
	planned := securityGroupState(t, r, &LocalNetworkResourceModel{
		ID:         types.Int64Unknown(),
		Region:     types.StringUnknown(),
		ProjectTag: types.StringValue(projectTag),
		Name:       types.StringValue("app-net"),
		CIDR:       types.StringValue("10.0.0.0/24"),
		Gateway:    types.StringValue("10.0.0.1"),
	})
	resp := resource.CreateResponse{State: tfsdk.State{Schema: planned.Schema}}
	resp.State.RemoveResource(context.Background())
	r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan(planned)}, &resp)
	return resp
}

func TestLocalNetworkCreateAdoptsTheNetworkOfItsProject(t *testing.T) {
	for _, tc := range []struct {
		name, list string
		wantID     int64
	}{
		{
			name:   "a panel that names no owner",
			list:   `{"id":3,"name":"app-net","cidr":"10.0.0.0/24","gateway":"10.0.0.1"}`,
			wantID: 3,
		},
		{
			name: "an own and a shared network of one name",
			list: `{"id":1,"name":"app-net","cidr":"10.9.0.0/24","gateway":"10.9.0.1","projectId":101,"projectTag":"alpha-101"},` +
				`{"id":5,"name":"app-net","cidr":"10.0.0.0/24","gateway":"10.0.0.1","projectId":102,"projectTag":"beta-102"}`,
			wantID: 5,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := createTakenLocalNetwork(t, "beta-102", tc.list)
			if resp.Diagnostics.HasError() {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			var got LocalNetworkResourceModel
			if d := resp.State.Get(context.Background(), &got); d.HasError() {
				t.Fatal(d)
			}
			if got.ID.ValueInt64() != tc.wantID {
				t.Errorf("adopted id = %d, want %d", got.ID.ValueInt64(), tc.wantID)
			}
		})
	}
}

func TestLocalNetworkCreateRefusesATakenName(t *testing.T) {
	const panelError = "api error [614] (http 400): the name is taken"
	for _, tc := range []struct {
		name, list, summary, detail string
	}{
		{
			name:    "a shared network with another address",
			list:    `{"id":1,"name":"app-net","cidr":"10.9.0.0/24","gateway":"10.9.0.1","projectId":101,"projectTag":"alpha-101"}`,
			summary: "Local Network Belongs to Another Project",
			detail: `A local network named "app-net" already exists in project "alpha-101", which shows it to this project. ` +
				`Local network names are unique within the company and region: choose a different name, or read the ` +
				`existing network with the prodata_local_network data source. Original error: ` + panelError,
		},
		{
			name:    "an own network with another address",
			list:    `{"id":5,"name":"app-net","cidr":"10.9.0.0/24","gateway":"10.9.0.1","projectId":102,"projectTag":"beta-102"}`,
			summary: "Conflicting Local Network",
			detail: `a local network named "app-net" already exists with cidr "10.9.0.0/24" and gateway "10.9.0.1", ` +
				`which differ from the configured cidr "10.0.0.0/24" and gateway "10.0.0.1". Import the existing ` +
				`network (terraform import) or choose a different name — refusing to adopt a mismatched network, ` +
				`which would force a destroy/recreate on every apply.`,
		},
		{
			name:    "no network of that name in the list",
			list:    `{"id":5,"name":"other-net","cidr":"10.0.0.0/24","gateway":"10.0.0.1","projectId":102,"projectTag":"beta-102"}`,
			summary: "Unable to Create Local Network",
			detail: `network "app-net" already exists but failed to look it up: local network "app-net" not found in list ` +
				`(original error: ` + panelError + `)`,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp := createTakenLocalNetwork(t, "beta-102", tc.list)
			errs := resp.Diagnostics.Errors()
			if len(errs) != 1 {
				t.Fatalf("diagnostics = %v, want one error %q", resp.Diagnostics, tc.summary)
			}
			if errs[0].Summary() != tc.summary || errs[0].Detail() != tc.detail {
				t.Errorf("error = %q: %q\nwant %q: %q", errs[0].Summary(), errs[0].Detail(), tc.summary, tc.detail)
			}
			if !resp.State.Raw.IsNull() {
				t.Errorf("a refused create wrote state: %v", resp.State.Raw)
			}
		})
	}
}
