package resources

import (
	"context"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// cannedReply is one HTTP answer of a fake panel.
type cannedReply struct {
	status int
	body   string
}

// schemaObjectType returns the Terraform object type of r's schema, and the schema.
func schemaObjectType(t *testing.T, r resource.Resource) (tftypes.Object, resource.SchemaResponse) {
	t.Helper()
	var sr resource.SchemaResponse
	r.Schema(context.Background(), resource.SchemaRequest{}, &sr)
	typ, ok := sr.Schema.Type().TerraformType(context.Background()).(tftypes.Object)
	if !ok {
		t.Fatal("schema type is not an object")
	}
	return typ, sr
}
