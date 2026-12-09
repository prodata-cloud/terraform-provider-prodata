package resources

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"terraform-provider-prodata/internal/client"
)

var (
	_ resource.Resource                   = &AsgResource{}
	_ resource.ResourceWithConfigure      = &AsgResource{}
	_ resource.ResourceWithImportState    = &AsgResource{}
	_ resource.ResourceWithModifyPlan     = &AsgResource{}
	_ resource.ResourceWithValidateConfig = &AsgResource{}
)

var (
	asgPollInterval      = 10 * time.Second
	asgDefaultDeleteTime = 30 * time.Minute
)

type AsgResource struct{ client *client.Client }

type asgTemplateModel struct {
	CPUCores        types.Int64  `tfsdk:"cpu_cores"`
	RAM             types.Int64  `tfsdk:"ram"`
	DiskSize        types.Int64  `tfsdk:"disk_size"`
	DiskType        types.String `tfsdk:"disk_type"`
	SSHPublicKey    types.String `tfsdk:"ssh_public_key"`
	UserData        types.String `tfsdk:"user_data"`
	DNS             types.String `tfsdk:"dns"`
	Description     types.String `tfsdk:"description"`
	SecurityGroupID types.Int64  `tfsdk:"security_group_id"`
	ExtraDiskSize   types.Int64  `tfsdk:"extra_disk_size"`
}

type asgPolicyModel struct {
	TargetPercent   types.Int64 `tfsdk:"target_percent"`
	CooldownSeconds types.Int64 `tfsdk:"cooldown_seconds"`
	WarmupSeconds   types.Int64 `tfsdk:"warmup_seconds"`
	Enabled         types.Bool  `tfsdk:"enabled"`
}

type asgResourceModel struct {
	ID                types.Int64       `tfsdk:"id"`
	Region            types.String      `tfsdk:"region"`
	ProjectTag        types.String      `tfsdk:"project_tag"`
	Name              types.String      `tfsdk:"name"`
	Description       types.String      `tfsdk:"description"`
	ImageID           types.Int64       `tfsdk:"image_id"`
	NetworkID         types.Int64       `tfsdk:"network_id"`
	MinSize           types.Int64       `tfsdk:"min_size"`
	MaxSize           types.Int64       `tfsdk:"max_size"`
	DesiredSize       types.Int64       `tfsdk:"desired_size"`
	MemberTemplate    *asgTemplateModel `tfsdk:"member_template"`
	ScalingPolicy     *asgPolicyModel   `tfsdk:"scaling_policy"`
	Status            types.String      `tfsdk:"status"`
	CurrentSize       types.Int64       `tfsdk:"current_size"`
	HasUserData       types.Bool        `tfsdk:"has_user_data"`
	TemplateVersion   types.Int64       `tfsdk:"template_version"`
	ConfigErrorReason types.String      `tfsdk:"config_error_reason"`
	DateCreated       types.String      `tfsdk:"date_created"`
	Timeouts          timeouts.Value    `tfsdk:"timeouts"`
}

func NewAsgResource() resource.Resource { return &AsgResource{} }

func (r *AsgResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_auto_scaling_group"
}

func (r *AsgResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	keep := []planmodifier.Int64{int64planmodifier.UseStateForUnknown()}
	resp.Schema = schema.Schema{
		MarkdownDescription: "An auto scaling group: a fleet of identical VMs on one local network that the platform keeps " +
			"between `min_size` and `max_size`, optionally following a CPU target. The group starts when created; its " +
			"members are built and replaced by the platform, not by Terraform.",
		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "Group ID.",
				Computed:            true,
				PlanModifiers:       keep,
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID the calls are made in, the provider's when omitted. It must be the network's region, " +
					"where the group is built; it is checked when the group is created.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project tag, the provider's when omitted. It must be the network's project, where the group " +
					"is built; it is checked when the group is created. Changing it forces a new resource.",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace(), stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Name: 3–63 letters, digits and hyphens, with at least one letter; unique in the project and region. Updated in place.",
				Required:            true,
				Validators: []validator.String{
					stringvalidator.RegexMatches(regexp.MustCompile(`^[a-zA-Z0-9-]{3,63}$`), "must be 3-63 letters, digits and hyphens"),
					stringvalidator.RegexMatches(regexp.MustCompile(`[a-zA-Z]`), "must contain a letter"),
				},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Description, up to 1024 characters. Updated in place.",
				Optional:            true,
				Validators:          []validator.String{stringvalidator.LengthAtMost(1024)},
			},
			"image_id": schema.Int64Attribute{
				MarkdownDescription: "Image the members are cloned from (`prodata_image`). Changing it forces a new resource.",
				Required:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"network_id": schema.Int64Attribute{
				MarkdownDescription: "Local network of the members. Changing it forces a new resource.",
				Required:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.RequiresReplace()},
			},
			"min_size": schema.Int64Attribute{
				MarkdownDescription: "Fewest members, 0–1000. Updated in place.",
				Required:            true,
				Validators:          []validator.Int64{int64validator.Between(0, 1000)},
			},
			"max_size": schema.Int64Attribute{
				MarkdownDescription: "Most members, 1–1000. Its capacity is reserved against the quota. Updated in place.",
				Required:            true,
				Validators:          []validator.Int64{int64validator.Between(1, 1000)},
			},
			"desired_size": schema.Int64Attribute{
				MarkdownDescription: "Members wanted now, between `min_size` and `max_size`; `min_size` when omitted. With a " +
					"`scaling_policy` the platform moves it, so leave it unset there: a configured value is set back on every apply.",
				Optional:      true,
				Computed:      true,
				Validators:    []validator.Int64{int64validator.Between(0, 1000)},
				PlanModifiers: keep,
			},
			"member_template": schema.SingleNestedAttribute{
				MarkdownDescription: "The machine every member is built as. A change applies to members built from then on.",
				Required:            true,
				Attributes: map[string]schema.Attribute{
					"cpu_cores":      schema.Int64Attribute{Required: true, MarkdownDescription: "CPU cores, at least 1.", Validators: []validator.Int64{int64validator.AtLeast(1)}},
					"ram":            schema.Int64Attribute{Required: true, MarkdownDescription: "RAM in GB, at least 1.", Validators: []validator.Int64{int64validator.AtLeast(1)}},
					"disk_size":      schema.Int64Attribute{Required: true, MarkdownDescription: "System disk in GB, at least 10 and not below the image's.", Validators: []validator.Int64{int64validator.AtLeast(10)}},
					"disk_type":      schema.StringAttribute{Required: true, MarkdownDescription: "`HDD`, `SSD` or `NVME`.", Validators: []validator.String{stringvalidator.OneOf("HDD", "SSD", "NVME")}},
					"ssh_public_key": schema.StringAttribute{Optional: true, MarkdownDescription: "SSH public key authorized on the members."},
					"user_data": schema.StringAttribute{
						Optional:  true,
						Sensitive: true,
						MarkdownDescription: "Cloud-init script. The panel never returns it, so it is kept as configured: a change " +
							"made outside Terraform shows only in `has_user_data`. Removing it removes the script.",
					},
					"dns":               schema.StringAttribute{Optional: true, MarkdownDescription: "DNS server of the members."},
					"description":       schema.StringAttribute{Optional: true, MarkdownDescription: "Description of the members."},
					"security_group_id": schema.Int64Attribute{Optional: true, MarkdownDescription: "Security group of the members."},
					"extra_disk_size":   schema.Int64Attribute{Optional: true, MarkdownDescription: "Extra data disk in GB, at least 1.", Validators: []validator.Int64{int64validator.AtLeast(1)}},
				},
			},
			"scaling_policy": schema.SingleNestedAttribute{
				MarkdownDescription: "CPU target tracking: the platform adds members above `target_percent` average CPU and removes them below it. Removing the block removes the policy.",
				Optional:            true,
				Attributes: map[string]schema.Attribute{
					"target_percent": schema.Int64Attribute{Required: true, MarkdownDescription: "Target average CPU, 1–100.", Validators: []validator.Int64{int64validator.Between(1, 100)}},
					"cooldown_seconds": schema.Int64Attribute{Optional: true, Computed: true, PlanModifiers: keep,
						MarkdownDescription: "Seconds between scaling actions, 0–86400; the panel's default when omitted.", Validators: []validator.Int64{int64validator.Between(0, 86400)}},
					"warmup_seconds": schema.Int64Attribute{Optional: true, Computed: true, PlanModifiers: keep,
						MarkdownDescription: "Seconds a new member's CPU is ignored, 0–86400; the panel's default when omitted.", Validators: []validator.Int64{int64validator.Between(0, 86400)}},
					"enabled": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(true),
						MarkdownDescription: "Whether the policy acts. Default `true`."},
				},
			},
			"status":              schema.StringAttribute{Computed: true, MarkdownDescription: "`ACTIVE`, `PAUSED`, `SCALED_TO_ZERO`, `STOPPED`, `CONFIG_ERROR`, `ROLLING_UPDATE`, `DRAFT` or `DELETING`."},
			"current_size":        schema.Int64Attribute{Computed: true, MarkdownDescription: "Members that exist now."},
			"has_user_data":       schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the panel holds a cloud-init script for the members."},
			"template_version":    schema.Int64Attribute{Computed: true, MarkdownDescription: "Version of the member template, raised by each change of it."},
			"config_error_reason": schema.StringAttribute{Computed: true, MarkdownDescription: "Why the group stopped converging, in `CONFIG_ERROR`."},
			"date_created":        schema.StringAttribute{Computed: true, MarkdownDescription: "Creation time.", PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"timeouts":            timeouts.Attributes(ctx, timeouts.Opts{Delete: true}),
		},
	}
}

func (r *AsgResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type", fmt.Sprintf("Expected *client.Client, got: %T", req.ProviderData))
		return
	}
	r.client = c
}

func (r *AsgResource) scope(m *asgResourceModel) *client.RequestOpts {
	if m.Region.IsNull() || m.Region.IsUnknown() {
		m.Region = types.StringValue(r.client.Region)
	}
	if m.ProjectTag.IsNull() || m.ProjectTag.IsUnknown() {
		m.ProjectTag = types.StringValue(r.client.ProjectTag)
	}
	return &client.RequestOpts{Region: m.Region.ValueString(), ProjectTag: m.ProjectTag.ValueString()}
}

func optString(v types.String) *string {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	s := v.ValueString()
	return &s
}

func optInt64(v types.Int64) *int64 {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	n := v.ValueInt64()
	return &n
}

// serverString is what the panel reports, null where it reports nothing and nothing was configured.
func serverString(s *string, prior types.String) types.String {
	if s == nil || (*s == "" && prior.IsNull()) {
		if prior.IsNull() || prior.IsUnknown() {
			return types.StringNull()
		}
		return types.StringValue("")
	}
	return types.StringValue(*s)
}

func serverInt64(n *int64) types.Int64 {
	if n == nil {
		return types.Int64Null()
	}
	return types.Int64Value(*n)
}

func (t *asgTemplateModel) wire(userData *string) client.AsgMemberTemplate {
	return client.AsgMemberTemplate{
		CPUCores: t.CPUCores.ValueInt64(), RAM: t.RAM.ValueInt64(), DiskSize: t.DiskSize.ValueInt64(), DiskType: t.DiskType.ValueString(),
		SSHPublicKey: optString(t.SSHPublicKey), UserData: userData, DNS: optString(t.DNS), Description: optString(t.Description),
		SecurityGroupID: optInt64(t.SecurityGroupID), ExtraDiskSize: optInt64(t.ExtraDiskSize),
	}
}

func (p *asgPolicyModel) wire() client.AsgScalingPolicy {
	enabled := p.Enabled.IsNull() || p.Enabled.IsUnknown() || p.Enabled.ValueBool()
	return client.AsgScalingPolicy{TargetPercent: p.TargetPercent.ValueInt64(), CooldownSeconds: optInt64(p.CooldownSeconds),
		WarmupSeconds: optInt64(p.WarmupSeconds), Enabled: &enabled}
}

// applyServerState writes what the panel reports into m. user_data is never reported: it stays as
// configured. policy is the group's scaling policy as read (nil: none); policyRead says whether it
// was read at all, so a failed read keeps what was known.
func applyAsgState(m *asgResourceModel, g *client.AutoScalingGroup, policy *client.AsgScalingPolicy, policyRead bool) {
	m.ID = types.Int64Value(g.ID)
	m.Name = types.StringValue(g.Name)
	m.Description = serverString(g.Description, m.Description)
	m.ImageID = types.Int64Value(g.ImageID)
	m.NetworkID = types.Int64Value(g.LocalNetworkID)
	m.MinSize = types.Int64Value(g.MinSize)
	m.MaxSize = types.Int64Value(g.MaxSize)
	m.DesiredSize = types.Int64Value(g.DesiredSize)
	if t := g.MemberTemplate; t != nil {
		prior := m.MemberTemplate
		if prior == nil {
			prior = &asgTemplateModel{SSHPublicKey: types.StringNull(), UserData: types.StringNull(), DNS: types.StringNull(), Description: types.StringNull()}
		}
		m.MemberTemplate = &asgTemplateModel{
			CPUCores: types.Int64Value(t.CPUCores), RAM: types.Int64Value(t.RAM), DiskSize: types.Int64Value(t.DiskSize),
			DiskType: types.StringValue(t.DiskType), SSHPublicKey: serverString(t.SSHPublicKey, prior.SSHPublicKey),
			UserData: prior.UserData, DNS: serverString(t.DNS, prior.DNS), Description: serverString(t.Description, prior.Description),
			SecurityGroupID: serverInt64(t.SecurityGroupID), ExtraDiskSize: serverInt64(t.ExtraDiskSize),
		}
		if m.MemberTemplate.UserData.IsUnknown() {
			m.MemberTemplate.UserData = types.StringNull()
		}
	}
	if policyRead {
		if policy == nil {
			m.ScalingPolicy = nil
		} else {
			enabled := policy.Enabled == nil || *policy.Enabled
			m.ScalingPolicy = &asgPolicyModel{TargetPercent: types.Int64Value(policy.TargetPercent),
				CooldownSeconds: serverInt64(policy.CooldownSeconds), WarmupSeconds: serverInt64(policy.WarmupSeconds), Enabled: types.BoolValue(enabled)}
		}
	}
	m.Status = types.StringValue(g.Status)
	m.CurrentSize = types.Int64Value(g.CurrentSize)
	m.HasUserData = types.BoolValue(g.HasUserData)
	m.TemplateVersion = serverInt64(g.TemplateVersion)
	m.ConfigErrorReason = serverString(g.ConfigErrorReason, types.StringNull())
	m.DateCreated = serverString(g.DateCreated, types.StringNull())
}

// readPolicy reads the group's scaling policy; a failure is a warning and keeps what was known.
func (r *AsgResource) readPolicy(ctx context.Context, id int64, opts *client.RequestOpts, diags *diag.Diagnostics) (*client.AsgScalingPolicy, bool) {
	p, err := r.client.GetAsgScalingPolicy(ctx, id, opts)
	if err != nil {
		diags.AddWarning("Scaling policy not read", fmt.Sprintf("The scaling policy of auto scaling group %d could not be read: %s", id, err))
		return nil, false
	}
	return p, true
}

func (r *AsgResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan asgResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts := r.scope(&plan)
	wire := client.CreateAsgRequest{
		Name: plan.Name.ValueString(), Description: optString(plan.Description), ImageID: plan.ImageID.ValueInt64(),
		LocalNetworkID: plan.NetworkID.ValueInt64(), MinSize: plan.MinSize.ValueInt64(), MaxSize: plan.MaxSize.ValueInt64(),
		DesiredSize: optInt64(plan.DesiredSize), MemberTemplate: plan.MemberTemplate.wire(optString(plan.MemberTemplate.UserData)), Start: true,
	}
	if plan.ScalingPolicy != nil {
		p := plan.ScalingPolicy.wire()
		wire.ScalingPolicy = &p
	}
	// The panel builds the group in its network's project and region, whatever the call is scoped
	// to; a group outside the scope would be found by no later read. The network must be in it.
	if _, err := r.client.GetLocalNetwork(ctx, plan.NetworkID.ValueInt64(), opts); err != nil {
		if client.IsNotFound(err) {
			resp.Diagnostics.AddAttributeError(path.Root("network_id"), "Network not in the group's project and region",
				fmt.Sprintf("Local network %d is not in project %q, region %q. The group is built in its network's project and region: "+
					"set project_tag and region to the network's.", plan.NetworkID.ValueInt64(), opts.ProjectTag, opts.Region))
			return
		}
		resp.Diagnostics.AddError("Unable to Check the Network", err.Error())
		return
	}
	// Not retried: a create the panel recorded before failing would be refused as a taken name.
	g, err := r.client.CreateAutoScalingGroup(ctx, wire, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Create Auto Scaling Group", err.Error())
		return
	}
	var policy *client.AsgScalingPolicy
	policyRead := true
	if plan.ScalingPolicy != nil {
		policy, policyRead = r.readPolicy(ctx, g.ID, opts, &resp.Diagnostics)
		if !policyRead {
			// Keep the configured policy; computed values unknown would fail the apply.
			p := plan.ScalingPolicy.wire()
			policy, policyRead = &p, true
		}
	}
	applyAsgState(&plan, g, policy, policyRead)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *AsgResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data asgResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts := r.scope(&data)
	g, err := r.client.GetAutoScalingGroup(ctx, data.ID.ValueInt64(), opts)
	if err != nil {
		if client.IsAPIError(err, client.AsgNotFoundCode) || client.IsNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Auto Scaling Group", err.Error())
		return
	}
	if g.Status == client.AsgStatusDeleting {
		// Draining towards removal: it is gone as far as the configuration goes.
		resp.State.RemoveResource(ctx)
		return
	}
	policy, policyRead := r.readPolicy(ctx, g.ID, opts, &resp.Diagnostics)
	applyAsgState(&data, g, policy, policyRead)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *AsgResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state asgResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	plan.ID = state.ID
	opts := r.scope(&plan)
	id := state.ID.ValueInt64()

	var patch client.UpdateAsgRequest
	changed := false
	if !plan.Name.Equal(state.Name) {
		patch.Name, changed = optString(plan.Name), true
	}
	if !plan.Description.Equal(state.Description) {
		// Null means "leave it" to the panel: a removed description is sent empty.
		d := plan.Description.ValueString()
		patch.Description, changed = &d, true
	}
	if !plan.MinSize.Equal(state.MinSize) {
		patch.MinSize, changed = optInt64(plan.MinSize), true
	}
	if !plan.MaxSize.Equal(state.MaxSize) {
		patch.MaxSize, changed = optInt64(plan.MaxSize), true
	}
	if !plan.DesiredSize.IsUnknown() && !plan.DesiredSize.Equal(state.DesiredSize) {
		patch.DesiredSize, changed = optInt64(plan.DesiredSize), true
	}
	if !templatesEqual(plan.MemberTemplate, state.MemberTemplate) {
		// A nil script keeps the stored one; a script removed from the configuration is sent empty.
		userData := optString(plan.MemberTemplate.UserData)
		if userData == nil && state.MemberTemplate != nil && !state.MemberTemplate.UserData.IsNull() {
			empty := ""
			userData = &empty
		}
		t := plan.MemberTemplate.wire(userData)
		patch.MemberTemplate, changed = &t, true
	}
	if changed {
		if _, err := r.client.UpdateAutoScalingGroup(ctx, id, patch, opts); err != nil {
			resp.Diagnostics.AddError("Unable to Update Auto Scaling Group", err.Error())
			return
		}
	}
	switch {
	case plan.ScalingPolicy == nil && state.ScalingPolicy != nil:
		if err := r.client.DeleteAsgScalingPolicy(ctx, id, opts); err != nil && !client.IsNotFound(err) {
			resp.Diagnostics.AddError("Unable to Remove Scaling Policy", err.Error())
			return
		}
	case plan.ScalingPolicy != nil && !policiesEqual(plan.ScalingPolicy, state.ScalingPolicy):
		if _, err := r.client.SetAsgScalingPolicy(ctx, id, plan.ScalingPolicy.wire(), opts); err != nil {
			resp.Diagnostics.AddError("Unable to Set Scaling Policy", err.Error())
			return
		}
	}

	g, err := r.client.GetAutoScalingGroup(ctx, id, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Read Auto Scaling Group", err.Error())
		return
	}
	policy, policyRead := r.readPolicy(ctx, id, opts, &resp.Diagnostics)
	if !policyRead && plan.ScalingPolicy != nil {
		p := plan.ScalingPolicy.wire()
		policy, policyRead = &p, true
	}
	applyAsgState(&plan, g, policy, policyRead)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func templatesEqual(a, b *asgTemplateModel) bool {
	if a == nil || b == nil {
		return a == b
	}
	return a.CPUCores.Equal(b.CPUCores) && a.RAM.Equal(b.RAM) && a.DiskSize.Equal(b.DiskSize) && a.DiskType.Equal(b.DiskType) &&
		a.SSHPublicKey.Equal(b.SSHPublicKey) && a.UserData.Equal(b.UserData) && a.DNS.Equal(b.DNS) && a.Description.Equal(b.Description) &&
		a.SecurityGroupID.Equal(b.SecurityGroupID) && a.ExtraDiskSize.Equal(b.ExtraDiskSize)
}

func policiesEqual(a, b *asgPolicyModel) bool {
	if a == nil || b == nil {
		return a == b
	}
	same := func(x, y types.Int64) bool { return x.IsUnknown() || x.Equal(y) }
	return a.TargetPercent.Equal(b.TargetPercent) && same(a.CooldownSeconds, b.CooldownSeconds) &&
		same(a.WarmupSeconds, b.WarmupSeconds) && (a.Enabled.IsUnknown() || a.Enabled.Equal(b.Enabled))
}

func (r *AsgResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data asgResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, d := data.Timeouts.Delete(ctx, asgDefaultDeleteTime)
	resp.Diagnostics.Append(d...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	opts := r.scope(&data)
	id := data.ID.ValueInt64()
	gone := func(err error) bool { return client.IsAPIError(err, client.AsgNotFoundCode) || client.IsNotFound(err) }

	if err := r.client.DeleteAutoScalingGroup(ctx, id, opts); err != nil {
		if gone(err) {
			return
		}
		resp.Diagnostics.AddError("Unable to Delete Auto Scaling Group", err.Error())
		return
	}
	// The group drains its members first and disappears once none is left.
	for {
		g, err := r.client.GetAutoScalingGroup(ctx, id, opts)
		switch {
		case err != nil && gone(err):
			return
		case err != nil && (ctx.Err() != nil || client.IsRetryableTransient(err)):
		case err != nil:
			resp.Diagnostics.AddError("Unable to Confirm Auto Scaling Group Deletion", err.Error())
			return
		default:
			tflog.Debug(ctx, "Auto scaling group draining", map[string]any{"id": id, "status": g.Status, "members": g.CurrentSize})
		}
		select {
		case <-ctx.Done():
			resp.Diagnostics.AddError("Auto Scaling Group Deletion Timed Out",
				fmt.Sprintf("Auto scaling group %d is still draining its members; it disappears once they are gone.", id))
			return
		case <-time.After(asgPollInterval):
		}
	}
}

func (r *AsgResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := strconv.ParseInt(req.ID, 10, 64)
	if err != nil || id < 1 {
		resp.Diagnostics.AddError("Invalid Import ID", "Import an auto scaling group by its numeric ID.")
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}

// ValidateConfig checks the sizes against each other where they are known.
func (r *AsgResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg asgResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() || cfg.MinSize.IsUnknown() || cfg.MaxSize.IsUnknown() || cfg.MinSize.IsNull() || cfg.MaxSize.IsNull() {
		return
	}
	lo, hi := cfg.MinSize.ValueInt64(), cfg.MaxSize.ValueInt64()
	if lo > hi {
		resp.Diagnostics.AddAttributeError(path.Root("min_size"), "min_size above max_size", fmt.Sprintf("min_size %d is above max_size %d.", lo, hi))
		return
	}
	if !cfg.DesiredSize.IsNull() && !cfg.DesiredSize.IsUnknown() {
		if d := cfg.DesiredSize.ValueInt64(); d < lo || d > hi {
			resp.Diagnostics.AddAttributeError(path.Root("desired_size"), "desired_size outside the sizes",
				fmt.Sprintf("desired_size %d must be between min_size %d and max_size %d.", d, lo, hi))
		}
	}
}

// ModifyPlan plans an unconfigured desired_size the way the panel moves it: a new min_size or
// max_size pulls the current size into the new range.
func (r *AsgResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	var cfg, plan, state asgResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() || !cfg.DesiredSize.IsNull() || plan.MinSize.IsUnknown() || plan.MaxSize.IsUnknown() || state.DesiredSize.IsNull() {
		return
	}
	lo, hi := plan.MinSize.ValueInt64(), plan.MaxSize.ValueInt64()
	if lo > hi {
		return
	}
	desired := min(max(state.DesiredSize.ValueInt64(), lo), hi)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("desired_size"), types.Int64Value(desired))...)
}
