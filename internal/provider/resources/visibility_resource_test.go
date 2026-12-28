package resources

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// visibilityAnswerOf is the answer of the panel for the object of alpha-101, with the projects
// alpha-101, beta-102 and gamma-103, of which those of visible see it.
func visibilityAnswerOf(allProjects bool, visible ...int64) *client.Visibility {
	v := &client.Visibility{ProjectID: 101, ProjectTag: "alpha-101", AllProjects: allProjects}
	for _, project := range []client.VisibilityProject{
		{ID: 101, ProjectTag: "alpha-101"}, {ID: 102, ProjectTag: "beta-102"}, {ID: 103, ProjectTag: "gamma-103"},
	} {
		for _, id := range visible {
			project.IsVisible = project.IsVisible || id == project.ID
		}
		v.Projects = append(v.Projects, project)
	}
	return v
}

func TestVisibilityListedTags(t *testing.T) {
	for _, tc := range []struct {
		name    string
		prior   []string
		visible []int64
		want    []string
	}{
		{"the owner listed", []string{"alpha-101", "beta-102"}, []int64{101, 102}, []string{"alpha-101", "beta-102"}},
		{"the owner not listed is not added", []string{"beta-102"}, []int64{101, 102}, []string{"beta-102"}},
		{"a former name stays as written", []string{"former-102"}, []int64{101, 102}, []string{"former-102"}},
		{"two tags of one project stay", []string{"beta-102", "former-102"}, []int64{101, 102}, []string{"beta-102", "former-102"}},
		{"the owner stays without its link", []string{"alpha-101"}, []int64{102}, []string{"alpha-101", "beta-102"}},
		{"a project that no longer sees it goes", []string{"beta-102", "gamma-103"}, []int64{101, 103}, []string{"gamma-103"}},
		{"a project that sees it now comes", []string{"beta-102"}, []int64{101, 102, 103}, []string{"beta-102", "gamma-103"}},
		{"nothing but the owner is an empty list", []string{"beta-102"}, []int64{101}, []string{}},
		{"no prior list, as after an import", nil, []int64{101, 103}, []string{"gamma-103"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := listedTags(tc.prior, visibilityAnswerOf(false, tc.visible...)); !reflect.DeepEqual(got, tc.want) {
				t.Errorf("listedTags(%q) with %v visible = %q, want %q", tc.prior, tc.visible, got, tc.want)
			}
		})
	}
}

func TestVisibilityKeepWritten(t *testing.T) {
	set := func(tags ...attr.Value) types.Set { return types.SetValueMust(types.StringType, tags) }
	tags := func(tags ...string) types.Set {
		values := []attr.Value{}
		for _, tag := range tags {
			values = append(values, types.StringValue(tag))
		}
		return set(values...)
	}
	list := func(projectTag string, projectTags types.Set) visibilityModel {
		return visibilityModel{projectTags: projectTags, allProjects: types.BoolValue(false), projectTag: types.StringValue(projectTag)}
	}
	all := visibilityModel{projectTags: types.SetNull(types.StringType), allProjects: types.BoolValue(true), projectTag: types.StringValue("alpha-101")}
	unknownOwner := list("", tags("new-102"))
	unknownOwner.projectTag = types.StringUnknown()
	unknownElement := list("old-101", set(types.StringValue("new-102"), types.StringUnknown()))
	unknownMode := func(projectTag string, projectTags types.Set) visibilityModel {
		m := list(projectTag, projectTags)
		m.allProjects = types.BoolUnknown()
		return m
	}

	for _, tc := range []struct {
		name              string
		plan, state, want visibilityModel
	}{
		{
			name:  "the same projects written otherwise",
			plan:  list("old-101", tags("new-102", "gamma-103")),
			state: list("alpha-101", tags("beta-102", "gamma-103")),
			want:  list("alpha-101", tags("beta-102", "gamma-103")),
		},
		{
			name:  "the owner added to the list",
			plan:  list("alpha-101", tags("alpha-101", "beta-102")),
			state: list("alpha-101", tags("beta-102")),
			want:  list("alpha-101", tags("beta-102")),
		},
		{
			name:  "the owner left out of the list",
			plan:  list("alpha-101", tags("beta-102")),
			state: list("alpha-101", tags("alpha-101", "beta-102")),
			want:  list("alpha-101", tags("alpha-101", "beta-102")),
		},
		{
			name:  "the owner alone and an empty list",
			plan:  list("alpha-101", tags("alpha-101")),
			state: list("alpha-101", tags()),
			want:  list("alpha-101", tags()),
		},
		{
			name:  "two tags of one project",
			plan:  list("alpha-101", tags("beta-102", "former-102")),
			state: list("alpha-101", tags("beta-102")),
			want:  list("alpha-101", tags("beta-102")),
		},
		{
			name:  "another project",
			plan:  list("alpha-101", tags("gamma-103")),
			state: list("alpha-101", tags("beta-102")),
			want:  list("alpha-101", tags("gamma-103")),
		},
		{
			name:  "a tag without a number",
			plan:  list("alpha-101", tags("beta")),
			state: list("alpha-101", tags()),
			want:  list("alpha-101", tags("beta")),
		},
		{
			name:  "another owner",
			plan:  list("beta-102", tags()),
			state: list("alpha-101", tags()),
			want:  list("beta-102", tags()),
		},
		{name: "from a list to all projects", plan: all, state: list("alpha-101", tags()), want: all},
		{name: "from all projects to a list", plan: list("alpha-101", tags()), state: all, want: list("alpha-101", tags())},
		{name: "an unknown project_tag", plan: unknownOwner, state: list("alpha-101", tags("beta-102")),
			want: visibilityModel{projectTags: tags("beta-102"), allProjects: types.BoolValue(false), projectTag: types.StringUnknown()}},
		{name: "an unknown element", plan: unknownElement, state: list("alpha-101", tags("beta-102")),
			want: list("alpha-101", unknownElement.projectTags)},
		{name: "an unknown all_projects", plan: unknownMode("old-101", tags("alpha-101", "new-102")),
			state: list("alpha-101", tags("beta-102")), want: unknownMode("alpha-101", tags("beta-102"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := keepWritten(tc.plan, tc.state)
			if !got.projectTags.Equal(tc.want.projectTags) || !got.projectTag.Equal(tc.want.projectTag) {
				t.Errorf("keepWritten = %s, %s, want %s, %s", got.projectTag, got.projectTags, tc.want.projectTag, tc.want.projectTags)
			}
		})
	}
}

func TestVisibilityCheckMode(t *testing.T) {
	empty := types.SetValueMust(types.StringType, nil)
	null, unknown := types.SetNull(types.StringType), types.SetUnknown(types.StringType)
	for _, tc := range []struct {
		name        string
		allProjects types.Bool
		projectTags types.Set
		want        string
	}{
		{"a list", types.BoolValue(false), empty, ""},
		{"all projects", types.BoolValue(true), null, ""},
		{"both", types.BoolValue(true), empty, "Conflicting Visibility"},
		{"neither", types.BoolValue(false), null, "Missing Visibility"},
		{"neither, all_projects not written", types.BoolNull(), null, "Missing Visibility"},
		{"an unknown all_projects", types.BoolUnknown(), null, ""},
		{"all projects and an unknown list", types.BoolValue(true), unknown, ""},
		{"an unknown list", types.BoolNull(), unknown, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := checkVisibilityMode(tc.allProjects, tc.projectTags)
			got := ""
			if len(diags) > 0 {
				got = diags[0].Summary()
			}
			if got != tc.want {
				t.Errorf("checkVisibilityMode(%s, %s) = %q, want %q", tc.allProjects, tc.projectTags, got, tc.want)
			}
		})
	}
}

func TestVisibilityResolveTags(t *testing.T) {
	for _, tc := range []struct {
		name          string
		tags          []string
		sent, missing []string
	}{
		{"an empty list is the owner", nil, []string{"alpha-101"}, nil},
		{"current tags after that of the owner", []string{"former-103", "former-102"}, []string{"alpha-101", "gamma-103", "beta-102"}, nil},
		{"the owner once", []string{"former-101", "beta-102"}, []string{"alpha-101", "beta-102"}, nil},
		{"a project once", []string{"beta-102", "former-102"}, []string{"alpha-101", "beta-102"}, nil},
		{"every tag of no project", []string{"nope-999", "beta-102", "beta"}, []string{"alpha-101", "beta-102"}, []string{"nope-999", "beta"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			sent, _, missing := resolveTags(tc.tags, visibilityAnswerOf(false, 101))
			if !reflect.DeepEqual(sent, tc.sent) || !reflect.DeepEqual(missing, tc.missing) {
				t.Errorf("resolveTags(%q) = %q, missing %q, want %q, missing %q", tc.tags, sent, missing, tc.sent, tc.missing)
			}
		})
	}
}

func TestVisibilityCheckReplaced(t *testing.T) {
	asked := map[int64]bool{102: true}
	noOwner := visibilityAnswerOf(false, 101, 102)
	noOwner.ProjectID = 0
	for _, tc := range []struct {
		name        string
		answer      *client.Visibility
		allProjects bool
		want        string
	}{
		{"the list asked for", visibilityAnswerOf(false, 101, 102), false, ""},
		{"all projects, whichever see it", visibilityAnswerOf(true, 101), true, ""},
		{"a project not asked for", visibilityAnswerOf(false, 101, 102, 103), false, "changed it at the same time"},
		{"a project missing", visibilityAnswerOf(false, 101), false, "changed it at the same time"},
		{"the owner missing", visibilityAnswerOf(false, 102), false, "changed it at the same time"},
		{"a list instead of all projects", visibilityAnswerOf(false, 101, 102), true, "changed it at the same time"},
		{"all projects instead of a list", visibilityAnswerOf(true, 101, 102), false, "changed it at the same time"},
		{"no projectId", noOwner, false, "returned no owner project; state was preserved"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			diags := checkReplaced(tc.answer, tc.allProjects, asked)
			if tc.want == "" {
				if diags.HasError() {
					t.Errorf("unexpected diagnostics: %v", diags)
				}
				return
			}
			if len(diags) != 1 || !strings.Contains(diags[0].Detail(), tc.want) {
				t.Errorf("diagnostics = %v, want one with %q", diags, tc.want)
			}
		})
	}
}

func TestVisibilityErrorDetail(t *testing.T) {
	refusal := func(status, code int) error {
		return &client.APIError{StatusCode: status, Codes: []int{code}, Message: "panel text"}
	}
	const oldPanel = "The panel does not support managing visibility through API v2."
	for _, tc := range []struct {
		name   string
		err    error
		listed []string
		want   []string
	}{
		{"an unknown project_tag", refusal(400, 645), nil, []string{`project_tag "alpha-101"`, "[645]", "panel text"}},
		{"an unknown project_tag answered 404", refusal(404, 645), nil,
			[]string{`project_tag "alpha-101"`, "[645]", "panel text"}},
		{"a project of a list answered 404", refusal(404, 645), []string{"beta-102", "gamma-103"},
			[]string{`project_tag "alpha-101"`, `"beta-102", "gamma-103"`, "[645]", "panel text"}},
		{"no right answered 404", refusal(404, 714), nil,
			[]string{`project_tag "alpha-101"`, "owner project", "PROJECT_MANAGEMENT", "[714]", "panel text"}},
		{"a project of a list", refusal(400, 645), []string{"beta-102", "gamma-103"},
			[]string{`project_tag "alpha-101"`, `"beta-102", "gamma-103"`, "[645]", "panel text"}},
		{"no right", refusal(403, 714), nil,
			[]string{`project_tag "alpha-101"`, "owner project", "PROJECT_MANAGEMENT", "[714]", "panel text"}},
		{"an unhandled error", refusal(500, 627), nil,
			[]string{"does not support managing visibility through API v2 may answer like this", "[627]", "panel text"}},
		{"an old panel", refusal(404, 404), nil, []string{oldPanel, "[404]", "panel text"}},
		{"an old panel that does not allow the method", refusal(405, 405), nil, []string{oldPanel, "[405]", "panel text"}},
		{"another refusal", refusal(400, 650), nil, []string{"[650]", "panel text"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := visibilityErrorDetail(tc.err, "alpha-101", tc.listed)
			if strings.Contains(got, oldPanel) != slices.Contains(tc.want, oldPanel) {
				t.Errorf("detail %q: an old panel is named only for an unknown route", got)
			}
			for _, want := range tc.want {
				if !strings.Contains(got, want) {
					t.Errorf("detail %q does not have %q", got, want)
				}
			}
		})
	}
}

// A delete leaves the panel alone only after a create or an update of the same object went through
// completely; whatever else happened, the object is free for it.
func TestVisibilityDeleteAfterAChange(t *testing.T) {
	const removal = `{"allProjects":false,"projectTags":["alpha-101"]}`
	for _, tc := range []struct {
		name              string
		update, cancelled bool
		refused           bool
		shown             string // whether beta-102 sees the object, in the answer of the change
		removes           bool
	}{
		{name: "set by a create", shown: "true"},
		{name: "set by an update", update: true, shown: "true"},
		{name: "a refused replacement", refused: true, removes: true},
		{name: "another visibility answered", shown: "false", removes: true},
		{name: "a cancelled create", cancelled: true, removes: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var sent []string
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				body, _ := io.ReadAll(r.Body)
				shown := "false"
				if r.Method == http.MethodPut {
					sent = append(sent, string(body))
					if string(body) != removal {
						if tc.refused {
							w.WriteHeader(http.StatusBadRequest)
							_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":645,"message":"refused"}]}`))
							return
						}
						shown = tc.shown
					}
				}
				_, _ = w.Write([]byte(`{"success":true,"data":{"projectId":101,"projectTag":"alpha-101","allProjects":false,"projects":[` +
					`{"id":101,"projectTag":"alpha-101","isVisible":true},{"id":102,"projectTag":"beta-102","isVisible":` + shown + `}]}}`))
			}))
			t.Cleanup(server.Close)
			c, err := client.New(client.Config{APIBaseURL: server.URL, APIKeyID: "k", APISecretKey: "s", ProjectTag: "alpha-101"})
			if err != nil {
				t.Fatal(err)
			}
			r := &VisibilityResource{c: c, kind: client.VisibilityCustomImages, idName: "image_id"}

			var sr resource.SchemaResponse
			r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
			typ := sr.Schema.Type().TerraformType(context.Background())
			value := tftypes.NewValue(typ, map[string]tftypes.Value{
				"image_id": nirNum(5),
				"project_tags": tftypes.NewValue(tftypes.Set{ElementType: tftypes.String},
					[]tftypes.Value{nirStr("beta-102")}),
				"all_projects": tftypes.NewValue(tftypes.Bool, false),
				"project_tag":  nirStr("alpha-101"),
			})
			plan := tfsdk.Plan{Schema: sr.Schema, Raw: value}
			state := tfsdk.State{Schema: sr.Schema, Raw: value}

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			if tc.cancelled {
				cancel()
			}
			var failed bool
			if tc.update {
				resp := resource.UpdateResponse{State: state}
				r.Update(ctx, resource.UpdateRequest{Plan: plan, State: state}, &resp)
				failed = resp.Diagnostics.HasError()
			} else {
				resp := resource.CreateResponse{State: tfsdk.State{Schema: sr.Schema, Raw: tftypes.NewValue(typ, nil)}}
				r.Create(ctx, resource.CreateRequest{Plan: plan}, &resp)
				failed = resp.Diagnostics.HasError()
			}
			if failed != tc.removes {
				t.Fatalf("the change failed: %v, want %v", failed, tc.removes)
			}

			sent = nil
			var resp resource.DeleteResponse
			done := make(chan struct{})
			go func() {
				defer close(done)
				r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)
			}()
			select {
			case <-done:
			case <-time.After(10 * time.Second):
				t.Fatal("the object is still held")
			}
			if resp.Diagnostics.HasError() {
				t.Fatalf("delete: %v", resp.Diagnostics)
			}
			var want []string
			if tc.removes {
				want = []string{removal}
			}
			if !reflect.DeepEqual(sent, want) {
				t.Errorf("the delete sent %q, want %q", sent, want)
			}
		})
	}
}
