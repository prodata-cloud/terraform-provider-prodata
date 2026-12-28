package resources

import (
	"context"
	"fmt"
	"strconv"
	"strings"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                = &SecurityGroupAttachmentResource{}
	_ resource.ResourceWithConfigure   = &SecurityGroupAttachmentResource{}
	_ resource.ResourceWithImportState = &SecurityGroupAttachmentResource{}
	_ resource.ResourceWithModifyPlan  = &SecurityGroupAttachmentResource{}
)

// oldInterfaceDetached is the key of the private state that says the group has left the interface
// of the state in a change of interface_id that the new interface did not take. The old one is free
// for another attachment, so nothing may be detached from it on behalf of this one.
const oldInterfaceDetached = "old_interface_detached"

type SecurityGroupAttachmentResource struct{ c *client.Client }

type SecurityGroupAttachmentModel struct {
	ID          types.String `tfsdk:"id"`
	GroupID     types.Int64  `tfsdk:"security_group_id"`
	VmID        types.Int64  `tfsdk:"vm_id"`
	InterfaceID types.Int64  `tfsdk:"interface_id"`
	Region      types.String `tfsdk:"region"`
	ProjectTag  types.String `tfsdk:"project_tag"`
}

func NewSecurityGroupAttachmentResource() resource.Resource {
	return &SecurityGroupAttachmentResource{}
}

func (r *SecurityGroupAttachmentResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_group_attachment"
}

func (r *SecurityGroupAttachmentResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	id := func(description string, modifiers ...planmodifier.Int64) schema.Int64Attribute {
		return schema.Int64Attribute{Required: true, MarkdownDescription: description,
			Validators: []validator.Int64{int64validator.AtLeast(1)}, PlanModifiers: modifiers}
	}
	replace := int64planmodifier.RequiresReplace()
	resp.Schema = schema.Schema{MarkdownDescription: "Binds a security group to one VM interface. Once a group is attached, incoming traffic that its rules do not allow is blocked. Only one group may manage an interface. Destroy detaches only the specified group's binding.",
		Attributes: map[string]schema.Attribute{
			"id":                schema.StringAttribute{Computed: true, MarkdownDescription: "Composite group_id/vm_id/interface_id identifier."},
			"security_group_id": id("Security group ID. The group must contain at least one rule.", replace),
			"vm_id":             id("Platform VM ID.", replace),
			"interface_id":      id("Stable VM interface row ID (not the net0/net1 index). Changing it moves the attachment to that interface without replacing it: the group is detached from the old interface first and then attached to the new one."),
			"region":            securityGroupScopeAttribute("Region context. Defaults to the provider region; changing it replaces the resource."),
			"project_tag":       securityGroupScopeAttribute("Project of the VM. The group may belong to another project of the same company that has shown it to this one. Defaults to the provider project; changing it replaces the resource."),
		},
	}
}

func (r *SecurityGroupAttachmentResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	var ok bool
	r.c, ok = req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Provider Data", fmt.Sprintf("Expected *client.Client, got %T.", req.ProviderData))
	}
}

func (m *SecurityGroupAttachmentModel) scope(c *client.Client) *client.RequestOpts {
	if m.Region.IsNull() || m.Region.IsUnknown() || m.Region.ValueString() == "" {
		m.Region = types.StringValue(c.Region)
	}
	if m.ProjectTag.IsNull() || m.ProjectTag.IsUnknown() || m.ProjectTag.ValueString() == "" {
		m.ProjectTag = types.StringValue(c.ProjectTag)
	}
	return &client.RequestOpts{Region: m.Region.ValueString(), ProjectTag: m.ProjectTag.ValueString(), Lang: "en"}
}

func (m SecurityGroupAttachmentModel) matches(result *client.SecurityGroupAttachment) bool {
	return result.GroupID == m.GroupID.ValueInt64() && result.VmID == m.VmID.ValueInt64() && result.InterfaceID == m.InterfaceID.ValueInt64()
}

func (m *SecurityGroupAttachmentModel) identity() {
	m.ID = types.StringValue(fmt.Sprintf("%d/%d/%d", m.GroupID.ValueInt64(), m.VmID.ValueInt64(), m.InterfaceID.ValueInt64()))
}

func (r *SecurityGroupAttachmentResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var m SecurityGroupAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts := m.scope(r.c)
	result, err := client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.SecurityGroupAttachment, error) {
		return r.c.AttachSecurityGroup(ctx, m.GroupID.ValueInt64(), m.VmID.ValueInt64(), m.InterfaceID.ValueInt64(), opts)
	})
	if err != nil {
		resp.Diagnostics.AddError("Unable to Attach Security Group", err.Error())
		return
	}
	if !m.matches(result) {
		resp.Diagnostics.AddError("Invalid Attachment Response", "The API returned a different binding.")
		return
	}
	m.identity()
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *SecurityGroupAttachmentResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var m SecurityGroupAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	left, diags := req.Private.GetKey(ctx, oldInterfaceDetached)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// The panel is not asked: it keeps a binding by group and interface, so it would answer with
	// the one that another attachment has made on the interface of the state since.
	if left != nil {
		resp.State.RemoveResource(ctx)
		return
	}
	result, err := r.c.GetSecurityGroupAttachment(ctx, m.GroupID.ValueInt64(), m.VmID.ValueInt64(), m.InterfaceID.ValueInt64(), m.scope(r.c))
	if err != nil {
		if client.IsSecurityGroupNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Security Group Attachment", err.Error())
		return
	}
	if !m.matches(result) {
		resp.Diagnostics.AddError("Invalid Attachment Response", "The API returned a different binding; state was preserved.")
		return
	}
	m.identity()
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

// ModifyPlan makes the id unknown while the private state says that the old interface was left. The
// mark is no part of the comparison of the plan with the state: with the interface_id of the state,
// Terraform would plan no change and would not call Update, which puts the group back. A plan with a
// refresh does not get here with the mark, as Read drops the attachment first.
func (r *SecurityGroupAttachmentResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// A destroy has no plan, and a create has no state.
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	left, diags := req.Private.GetKey(ctx, oldInterfaceDetached)
	resp.Diagnostics.Append(diags...)
	if left != nil {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("id"), types.StringUnknown())...)
	}
}

// Update moves the attachment to another interface, the only change that does not replace it. The
// group leaves the old interface before it goes onto the new one, so that this removal cannot undo
// what another attachment put on the interface that is left. A group that the project of the VM is
// no longer shown cannot be attached again, so nothing is detached unless the panel first says that
// the group can be seen. A refused removal changes nothing. A refused installation leaves the group
// on neither interface: the response holds the prior state and keeps it, and the private state
// records that the old interface was left. The next refresh drops the attachment, and the next apply
// creates it without detaching anything. An apply without a refresh comes here with the mark through
// ModifyPlan and only attaches the group.
func (r *SecurityGroupAttachmentResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var m, prior SecurityGroupAttachmentModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &m)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &prior)...)
	if resp.Diagnostics.HasError() {
		return
	}
	left, diags := req.Private.GetKey(ctx, oldInterfaceDetached)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	// Without the mark, the same interface means that the group is where the state says. Terraform
	// does not call Update then; the return keeps such a call from detaching the group only to attach
	// it to the same place.
	if left == nil && m.InterfaceID.Equal(prior.InterfaceID) {
		return
	}
	opts := m.scope(r.c)
	if left == nil {
		// The panel checks the access to the group before it looks for the interface, and no
		// interface has the ID 0: code 703 says that the group can be seen, and 714 that it cannot.
		// The new interface would not tell: in an exchange it still has this group, and the panel
		// then answers with that binding, whether the group is shown or not.
		_, err := client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.SecurityGroupAttachment, error) {
			return r.c.GetSecurityGroupAttachment(ctx, prior.GroupID.ValueInt64(), prior.VmID.ValueInt64(), 0, opts)
		})
		if err != nil && !client.IsSecurityGroupNotFound(err) {
			detail := fmt.Sprintf("%s\n\nThe provider changed nothing and did not detach the group from interface %d.",
				err, prior.InterfaceID.ValueInt64())
			if client.IsAPIError(err, 714) {
				detail += " The group may no longer be shown to the project of the VM: then ask the owner of the group " +
					"to show it again. The platform answers with code 714 also when permissions are missing."
			}
			resp.Diagnostics.AddError("Unable to Attach Security Group", detail)
			return
		}
		// Code 703: the old interface is gone, as after a move of the VM to another network.
		err = client.RetryVoidOnBusy(ctx, client.RetryTimeoutShort, func() error {
			return r.c.DetachSecurityGroup(ctx, prior.GroupID.ValueInt64(), prior.VmID.ValueInt64(), prior.InterfaceID.ValueInt64(), opts)
		})
		if err != nil && !client.IsSecurityGroupNotFound(err) {
			resp.Diagnostics.AddError("Unable to Detach Security Group", err.Error())
			return
		}
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, oldInterfaceDetached, []byte("true"))...)
	}
	result, err := client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.SecurityGroupAttachment, error) {
		return r.c.AttachSecurityGroup(ctx, m.GroupID.ValueInt64(), m.VmID.ValueInt64(), m.InterfaceID.ValueInt64(), opts)
	})
	if err != nil {
		resp.Diagnostics.AddError("Unable to Attach Security Group", err.Error())
		return
	}
	if !m.matches(result) {
		resp.Diagnostics.AddError("Invalid Attachment Response", "The API returned a different binding.")
		return
	}
	m.identity()
	resp.Diagnostics.Append(resp.Private.SetKey(ctx, oldInterfaceDetached, nil)...)
	resp.Diagnostics.Append(resp.State.Set(ctx, &m)...)
}

func (r *SecurityGroupAttachmentResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var m SecurityGroupAttachmentModel
	resp.Diagnostics.Append(req.State.Get(ctx, &m)...)
	if resp.Diagnostics.HasError() {
		return
	}
	err := client.RetryVoidOnBusy(ctx, client.RetryTimeoutShort, func() error {
		return r.c.DetachSecurityGroup(ctx, m.GroupID.ValueInt64(), m.VmID.ValueInt64(), m.InterfaceID.ValueInt64(), m.scope(r.c))
	})
	if err != nil && !client.IsSecurityGroupNotFound(err) {
		resp.Diagnostics.AddError("Unable to Detach Security Group", err.Error())
	}
}

func (r *SecurityGroupAttachmentResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	parts := strings.Split(req.ID, "/")
	if len(parts) != 3 {
		resp.Diagnostics.AddError("Invalid Import ID", "Expected group_id/vm_id/interface_id, all positive integers.")
		return
	}
	values := make([]int64, 3)
	for i, part := range parts {
		value, err := strconv.ParseInt(part, 10, 64)
		if err != nil || value <= 0 {
			resp.Diagnostics.AddError("Invalid Import ID", "Expected group_id/vm_id/interface_id, all positive integers.")
			return
		}
		values[i] = value
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), fmt.Sprintf("%d/%d/%d", values[0], values[1], values[2]))...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("security_group_id"), values[0])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("vm_id"), values[1])...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("interface_id"), values[2])...)
}
