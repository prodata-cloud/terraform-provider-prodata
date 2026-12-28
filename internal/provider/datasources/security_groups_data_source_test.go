package datasources

import (
	"context"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func securityGroupsSchema(t *testing.T) dschema.Schema {
	t.Helper()
	var resp datasource.SchemaResponse
	NewSecurityGroupsDataSource().Schema(context.Background(), datasource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

func TestSecurityGroupsDataSource_SchemaMatchesModel(t *testing.T) {
	s := securityGroupsSchema(t)
	assertTagsMatch(t, "security_groups", reflect.TypeOf(SecurityGroupsDataSourceModel{}), s.Attributes)

	list, ok := s.Attributes["security_groups"].(dschema.ListNestedAttribute)
	if !ok {
		t.Fatalf("security_groups is not a ListNestedAttribute: %+v", s.Attributes["security_groups"])
	}
	assertTagsMatch(t, "security_groups[]", reflect.TypeOf(SecurityGroupModel{}), list.NestedObject.Attributes)
}

// readSecurityGroups runs the data source Read, with no attribute set, against a fake panel.
func readSecurityGroups(t *testing.T, handler http.HandlerFunc) datasource.ReadResponse {
	t.Helper()
	srv := httptest.NewServer(handler)
	t.Cleanup(srv.Close)

	c, err := client.New(client.Config{
		APIBaseURL:   srv.URL,
		APIKeyID:     "test-key",
		APISecretKey: "test-secret",
		Region:       "TEST",
		ProjectTag:   "beta-102",
	})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	s := securityGroupsSchema(t)
	objType, ok := s.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, nil)}}
	(&SecurityGroupsDataSource{client: c}).Read(context.Background(),
		datasource.ReadRequest{Config: tfsdk.Config{Schema: s, Raw: tftypes.NewValue(objType, vals)}}, &resp)
	return resp
}

// The owner is null when the panel does not name it, and the tag of the answer when it does.
func TestSecurityGroupsDataSource_OwnerProjectTag(t *testing.T) {
	resp := readSecurityGroups(t, jsonHandler(`{"success":true,"data":[`+
		`{"id":1,"name":"unnamed","rules":[]},`+
		`{"id":2,"name":"null","rules":[],"projectId":null,"projectTag":null},`+
		`{"id":3,"name":"named","rules":[],"projectId":101,"projectTag":"alpha-101"}]}`))

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	var got SecurityGroupsDataSourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("read state: %v", diags)
	}
	want := []SecurityGroupModel{
		{types.Int64Value(1), types.StringValue("unnamed"), types.StringNull()},
		{types.Int64Value(2), types.StringValue("null"), types.StringNull()},
		{types.Int64Value(3), types.StringValue("named"), types.StringValue("alpha-101")},
	}
	if !slices.Equal(got.SecurityGroups, want) {
		t.Errorf("security_groups = %v, want %v", got.SecurityGroups, want)
	}
}

// A panel without the security group routes answers a bare 404, which is not an empty list.
func TestSecurityGroupsDataSource_PanelWithoutSecurityGroups(t *testing.T) {
	resp := readSecurityGroups(t, func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusNotFound)
	})

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "Unable to List Security Groups" {
		t.Fatalf("diagnostics = %v, want the one error of the list", resp.Diagnostics)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("state = %v, want none", resp.State.Raw)
	}
}

// The request names the region and the project of the data source rather than those of the provider,
// and the list keeps the order of the panel, which here is neither by id nor by name.
func TestSecurityGroupsDataSource_ScopeAndOrder(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if region, project := r.Header.Get("X-Region"), r.Header.Get("X-Project-Tag"); region != "OTHER" || project != "gamma-103" {
			t.Errorf("request for region %q and project %q, want OTHER and gamma-103", region, project)
		}
		jsonHandler(`{"success":true,"data":[`+
			`{"id":9,"name":"bravo","rules":[]},`+
			`{"id":2,"name":"charlie","rules":[]},`+
			`{"id":5,"name":"alpha","rules":[]}]}`)(w, r)
	}))
	t.Cleanup(srv.Close)

	c, err := client.New(client.Config{
		APIBaseURL:   srv.URL,
		APIKeyID:     "test-key",
		APISecretKey: "test-secret",
		Region:       "TEST",
		ProjectTag:   "beta-102",
	})
	if err != nil {
		t.Fatalf("create client: %v", err)
	}

	s := securityGroupsSchema(t)
	objType, ok := s.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	vals["region"] = tftypes.NewValue(tftypes.String, "OTHER")
	vals["project_tag"] = tftypes.NewValue(tftypes.String, "gamma-103")
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, nil)}}
	(&SecurityGroupsDataSource{client: c}).Read(context.Background(),
		datasource.ReadRequest{Config: tfsdk.Config{Schema: s, Raw: tftypes.NewValue(objType, vals)}}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	var got SecurityGroupsDataSourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("read state: %v", diags)
	}
	ids := make([]int64, len(got.SecurityGroups))
	for i, group := range got.SecurityGroups {
		ids[i] = group.ID.ValueInt64()
	}
	if want := []int64{9, 2, 5}; !slices.Equal(ids, want) {
		t.Errorf("ids of security_groups = %v, want %v", ids, want)
	}
}

// A project without groups gets an empty list, not a null one.
func TestSecurityGroupsDataSource_EmptyList(t *testing.T) {
	resp := readSecurityGroups(t, jsonHandler(`{"success":true,"data":[]}`))

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	var got SecurityGroupsDataSourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("read state: %v", diags)
	}
	if got.SecurityGroups == nil || len(got.SecurityGroups) != 0 {
		t.Errorf("security_groups = %#v, want an empty list", got.SecurityGroups)
	}
}

// A refusal of the panel reaches the user with its code and its text.
func TestSecurityGroupsDataSource_PanelRefusal(t *testing.T) {
	resp := readSecurityGroups(t, func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"success":false,"errors":[{"code":714,"message":"no access to the project"}]}`))
	})

	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "Unable to List Security Groups" {
		t.Fatalf("diagnostics = %v, want the one error of the list", resp.Diagnostics)
	}
	for _, part := range []string{"714", "no access to the project"} {
		if !strings.Contains(errs[0].Detail(), part) {
			t.Errorf("detail = %q, want it to contain %q", errs[0].Detail(), part)
		}
	}
}
