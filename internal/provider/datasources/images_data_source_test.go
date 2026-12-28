package datasources

import (
	"context"
	"net/http/httptest"
	"reflect"
	"slices"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	dschema "github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

func imagesSchema(t *testing.T) dschema.Schema {
	t.Helper()
	var resp datasource.SchemaResponse
	NewImagesDataSource().Schema(context.Background(), datasource.SchemaRequest{}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("schema diagnostics: %v", resp.Diagnostics)
	}
	return resp.Schema
}

func TestImagesDataSource_SchemaMatchesModel(t *testing.T) {
	s := imagesSchema(t)
	assertTagsMatch(t, "images", reflect.TypeOf(ImagesDataSourceModel{}), s.Attributes)

	list, ok := s.Attributes["images"].(dschema.ListNestedAttribute)
	if !ok {
		t.Fatalf("images is not a ListNestedAttribute: %+v", s.Attributes["images"])
	}
	assertTagsMatch(t, "images[]", reflect.TypeOf(ImageModel{}), list.NestedObject.Attributes)
}

// readImages runs the data source Read, with no attribute set, against a panel answering body.
func readImages(t *testing.T, body string) []ImageModel {
	t.Helper()
	srv := httptest.NewServer(jsonHandler(body))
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

	s := imagesSchema(t)
	objType, ok := s.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	vals := make(map[string]tftypes.Value, len(objType.AttributeTypes))
	for name, typ := range objType.AttributeTypes {
		vals[name] = tftypes.NewValue(typ, nil)
	}
	resp := datasource.ReadResponse{State: tfsdk.State{Schema: s, Raw: tftypes.NewValue(objType, nil)}}
	(&ImagesDataSource{client: c}).Read(context.Background(),
		datasource.ReadRequest{Config: tfsdk.Config{Schema: s, Raw: tftypes.NewValue(objType, vals)}}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	var got ImagesDataSourceModel
	if diags := resp.State.Get(context.Background(), &got); diags.HasError() {
		t.Fatalf("read state: %v", diags)
	}
	return got.Images
}

// The three attributes of a template made from a VM are what the panel names, and null where it names
// nothing: with null fields, and without the fields, as an older panel answers. The other four stay
// as they were.
func TestImagesDataSource_VmTemplateAttributes(t *testing.T) {
	got := readImages(t, `{"success":true,"data":[`+
		`{"id":30,"isCustom":false,"name":null,"slug":"ubuntu-22.04","vmUserTemplateId":7,"vmUserTemplateName":"golden-web",`+
		`"projectId":101,"projectTag":"alpha-101"},`+
		`{"id":5,"isCustom":true,"name":"golden","slug":null,"vmUserTemplateId":null,"vmUserTemplateName":null,`+
		`"projectId":null,"projectTag":null},`+
		`{"id":2,"isCustom":false,"name":null,"slug":"ubuntu-22.04"}]}`)

	other := func(id int64, isCustom bool, name, slug string) ImageModel {
		return ImageModel{ID: types.Int64Value(id), Name: types.StringValue(name), Slug: types.StringValue(slug),
			IsCustom: types.BoolValue(isCustom), VmTemplateID: types.Int64Null(), VmTemplateName: types.StringNull(),
			OwnerProjectTag: types.StringNull()}
	}
	made := other(30, false, "", "ubuntu-22.04")
	made.VmTemplateID = types.Int64Value(7)
	made.VmTemplateName = types.StringValue("golden-web")
	made.OwnerProjectTag = types.StringValue("alpha-101")

	want := []ImageModel{made, other(5, true, "golden", ""), other(2, false, "", "ubuntu-22.04")}
	if !slices.Equal(got, want) {
		t.Errorf("images = %v, want %v", got, want)
	}
}
