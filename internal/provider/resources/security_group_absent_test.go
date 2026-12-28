package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// What the panel says about a group or a binding that is not there, and what a refused creation of a
// binding leaves behind.

// A destroy of what is gone already succeeds: the panel answers it with code 703.
func TestSecurityGroupDeleteOfWhatIsGoneSucceeds(t *testing.T) {
	for _, tc := range []struct {
		name, path string
		resource   func(c *SecurityGroupAttachmentResource) (resource.Resource, any)
	}{
		{"group", "/panel-main/api/v2/security-groups/7", func(c *SecurityGroupAttachmentResource) (resource.Resource, any) {
			return &SecurityGroupResource{c: c.c}, &SecurityGroupModel{ID: types.Int64Value(7), Name: types.StringValue("web"),
				Rules: types.ListNull(types.ObjectType{AttrTypes: securityGroupRuleTypes})}
		}},
		{"binding", sgOldBinding, func(c *SecurityGroupAttachmentResource) (resource.Resource, any) {
			m := sgAttachmentModel(types.StringValue("7/8/9"), 9)
			return c, &m
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := 0
			c := securityGroupClient(t, func(w http.ResponseWriter, req *http.Request) {
				asked++
				if req.Method != http.MethodDelete || req.URL.Path != tc.path {
					t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
				}
				w.WriteHeader(http.StatusBadRequest)
				_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": 703, "message": "not found"}}})
			})
			r, model := tc.resource(&SecurityGroupAttachmentResource{c: c})
			state := securityGroupState(t, r, model)
			resp := resource.DeleteResponse{State: state}

			r.Delete(context.Background(), resource.DeleteRequest{State: state}, &resp)

			if resp.Diagnostics.HasError() || asked != 1 {
				t.Errorf("Delete asked %d times and said %v, want one request and success", asked, resp.Diagnostics)
			}
		})
	}
}

// A refused creation of a binding records nothing, so that a binding that was never made is not in
// the state even before a refresh.
func TestSecurityGroupAttachmentRefusedCreateLeavesNoState(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer sgAnswer
	}{
		{"the group has no rules", sgAnswer{status: 400, code: 609}},
		{"another group is on the interface", sgAnswer{status: 409, code: 631}},
		{"the hypervisor refuses", sgAnswer{status: 400, code: 632}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			panel := &sgRecorder{}
			r := panel.resource(t, map[string]sgAnswer{http.MethodPut: tc.answer})
			model := sgAttachmentModel(types.StringUnknown(), 9)
			planned := securityGroupState(t, r, &model)
			none := tfsdk.State{Schema: planned.Schema, Raw: tftypes.NewValue(planned.Raw.Type(), nil)}
			resp := resource.CreateResponse{State: none}

			r.Create(context.Background(), resource.CreateRequest{Plan: tfsdk.Plan(planned)}, &resp)

			if errs := resp.Diagnostics.Errors(); len(errs) != 1 || errs[0].Summary() != "Unable to Attach Security Group" {
				t.Errorf("diagnostics = %v, want one refusal to attach", resp.Diagnostics)
			}
			if !resp.State.Raw.IsNull() {
				t.Errorf("the state holds %v after a refused creation", resp.State.Raw)
			}
		})
	}
}
