package resources

import (
	"context"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

var visibilityKinds = []struct {
	name string
	new  func() resource.Resource
}{
	{"local network", NewLocalNetworkVisibilityResource},
	{"security group", NewSecurityGroupVisibilityResource},
	{"custom image", NewCustomImageVisibilityResource},
	{"VM template", NewVmTemplateVisibilityResource},
}

// visibilityShown is a successful answer for the object of alpha-101, which beta-102 sees or not.
func visibilityShown(owner int, beta bool) string {
	return fmt.Sprintf(`{"success":true,"data":{"projectId":%d,"projectTag":"alpha-101","allProjects":false,"projects":[`+
		`{"id":101,"projectTag":"alpha-101","isVisible":true},{"id":102,"projectTag":"beta-102","isVisible":%v},`+
		`{"id":103,"projectTag":"gamma-103","isVisible":false}]}}`, owner, beta)
}

type visibilityRun struct {
	diags         diag.Diagnostics
	before, after tftypes.Value // the state given to the operation and the one it left
	sent          []string      // the methods of the requests
}

// runVisibility runs one operation against a panel whose answers handle writes. A create and an update
// ask for beta-102; the state of the update, the read and the delete lists gamma-103.
func runVisibility(t *testing.T, newResource func() resource.Resource, operation string,
	handle func(w http.ResponseWriter, method string)) visibilityRun {
	t.Helper()
	var run visibilityRun
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		run.sent = append(run.sent, r.Method)
		handle(w, r.Method)
	}))
	defer server.Close()
	c, err := client.New(client.Config{APIBaseURL: server.URL, APIKeyID: "k", APISecretKey: "s", ProjectTag: "alpha-101"})
	if err != nil {
		t.Fatal(err)
	}
	r, ok := newResource().(*VisibilityResource)
	if !ok {
		t.Fatal("the resource is not a VisibilityResource")
	}
	r.c = c

	ctx := context.Background()
	var sr resource.SchemaResponse
	r.Schema(ctx, resource.SchemaRequest{}, &sr)
	typ := sr.Schema.Type().TerraformType(ctx)
	value := func(tag string) tftypes.Value {
		return tftypes.NewValue(typ, map[string]tftypes.Value{
			r.idName: nirNum(5),
			"project_tags": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String},
				[]tftypes.Value{nirStr(tag)}),
			"all_projects": tftypes.NewValue(tftypes.Bool, false),
			"project_tag":  nirStr("alpha-101"),
		})
	}
	none := tftypes.NewValue(typ, nil)
	plan := tfsdk.Plan{Schema: sr.Schema, Raw: value("beta-102")}
	prior := tfsdk.State{Schema: sr.Schema, Raw: value("gamma-103")}
	run.before = prior.Raw

	switch operation {
	case "create":
		run.before = none
		resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: none}}
		r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
		run.diags, run.after = resp.Diagnostics, resp.State.Raw
	case "update":
		resp := resource.UpdateResponse{State: prior}
		r.Update(ctx, resource.UpdateRequest{Plan: plan, State: prior}, &resp)
		run.diags, run.after = resp.Diagnostics, resp.State.Raw
	case "read":
		resp := resource.ReadResponse{State: prior}
		r.Read(ctx, resource.ReadRequest{State: prior}, &resp)
		run.diags, run.after = resp.Diagnostics, resp.State.Raw
	case "delete":
		resp := resource.DeleteResponse{State: prior}
		r.Delete(ctx, resource.DeleteRequest{State: prior}, &resp)
		run.diags, run.after = resp.Diagnostics, resp.State.Raw
	default:
		t.Fatalf("unknown operation %q", operation)
	}
	return run
}

// Every refusal of every request of every operation is an error with the code and the text of the
// panel, and leaves the state as it was. Only an unknown route is explained as a panel without the
// methods.
func TestVisibilityRefusedOperations(t *testing.T) {
	const oldPanel = "The panel does not support managing visibility through API v2."
	type refusal struct{ status, code int }
	common := []refusal{{400, 645}, {403, 714}, {500, 627}, {404, 404}, {405, 405}}
	// Refusals of a replacement only: a read of a missing object removes the resource.
	replacing := append([]refusal{{400, 650}, {400, 703}}, common...)

	for _, kind := range visibilityKinds {
		for _, tc := range []struct {
			operation, method string
			refusals          []refusal
		}{
			{"create", http.MethodGet, common},
			{"create", http.MethodPut, replacing},
			{"update", http.MethodGet, common},
			{"update", http.MethodPut, replacing},
			{"read", http.MethodGet, common},
			// A delete of a missing object succeeds.
			{"delete", http.MethodPut, append([]refusal{{400, 650}}, common...)},
		} {
			for _, refused := range tc.refusals {
				name := fmt.Sprintf("%s/%s %s answered %d", kind.name, tc.operation, tc.method, refused.code)
				t.Run(name, func(t *testing.T) {
					run := runVisibility(t, kind.new, tc.operation, func(w http.ResponseWriter, method string) {
						if method != tc.method {
							_, _ = w.Write([]byte(visibilityShown(101, false)))
							return
						}
						w.WriteHeader(refused.status)
						_, _ = fmt.Fprintf(w, `{"success":false,"errors":[{"code":%d,"message":"panel text"}]}`, refused.code)
					})
					errors := run.diags.Errors()
					if len(errors) != 1 {
						t.Fatalf("diagnostics = %v, want one error", run.diags)
					}
					detail := errors[0].Detail()
					for _, want := range []string{fmt.Sprintf("[%d]", refused.code), "panel text"} {
						if !strings.Contains(detail, want) {
							t.Errorf("detail %q does not have %q", detail, want)
						}
					}
					unknownRoute := refused.code == 404 || refused.code == 405
					if strings.Contains(detail, oldPanel) != unknownRoute {
						t.Errorf("detail %q: a panel without the methods is named = %v, want %v", detail, !unknownRoute, unknownRoute)
					}
					if !run.after.Equal(run.before) {
						t.Errorf("the state is %s, want it left as %s", run.after, run.before)
					}
					if last := run.sent[len(run.sent)-1]; last != tc.method {
						t.Errorf("requests %q: something was sent after the refused %s", run.sent, tc.method)
					}
				})
			}
		}
	}
}

// A successful answer of a replacement that does not show what was asked for is an error too, and
// nothing of it or of the plan gets into the state.
func TestVisibilityUnconfirmedReplacement(t *testing.T) {
	for _, kind := range visibilityKinds {
		for _, operation := range []string{"create", "update"} {
			for _, tc := range []struct{ name, answer, want string }{
				{"another visibility", visibilityShown(101, false), "changed it at the same time"},
				{"no owner", visibilityShown(0, true), "state was preserved"},
			} {
				t.Run(kind.name+"/"+operation+" answered "+tc.name, func(t *testing.T) {
					run := runVisibility(t, kind.new, operation, func(w http.ResponseWriter, method string) {
						if method == http.MethodPut {
							_, _ = w.Write([]byte(tc.answer))
							return
						}
						_, _ = w.Write([]byte(visibilityShown(101, false)))
					})
					errors := run.diags.Errors()
					if len(errors) != 1 || !strings.Contains(errors[0].Detail(), tc.want) {
						t.Fatalf("diagnostics = %v, want one error with %q", run.diags, tc.want)
					}
					if !run.after.Equal(run.before) {
						t.Errorf("the state is %s, want it left as %s", run.after, run.before)
					}
				})
			}
		}
	}
}
