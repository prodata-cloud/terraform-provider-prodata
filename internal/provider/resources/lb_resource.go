package resources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"terraform-provider-prodata/internal/client"
	"terraform-provider-prodata/internal/tfutil"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/resourcevalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                     = &LbResource{}
	_ resource.ResourceWithConfigure        = &LbResource{}
	_ resource.ResourceWithModifyPlan       = &LbResource{}
	_ resource.ResourceWithImportState      = &LbResource{}
	_ resource.ResourceWithConfigValidators = &LbResource{}
	_ resource.ResourceWithValidateConfig   = &LbResource{}
)

// LbResource implements the prodata_lb resource.
type LbResource struct {
	c *client.Client
}

// LbResourceModel mirrors the prodata_lb schema. backend_group is a pointer so the
// framework can distinguish "config block omitted" from "block present with all
// fields null" — both reach this struct as nil after Get().
type LbResourceModel struct {
	ID           types.Int64          `tfsdk:"id"`
	Region       types.String         `tfsdk:"region"`
	ProjectTag   types.String         `tfsdk:"project_tag"`
	Name         types.String         `tfsdk:"name"`
	Description  types.String         `tfsdk:"description"`
	Type         types.String         `tfsdk:"type"`
	Protocol     types.String         `tfsdk:"protocol"`
	NetworkID    types.Int64          `tfsdk:"network_id"`
	Port         []LbPortModel        `tfsdk:"port"`
	BackendGroup *LbBackendGroupModel `tfsdk:"backend_group"`
	Source       types.String         `tfsdk:"source"`
	Status       types.String         `tfsdk:"status"`
	PublicIP     types.String         `tfsdk:"public_ip"`
	PrivateIP    types.String         `tfsdk:"private_ip"`
	DateCreated  types.String         `tfsdk:"date_created"`
	Timeouts     timeouts.Value       `tfsdk:"timeouts"`

	ProxyProtocol         types.Bool  `tfsdk:"proxy_protocol"`
	ReservedIPPoolID      types.Int64 `tfsdk:"reserved_ip_pool_id"`
	KeepPublicIPOnDestroy types.Bool  `tfsdk:"keep_public_ip_on_destroy"`
	BackendSelectorDrift  types.Bool  `tfsdk:"backend_selector_drift"`
}

type LbPortModel struct {
	Port       types.Int64 `tfsdk:"port"`
	TargetPort types.Int64 `tfsdk:"target_port"`
}

type LbBackendGroupModel struct {
	VMIDs      types.Set   `tfsdk:"vm_ids"`
	NodePoolID types.Int64 `tfsdk:"node_pool_id"`
	ASGID      types.Int64 `tfsdk:"asg_id"`
}

// Default polling and timeout values. Polling is fixed 30s; create/update/delete
// timeouts can be overridden via the `timeouts` block.
const (
	lbPollInterval       = 30 * time.Second
	lbDefaultCreateTime  = 30 * time.Minute
	lbDefaultUpdateTime  = 30 * time.Minute
	lbDefaultDeleteTime  = 15 * time.Minute
	lbMaxConsecutiveErrs = 1 // one immediate retry on transient 5xx during polling
)

func NewLbResource() resource.Resource {
	return &LbResource{}
}

func (r *LbResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_lb"
}

func (r *LbResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a ProData load balancer (L4 TCP/UDP). " +
			"Backed by two hidden nginx VMs provisioned in the target network. " +
			"Backends receive traffic in round-robin order. " +
			"Backend group is a set of VM guids (`vm_ids`), an auto scaling group (`asg_id`) or a Kubernetes " +
			"node pool id (`node_pool_id`) — switching to or from a node pool forces a new resource.",
		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "Load balancer ID, assigned by the panel.",
				Computed:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID. If omitted, uses the provider default.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project tag the load balancer belongs to. If omitted, uses the provider default.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Load balancer name. 3-63 characters, letters / digits / hyphens, must not " +
					"start or end with a hyphen. Unique within the parent organization and region. Updated in place.",
				Required: true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(lbMinNameLen, lbMaxNameLen),
					stringvalidator.RegexMatches(lbNameRegex,
						"must contain only letters, digits and hyphens, and must not start or end with a hyphen"),
				},
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Free-form description. Updated in place.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"type": schema.StringAttribute{
				MarkdownDescription: "Load balancer type: `external` (public IP) or `internal` (private IP only). " +
					"Changing this forces a new resource.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.OneOf(client.LbTypeExternal, client.LbTypeInternal),
				},
			},
			"protocol": schema.StringAttribute{
				MarkdownDescription: "L4 protocol: `TCP` or `UDP`. Case-sensitive — any other value is rejected " +
					"at plan time (the server silently downgrades unknown values to TCP). Applies to every " +
					"`port` block; mixed protocols on one balancer are not supported. " +
					"Changing this forces a new resource.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.OneOf(client.LbProtocolTCP, client.LbProtocolUDP),
				},
			},
			"network_id": schema.Int64Attribute{
				MarkdownDescription: "Local network ID. For VM backends, every VM must belong to this network, and " +
					"an auto scaling group must run on it. " +
					"For Kubernetes node pool backends, this must match the cluster's network. " +
					"Changing this forces a new resource.",
				Required: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
				},
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
				},
			},
			"source": schema.StringAttribute{
				MarkdownDescription: "Backend source as reported by the panel: `FRONTEND` (VM or auto scaling group backends) " +
					"or `CCM` (Kubernetes node pool backend). Computed.",
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "Current lifecycle status: `NEW`, `PROCESSING`, `SUCCESS`, `DELETED`, or `FAIL`.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"public_ip": schema.StringAttribute{
				MarkdownDescription: "Public IP assigned to external load balancers. Null for internal " +
					"balancers and transiently null while status is `NEW`.",
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"private_ip": schema.StringAttribute{
				MarkdownDescription: "Private VIP inside `network_id`. May be transiently null while status is `NEW`.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"date_created": schema.StringAttribute{
				MarkdownDescription: "Server-reported creation timestamp.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"port": schema.SetNestedAttribute{
				MarkdownDescription: "Port mappings. 1 to 10 blocks. Re-ordering blocks does not produce a diff " +
					"(set semantics).",
				Required: true,
				Validators: []validator.Set{
					setvalidator.SizeBetween(lbMinPorts, lbMaxPorts),
				},
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"port": schema.Int64Attribute{
							MarkdownDescription: "Port on the load balancer (1-65535).",
							Required:            true,
							Validators: []validator.Int64{
								int64validator.Between(1, 65535),
							},
						},
						"target_port": schema.Int64Attribute{
							MarkdownDescription: "Port on each backend (1-65535).",
							Required:            true,
							Validators: []validator.Int64{
								int64validator.Between(1, 65535),
							},
						},
					},
				},
			},
			"backend_group": schema.SingleNestedAttribute{
				MarkdownDescription: "Exactly one of `vm_ids`, `asg_id` or `node_pool_id` must be set. Switching to or " +
					"from `node_pool_id` forces a new resource; other changes, between `vm_ids` and `asg_id` too, are " +
					"applied in place.",
				Required: true,
				Attributes: map[string]schema.Attribute{
					"vm_ids": schema.SetAttribute{
						MarkdownDescription: "Set of VM **guids** — the computed `guid` attribute on `prodata_vm` (NOT the numeric id). " +
							"At least one entry required when this mode is used. Re-ordering produces no diff.",
						Optional:    true,
						ElementType: types.StringType,
						Validators: []validator.Set{
							setvalidator.SizeAtLeast(1),
						},
					},
					"asg_id": schema.Int64Attribute{
						MarkdownDescription: "Auto scaling group ID (prodata_auto_scaling_group). The group must run on the " +
							"load balancer's network and in its project. The platform keeps the backends in step with the " +
							"group's members. Changing it, or switching to or from vm_ids, is applied in place; the switch " +
							"needs a panel that supports replacing the backends.",
						Optional:   true,
						Validators: []validator.Int64{int64validator.AtLeast(1)},
					},
					"node_pool_id": schema.Int64Attribute{
						MarkdownDescription: "Kubernetes node pool ID. Whole-pool only (no partial backends). " +
							"Changing the pool requires destroy+recreate in v0.",
						Optional: true,
						PlanModifiers: []planmodifier.Int64{
							int64planmodifier.RequiresReplace(),
						},
					},
				},
			},
			"proxy_protocol": schema.BoolAttribute{
				MarkdownDescription: "Send the PROXY protocol (v1) header to the backends, so they see the client's address. " +
					"TCP load balancers with `backend_group.vm_ids` or `backend_group.asg_id` only; requires a panel that " +
					"supports it. " +
					"Omitted, the load balancer keeps what it has (off for a new one).",
				Optional:      true,
				Computed:      true,
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"reserved_ip_pool_id": schema.Int64Attribute{
				MarkdownDescription: "ID of a public IP kept from a deleted load balancer (`keep_public_ip_on_destroy`) to give this " +
					"external load balancer instead of a new one. Load balancers with `backend_group.vm_ids` or " +
					"`backend_group.asg_id` only. Changing it forces a new resource.",
				Optional: true,
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplaceIf(
					func(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
						// The panel does not report it: after an import, or an upgrade from a provider
						// without it, the state has none and the load balancer is not new.
						resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsNull()
					},
					"Changing it to another IP forces a new resource.",
					"Changing it to another IP forces a new resource.",
				)},
			},
			"keep_public_ip_on_destroy": schema.BoolAttribute{
				MarkdownDescription: "Keep the public IP when the load balancer is destroyed, reserved for a later load balancer " +
					"(`reserved_ip_pool_id`). Load balancers with `backend_group.vm_ids` or `backend_group.asg_id` only. " +
					"Default `false`: the platform's default, which releases the IP unless it is reserved (an IP taken " +
					"through `reserved_ip_pool_id` stays reserved, so a replacement can take it again).",
				Optional: true,
				Computed: true,
				Default:  booldefault.StaticBool(false),
			},
			"backend_selector_drift": schema.BoolAttribute{
				MarkdownDescription: "Whether the panel has backends on this load balancer that the configuration cannot " +
					"describe: a second group, a node pool, or VMs next to a group. The next apply removes them, unless the panel " +
					"cannot replace backends or lifecycle ignore_changes on backend_group leaves no single backend to send.",
				Computed: true,
				// Non-null only: a state written before this attribute existed has none, and a change
				// planned from it must leave the value to apply (see ModifyPlan for the recorded settings).
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.UseNonNullStateForUnknown()},
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{
				Create: true,
				Update: true,
				Delete: true,
			}),
		},
	}
}

func (r *LbResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T", req.ProviderData),
		)
		return
	}
	r.c = c
}

// ConfigValidators enforces ExactlyOneOf vm_ids / node_pool_id / asg_id inside backend_group.
// SingleNestedAttribute fields can't host that validator on themselves directly, so
// it lives at the resource level with explicit path expressions.
func (r *LbResource) ConfigValidators(_ context.Context) []resource.ConfigValidator {
	return []resource.ConfigValidator{
		resourcevalidator.ExactlyOneOf(
			path.MatchRoot("backend_group").AtName("vm_ids"),
			path.MatchRoot("backend_group").AtName("node_pool_id"),
			path.MatchRoot("backend_group").AtName("asg_id"),
		),
	}
}

// ModifyPlan handles three concerns:
//   - CCM description: the panel owns the description of CCM (node pool) load
//     balancers — it hard-codes "CCM: <name>" at create time and ignores
//     caller-supplied values. Reject a user-set description for CCM balancers on
//     both create and update so the constraint surfaces at plan time rather than
//     silently. (Description is Computed, so omitting it in HCL is valid; the
//     panel value reads back into state.)
//   - Update: mode-switches (vm_ids or asg_id <-> node_pool_id) mark backend_group as
//     requires-replace. Changes of VMs and auto scaling groups pass through to Update.
//   - Update: backends that the configuration cannot describe (backend_selector_drift) are
//     planned to be gone — unless ignore_changes keeps a block that names no single backend,
//     from which nothing can be sent. Update refuses a change of such a load balancer; this
//     method does not, as it is asked about destroys and replacements too.
//   - Update: a status other than SUCCESS is not promised for the change (planUpdateStatus).
//
// Only the attributes these concerns need are read, each on its own: decoding
// the whole model fails when backend_group (or port) is unknown as a whole — a conditional
// on a value known only after apply — which the pointer and slice fields cannot hold. A
// backend_group like that says nothing about the mode yet, so it is waited out. (A mode or
// pool change that only shows at apply then fails Terraform's final-plan check. Replacing the
// balancer whenever the block is unknown would avoid that, but would recreate it every time,
// changed or not.)
func (r *LbResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	if req.Plan.Raw.IsNull() {
		return
	}
	var description types.String
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("description"), &description)...)
	planGroup, diags := readBackendGroup(ctx, req.Plan)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}

	_, hasPool := backendMode(planGroup)
	descriptionSet := !description.IsNull() && !description.IsUnknown()
	if summary := validateCCMDescriptionNotConfigurable(hasPool, descriptionSet); summary != "" {
		resp.Diagnostics.AddAttributeError(
			path.Root("description"),
			summary,
			"The panel controls the description of CCM (node pool) load balancers — it "+
				"sets \"CCM: <name>\" and ignores caller-supplied values. Remove the "+
				"`description` attribute from your configuration and let the provider read "+
				"the panel's value back into state.",
		)
		return
	}

	if req.State.Raw.IsNull() {
		return
	}
	stateGroup, diags := readBackendGroup(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	stateHasVMs, stateHasPool := backendMode(stateGroup)
	planHasVMs, planHasPool := backendMode(planGroup)
	replace := detectModeSwitch(stateHasVMs, stateHasPool, planHasVMs, planHasPool)
	if !replace && planHasVMs && !planGroup.ASGID.IsNull() {
		// An imported node pool balancer has no node_pool_id in the state: its source tells.
		var source types.String
		resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("source"), &source)...)
		replace = source.ValueString() == client.LbSourceCCM
	}
	if replace {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("backend_group"))
		return
	}

	var drift types.Bool
	resp.Diagnostics.Append(req.State.GetAttribute(ctx, path.Root("backend_selector_drift"), &drift)...)
	// A block that names no single backend keeps the drift: it has nothing to remove it with, and by
	// itself plans nothing, so only the refresh warns.
	if drift.ValueBool() && !keptUndescribed(stateGroup, planGroup) {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("backend_selector_drift"), false)...)
	}
	// A state written before the attribute existed has none. A change of the recorded settings alone,
	// planned from it without a refresh, leaves it so: left unknown, it would configure the balancer.
	if drift.IsNull() {
		plan := resp.Plan
		resp.Diagnostics.Append(plan.SetAttribute(ctx, path.Root("backend_selector_drift"), drift)...)
		if onlyRecordedSettingsChange(req.State.Raw, plan.Raw) {
			resp.Plan = plan
		}
	}
	// After the drift: what it leaves in the plan counts for the status too.
	planUpdateStatus(ctx, req.State, resp)
}

// planUpdateStatus leaves the status of a change in place to be known after apply when the state has
// another one than SUCCESS, which is what an apply waits for. A plan that changes nothing, or only
// what the running load balancer does not have, keeps it: nothing is sent for it.
func planUpdateStatus(ctx context.Context, state tfsdk.State, resp *resource.ModifyPlanResponse) {
	if onlyRecordedSettingsChange(state.Raw, resp.Plan.Raw) {
		return
	}
	var status types.String
	resp.Diagnostics.Append(state.GetAttribute(ctx, path.Root("status"), &status)...)
	if status.ValueString() == "" || status.ValueString() == client.LbStatusSuccess {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
}

// keptUndescribed says that the plan keeps the backend_group of the state, as ignore_changes makes
// it, although that block does not name a single backend.
func keptUndescribed(state, plan *LbBackendGroupModel) bool {
	return state != nil && plan != nil && plan.VMIDs.Equal(state.VMIDs) &&
		plan.NodePoolID.Equal(state.NodePoolID) && plan.ASGID.Equal(state.ASGID) && !namesOneBackend(plan)
}

// namesOneBackend says whether the block names exactly one of vm_ids, node_pool_id and asg_id. A
// configuration cannot do otherwise: the validators refuse it.
func namesOneBackend(group *LbBackendGroupModel) bool {
	named := 0
	for _, v := range []attr.Value{group.VMIDs, group.NodePoolID, group.ASGID} {
		if !v.IsNull() {
			named++
		}
	}
	return named == 1
}

// attributeReader is what tfsdk.Config, tfsdk.Plan and tfsdk.State share.
type attributeReader interface {
	GetAttribute(ctx context.Context, p path.Path, target any) diag.Diagnostics
}

// readBackendGroup reads backend_group from a config, plan or state. The block comes back
// nil when it is null — and when it is unknown as a whole, which a *LbBackendGroupModel
// cannot represent; that is what a whole-model Get fails on.
func readBackendGroup(ctx context.Context, src attributeReader) (*LbBackendGroupModel, diag.Diagnostics) {
	var obj types.Object
	diags := src.GetAttribute(ctx, path.Root("backend_group"), &obj)
	if diags.HasError() || obj.IsNull() || obj.IsUnknown() {
		return nil, diags
	}
	var group LbBackendGroupModel
	diags.Append(obj.As(ctx, &group, basetypes.ObjectAsOptions{})...)
	if diags.HasError() {
		return nil, diags
	}
	return &group, diags
}

// ---- Create ----

func (r *LbResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan LbResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	region, projectTag := r.resolveScope(plan.Region, plan.ProjectTag)
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}

	createTimeout, diags := plan.Timeouts.Create(ctx, lbDefaultCreateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	var (
		lb  *client.LoadBalancer
		err error
	)

	hasVMs, hasPool := backendMode(plan.BackendGroup)
	switch {
	case hasVMs:
		ports, perr := portsToWire(plan.Port)
		if perr != nil {
			resp.Diagnostics.AddError("Invalid port configuration", perr.Error())
			return
		}
		backends, berr := frontendBackendsToWire(ctx, plan.BackendGroup)
		if berr != nil {
			resp.Diagnostics.AddError("Invalid backend_group", berr.Error())
			return
		}
		wire := client.LoadBalancerRequest{
			Name:        plan.Name.ValueString(),
			Description: plan.Description.ValueString(),
			IsPublic:    plan.Type.ValueString() == client.LbTypeExternal,
			Protocol:    plan.Protocol.ValueString(),
			UserNetID:   plan.NetworkID.ValueInt64(),
			Backends:    backends,
			Ports:       ports,
		}
		if !plan.ReservedIPPoolID.IsNull() && !plan.ReservedIPPoolID.IsUnknown() {
			pool := plan.ReservedIPPoolID.ValueInt64()
			wire.ReservedIPPoolID = &pool
		}
		if plan.ProxyProtocol.ValueBool() {
			on := true
			wire.ProxyProtocol = &on
		}
		tflog.Debug(ctx, "Creating frontend load balancer", map[string]any{
			"name":        wire.Name,
			"region":      region,
			"project_tag": projectTag,
			"backends":    len(wire.Backends),
			"ports":       len(wire.Ports),
		})
		lb, err = client.RetryOnBusy(ctx, client.RetryTimeoutLong, func() (*client.LoadBalancer, error) {
			return r.c.CreateLoadBalancerFrontend(ctx, wire, opts)
		})

	case hasPool:
		ports, perr := portsToWire(plan.Port)
		if perr != nil {
			resp.Diagnostics.AddError("Invalid port configuration", perr.Error())
			return
		}
		if projectTag != "" {
			pool, err := r.c.GetNodePool(ctx, plan.BackendGroup.NodePoolID.ValueInt64(), opts)
			if err != nil {
				resp.Diagnostics.AddError("Unable to verify load balancer project",
					client.KuberErrorDetail(err)+". Verify Kubernetes read permissions for the API key before retrying.")
				return
			}
			if err := requireClusterInProject(ctx, r.c, pool.ClusterID, opts); err != nil {
				resp.Diagnostics.AddError("Unable to verify load balancer project", err.Error())
				return
			}
		}
		wire := client.CreateLoadBalancerCCMRequest{
			Name:       plan.Name.ValueString(),
			NodePoolID: plan.BackendGroup.NodePoolID.ValueInt64(),
			IsPublic:   plan.Type.ValueString() == client.LbTypeExternal,
			Protocol:   plan.Protocol.ValueString(),
			Ports:      ports,
		}
		tflog.Debug(ctx, "Creating CCM load balancer", map[string]any{
			"name":         wire.Name,
			"region":       region,
			"project_tag":  projectTag,
			"node_pool_id": wire.NodePoolID,
			"ports":        len(wire.Ports),
		})
		lb, err = client.RetryOnBusy(ctx, client.RetryTimeoutLong, func() (*client.LoadBalancer, error) {
			return r.c.CreateLoadBalancerCCM(ctx, wire, opts)
		})

	default:
		resp.Diagnostics.AddError("Internal error", "backend_group has none of vm_ids, asg_id and node_pool_id (validator should have caught this)")
		return
	}

	if err != nil {
		if client.IsInsufficientFreeIPs(err) {
			resp.Diagnostics.AddError(
				"Insufficient free IPs in the local network",
				fmt.Sprintf("The network needs at least three free IPs (one VIP plus two for the hidden nginx VMs). %s", err.Error()),
			)
			return
		}
		detail := client.LBErrorDetail(err)
		if backendGroupUsesASG(plan.BackendGroup) && client.IsAPIError(err, 748) {
			// A panel without auto scaling group backends takes the entry for a VM it cannot find.
			detail = "api error [748]: the panel does not support an auto scaling group as a load balancer backend. Upgrade the panel."
		}
		resp.Diagnostics.AddError("Unable to create load balancer", detail)
		return
	}

	final, waitErr := r.waitForTerminalStatus(ctx, lb.ID, opts, lbTerminalApply)
	resultLB := final
	if resultLB == nil {
		resultLB = lb
	}

	wantProxy := plan.ProxyProtocol.ValueBool()
	wantGroup := plan.BackendGroup
	r.applyServerState(&plan, resultLB, region, projectTag)
	if waitErr == nil && hasVMs && backendsDiffer(wantGroup, backendGroupUsesASG(wantGroup), &plan, resultLB) {
		// A warning for the reason given below: the next refresh reads what the panel holds.
		plan.BackendGroup = wantGroup
		resp.Diagnostics.AddWarning("Load balancer backends differ from the configuration",
			fmt.Sprintf("Load balancer %d was created, but in the panel it has %s. terraform plan shows the difference.",
				resultLB.ID, describeBackends(resultLB)))
	}
	if wantProxy && resultLB != nil && resultLB.ProxyProtocol == nil {
		// An error would taint the load balancer, and every apply would build it again only to
		// fail the same way. It is kept as planned; the next refresh reads it back as off, and the
		// update that follows reports the panel's lack of support.
		plan.ProxyProtocol = types.BoolValue(true)
		resp.Diagnostics.AddAttributeWarning(path.Root("proxy_protocol"), "PROXY protocol is not supported by the panel",
			"The load balancer was created, but the panel does not support the PROXY protocol yet, so the backends get no "+
				"PROXY header. Set proxy_protocol = false, or apply again once the panel supports it.")
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)

	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Load balancer did not reach a successful state",
			fmt.Sprintf("LB %d: %s", resultLB.ID, waitErr.Error()),
		)
		return
	}
}

// ---- Read ----

func (r *LbResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data LbResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	opts := r.optsFromState(data.Region, data.ProjectTag)
	id := data.ID.ValueInt64()

	lb, err := r.c.GetLoadBalancer(ctx, id, opts)
	if err != nil {
		if client.IsNotFound(err) {
			tflog.Warn(ctx, "Load balancer not found, removing from state", map[string]any{"id": id})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to read load balancer", client.LBErrorDetail(err))
		return
	}
	if lb.Status == client.LbStatusDeleted {
		tflog.Warn(ctx, "Load balancer reported DELETED, removing from state", map[string]any{"id": id})
		resp.State.RemoveResource(ctx)
		return
	}

	region := data.Region.ValueString()
	if region == "" {
		region = r.c.Region
	}
	projectTag := data.ProjectTag.ValueString()
	if projectTag == "" {
		projectTag = r.c.ProjectTag
	}
	r.applyServerState(&data, lb, region, projectTag)
	if data.BackendSelectorDrift.ValueBool() {
		next := "the next apply keeps only the backend set in the configuration. With lifecycle ignore_changes on " +
			"backend_group an apply may change nothing: then remove the extra backends in the panel, or remove " +
			"backend_group from ignore_changes."
		if lb.BackendSelectorContract != client.LbBackendSelectorContractReplace {
			next = "this panel does not confirm that it can replace the backends, so terraform apply cannot change " +
				"this load balancer: upgrade the panel, or, to keep using backend_group.vm_ids, detach the group in the panel."
		}
		resp.Diagnostics.AddWarning("Load balancer has backends added outside Terraform",
			fmt.Sprintf("In the panel, load balancer %d has %s. The configuration cannot describe all of these: %s",
				lb.ID, describeBackends(lb), next))
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// ---- Update ----

func (r *LbResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state, plan LbResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if onlyRecordedSettingsChange(req.State.Raw, req.Plan.Raw) {
		// keep_public_ip_on_destroy, reserved_ip_pool_id (after an import) and timeouts mean
		// nothing to the running load balancer; a configure would rebuild its ports for nothing.
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		return
	}

	opts := r.optsFromState(state.Region, state.ProjectTag)
	id := state.ID.ValueInt64()
	source := state.Source.ValueString()

	updateTimeout, diags := plan.Timeouts.Update(ctx, lbDefaultUpdateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	ports, perr := portsToWire(plan.Port)
	if perr != nil {
		resp.Diagnostics.AddError("Invalid port configuration", perr.Error())
		return
	}

	wire := client.LoadBalancerRequest{
		Name:        plan.Name.ValueString(),
		Description: plan.Description.ValueString(),
		IsPublic:    plan.Type.ValueString() == client.LbTypeExternal,
		Protocol:    plan.Protocol.ValueString(),
		UserNetID:   plan.NetworkID.ValueInt64(),
		Ports:       ports,
	}

	var frontend bool    // a load balancer of VMs or of an auto scaling group
	var asgInvolved bool // the state, the plan or the panel has an auto scaling group
	switch source {
	// Empty source = a legacy LB imported before source dispatch existed; route it
	// through the frontend configure path (mirroring Delete), so an imported pre-source
	// LB stays updatable instead of hard-failing into destroy/recreate.
	case client.LbSourceFrontend, "":
		// A planned block that names no single backend is one that ignore_changes took, in whole or in
		// part, from the state. Nothing is guessed from it.
		if plan.BackendGroup != nil && !namesOneBackend(plan.BackendGroup) {
			resp.Diagnostics.AddAttributeError(path.Root("backend_group"), "backend_group does not describe the backends in the panel",
				"lifecycle ignore_changes keeps values of the state in backend_group, so that it does not name exactly one of "+
					"vm_ids, asg_id and node_pool_id: the panel has backends on this load balancer that the configuration "+
					"does not describe. Nothing was changed. Remove backend_group from ignore_changes and set exactly one "+
					"of the three, then run terraform apply again.")
			return
		}
		// Groups may have been attached in the panel since the last refresh.
		current, err := r.c.GetLoadBalancer(ctx, id, opts)
		if err != nil {
			resp.Diagnostics.AddError("Unable to update load balancer",
				client.LBErrorDetail(err)+"\n\nThe load balancer was not changed.")
			return
		}
		frontend = true
		asgInvolved = backendGroupUsesASG(state.BackendGroup) || backendGroupUsesASG(plan.BackendGroup) ||
			len(attachedASGs(current)) > 0
		confirmed := current.BackendSelectorContract == client.LbBackendSelectorContractReplace
		if asgInvolved && !confirmed {
			resp.Diagnostics.AddError("The panel did not confirm backend replacement",
				"The load balancer was not changed. A load balancer with an auto scaling group is updated together "+
					"with its complete set of backends, and this panel does not report that it can replace them. "+
					"Upgrade the panel, then run terraform apply again.")
			return
		}
		backends, berr := frontendBackendsToWire(ctx, plan.BackendGroup)
		if berr != nil {
			resp.Diagnostics.AddError("Invalid backend_group", berr.Error())
			return
		}
		wire.Backends = backends
		// Without it the groups that the request does not name stay attached. A balancer that has none
		// is not asked for it: the panel then checks the VMs more strictly.
		wire.ReplaceBackendSelectors = confirmed && (asgInvolved || len(current.BackendGroups) > 0)
		if !plan.ProxyProtocol.IsUnknown() && !plan.ProxyProtocol.Equal(state.ProxyProtocol) {
			proxy := plan.ProxyProtocol.ValueBool()
			wire.ProxyProtocol = &proxy
		}
		tflog.Debug(ctx, "Configuring frontend load balancer", map[string]any{
			"id":       id,
			"name":     wire.Name,
			"backends": len(wire.Backends),
			"ports":    len(wire.Ports),
		})
		if _, err := client.RetryOnBusy(ctx, client.RetryTimeoutLong, func() (*client.LoadBalancer, error) {
			return r.c.ConfigureLoadBalancerFrontend(ctx, id, wire, opts)
		}); err != nil {
			resp.Diagnostics.AddError("Unable to update load balancer", client.LBErrorDetail(err))
			return
		}
	case client.LbSourceCCM:
		// CCM backends are derived from the node pool; the configure endpoint ignores
		// the absent backends field (and node_pool_id swaps are gated by RequiresReplace).
		wire.Backends = nil
		tflog.Debug(ctx, "Configuring CCM load balancer", map[string]any{
			"id":    id,
			"name":  wire.Name,
			"ports": len(wire.Ports),
		})
		if _, err := client.RetryOnBusy(ctx, client.RetryTimeoutLong, func() (*client.LoadBalancer, error) {
			return r.c.ConfigureLoadBalancerCCM(ctx, id, wire, opts)
		}); err != nil {
			resp.Diagnostics.AddError("Unable to update load balancer", client.LBErrorDetail(err))
			return
		}
	default:
		resp.Diagnostics.AddError(
			"Unknown load balancer source",
			fmt.Sprintf("State has source=%q; expected %q or %q. The resource may have been imported before this provider knew about source dispatch — destroy and recreate.",
				source, client.LbSourceFrontend, client.LbSourceCCM),
		)
		return
	}

	final, waitErr := r.waitForTerminalStatus(ctx, id, opts, lbTerminalApply)
	resultLB := final
	if resultLB == nil {
		// fall back to a single read so state still reflects the server
		resultLB, _ = r.c.GetLoadBalancer(ctx, id, opts)
	}
	if resultLB != nil {
		region := state.Region.ValueString()
		if region == "" {
			region = r.c.Region
		}
		projectTag := state.ProjectTag.ValueString()
		if projectTag == "" {
			projectTag = r.c.ProjectTag
		}
		wantProxy := wire.ProxyProtocol != nil && *wire.ProxyProtocol
		wantGroup := plan.BackendGroup
		r.applyServerState(&plan, resultLB, region, projectTag)
		if waitErr == nil && frontend && backendsDiffer(wantGroup, asgInvolved, &plan, resultLB) {
			resp.Diagnostics.AddError("Load balancer backends differ from the plan after update",
				fmt.Sprintf("In the panel, load balancer %d has %s. The state holds what the panel reports: "+
					"terraform plan shows the difference.", id, describeBackends(resultLB)))
		}
		requireProxySupport(wantProxy, resultLB, &resp.Diagnostics)
		// Preserve prior date_created — panel-main's configure endpoint resets it
		// to now() (LoadBalancerCoreService.java:840), which would otherwise fail
		// Terraform's "computed output must be consistent" check during apply.
		plan.DateCreated = state.DateCreated
		resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	}
	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Load balancer did not reach a successful state after update",
			fmt.Sprintf("LB %d: %s", id, waitErr.Error()),
		)
		return
	}
}

// ---- Delete ----

func (r *LbResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data LbResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	opts := r.optsFromState(data.Region, data.ProjectTag)
	id := data.ID.ValueInt64()
	source := data.Source.ValueString()

	deleteTimeout, diags := data.Timeouts.Delete(ctx, lbDefaultDeleteTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	var del func() error
	switch source {
	case client.LbSourceCCM:
		del = func() error { return r.c.DeleteLoadBalancerCCM(ctx, id, opts) }
	case client.LbSourceFrontend, "":
		// "" handles legacy imports where Source was never populated; default to frontend.
		// Without the parameter the panel leaves a reservation as it is: an IP the load balancer was
		// given through reserved_ip_pool_id stays reserved, so a replacement can take it again.
		// Sending keepPublicIp=false would drop it, and the replacement's create would be refused.
		if data.KeepPublicIPOnDestroy.ValueBool() {
			del = func() error { return r.c.DeleteLoadBalancerFrontendKeepingIP(ctx, id, opts) }
		} else {
			del = func() error { return r.c.DeleteLoadBalancerFrontend(ctx, id, opts) }
		}
	default:
		resp.Diagnostics.AddError(
			"Unknown load balancer source",
			fmt.Sprintf("State has source=%q; expected %q or %q.", source, client.LbSourceFrontend, client.LbSourceCCM),
		)
		return
	}
	// A newer panel answers 503 (Retry-After, X-Prodata-Retry-Safe) while the load balancer's
	// backends are being rebuilt; nothing was deleted then, so the delete is sent again, as
	// create and configure already do.
	err := client.RetryVoidOnBusy(ctx, client.RetryTimeoutLong, del)
	if err != nil {
		if client.IsNotFound(err) {
			return
		}
		resp.Diagnostics.AddError("Unable to delete load balancer", client.LBErrorDetail(err))
		return
	}

	if _, waitErr := r.waitForTerminalStatus(ctx, id, opts, lbTerminalDelete); waitErr != nil {
		// terminal-after-delete is "removed" (IsNotFound) or status == DELETED; anything
		// else means the panel is still working on it past the timeout.
		resp.Diagnostics.AddError(
			"Load balancer did not finish deleting",
			fmt.Sprintf("LB %d: %s", id, waitErr.Error()),
		)
		return
	}
}

// ---- ImportState ----

func (r *LbResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, region, projectTag, err := parseLBImportID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid Import ID",
			fmt.Sprintf("Expected a load balancer ID or `{region}/{id}@{project_tag}`, got: %q\n\n"+
				"Examples:\n  terraform import prodata_lb.example 42\n"+
				"  terraform import prodata_lb.example UZ-5/42@my-project", req.ID),
		)
		return
	}
	// A bare-id import (no scope in the string) falls back to the provider defaults.
	if region == "" {
		region = r.c.Region
	}
	if projectTag == "" {
		projectTag = r.c.ProjectTag
	}
	tflog.Info(ctx, "Importing load balancer", map[string]any{"id": id, "region": region, "project_tag": projectTag})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("region"), region)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_tag"), projectTag)...)
}

// parseLBImportID accepts either a bare integer id (scoped to the provider
// defaults) or the composite "{region}/{id}@{project_tag}" form. Region and
// project_tag are returned empty for the bare form so the caller can apply
// provider defaults.
func parseLBImportID(s string) (id int64, region, projectTag string, err error) {
	if strings.ContainsAny(s, "/@") {
		slash := strings.IndexByte(s, '/')
		at := strings.LastIndexByte(s, '@')
		if slash <= 0 || at <= slash+1 || at >= len(s)-1 {
			return 0, "", "", fmt.Errorf("malformed composite import id %q", s)
		}
		region = s[:slash]
		idStr := s[slash+1 : at]
		projectTag = s[at+1:]
		id, perr := strconv.ParseInt(idStr, 10, 64)
		if perr != nil {
			return 0, "", "", fmt.Errorf("id segment %q is not an integer", idStr)
		}
		return id, region, projectTag, nil
	}
	id, perr := strconv.ParseInt(s, 10, 64)
	if perr != nil {
		return 0, "", "", fmt.Errorf("%q is not an integer", s)
	}
	return id, "", "", nil
}

// ---- helpers ----

// resolveScope falls back to the provider-level Region/ProjectTag when the resource
// attributes are unset.
func (r *LbResource) resolveScope(region, projectTag types.String) (string, string) {
	rg := region.ValueString()
	if rg == "" {
		rg = r.c.Region
	}
	pt := projectTag.ValueString()
	if pt == "" {
		pt = r.c.ProjectTag
	}
	return rg, pt
}

func (r *LbResource) optsFromState(region, projectTag types.String) *client.RequestOpts {
	opts := &client.RequestOpts{}
	if !region.IsNull() && !region.IsUnknown() && region.ValueString() != "" {
		opts.Region = region.ValueString()
	}
	if !projectTag.IsNull() && !projectTag.IsUnknown() && projectTag.ValueString() != "" {
		opts.ProjectTag = projectTag.ValueString()
	}
	return opts
}

// applyServerState writes computed fields and re-syncs backend membership from a
// server-returned LoadBalancer onto the model. node_pool_id is preserved from the
// caller's model (plan on Create/Update, prior state on Read) because the panel
// does not surface it in the GET response.
func (r *LbResource) applyServerState(m *LbResourceModel, lb *client.LoadBalancer, region, projectTag string) {
	m.ID = types.Int64Value(lb.ID)
	m.Region = types.StringValue(region)
	m.ProjectTag = types.StringValue(projectTag)
	m.Name = types.StringValue(lb.Name)
	m.Description = tfutil.StringOrNull(lb.Description)
	m.Type = types.StringValue(lb.Type)
	m.Protocol = types.StringValue(lb.Protocol)
	m.NetworkID = types.Int64Value(lb.NetworkID)
	m.Source = types.StringValue(lb.Source)
	m.Status = types.StringValue(lb.Status)
	m.PublicIP = tfutil.StringOrNull(lb.PublicIP)
	m.PrivateIP = tfutil.StringOrNull(lb.PrivateIP)
	m.DateCreated = tfutil.StringOrNull(lb.DateCreated)

	m.Port = portsFromServer(lb.Ports)
	// A panel that does not report PROXY protocol does not send it either.
	m.ProxyProtocol = types.BoolValue(lb.ProxyProtocol != nil && *lb.ProxyProtocol)
	if m.KeepPublicIPOnDestroy.IsNull() || m.KeepPublicIPOnDestroy.IsUnknown() {
		m.KeepPublicIPOnDestroy = types.BoolValue(false)
	}

	// Backend group: FRONTEND populates asg_id or vm_ids; CCM preserves the existing
	// node_pool_id from state (the server does not surface it).
	m.BackendSelectorDrift = types.BoolValue(lb.Source != client.LbSourceCCM && selectorDrift(lb))
	switch lb.Source {
	case client.LbSourceFrontend:
		m.BackendGroup = frontendBackendGroup(m.BackendGroup, lb)
	case "":
		// A record from before source existed is left as it is, unless an auto scaling group is in play.
		if backendGroupUsesASG(m.BackendGroup) || len(attachedASGs(lb)) > 0 {
			m.BackendGroup = frontendBackendGroup(m.BackendGroup, lb)
		}
	case client.LbSourceCCM:
		nodePool := types.Int64Null()
		if m.BackendGroup != nil {
			nodePool = m.BackendGroup.NodePoolID
		}
		m.BackendGroup = &LbBackendGroupModel{
			VMIDs:      types.SetNull(types.StringType),
			NodePoolID: nodePool,
			ASGID:      types.Int64Null(),
		}
	default:
		// Unknown source — leave backend_group untouched.
	}
}

// frontendBackendGroup is backend_group of a VM or auto scaling group load balancer as the panel
// reports it. before is the block of the plan on create and update, of the state on read.
func frontendBackendGroup(before *LbBackendGroupModel, lb *client.LoadBalancer) *LbBackendGroupModel {
	group := &LbBackendGroupModel{VMIDs: types.SetNull(types.StringType), NodePoolID: types.Int64Null(), ASGID: types.Int64Null()}
	switch {
	case lb.BackendGroups == nil && backendGroupUsesASG(before):
		// The panel does not report groups, so nothing says that this one is gone.
		group.ASGID = before.ASGID
	case !goesByGroups(lb):
		group.VMIDs = vmIDsFromServer(lb.Backends)
	default:
		// The group the configuration has, when it is attached; else the first one.
		if asgs := attachedASGs(lb); len(asgs) > 0 {
			group.ASGID = types.Int64Value(asgs[0])
			if backendGroupUsesASG(before) && slices.Contains(asgs, before.ASGID.ValueInt64()) {
				group.ASGID = before.ASGID
			}
		}
		if own := slices.DeleteFunc(slices.Clone(lb.Backends), func(b client.LbBackend) bool { return !namedByItself(b) }); len(own) > 0 {
			group.VMIDs = vmIDsFromServer(own)
		}
	}
	return group
}

// goesByGroups says whether the groups of the answer decide how it is read: it has some, and the
// panel confirms that it replaces the backends or one of them is an auto scaling group. A node pool
// on a panel that cannot detach it is read as if there were no groups.
func goesByGroups(lb *client.LoadBalancer) bool {
	return len(lb.BackendGroups) > 0 &&
		(lb.BackendSelectorContract == client.LbBackendSelectorContractReplace || len(attachedASGs(lb)) > 0)
}

// attachedASGs is the ids of the auto scaling groups of the load balancer, in the panel's order.
func attachedASGs(lb *client.LoadBalancer) []int64 {
	var ids []int64
	for _, g := range lb.BackendGroups {
		if g.ASGID > 0 {
			ids = append(ids, g.ASGID)
		}
	}
	return ids
}

// namedByItself says that the panel reports the backend as a VM of its own, not as a group member.
func namedByItself(b client.LbBackend) bool {
	return b.ManagedByGroup != nil && !*b.ManagedByGroup
}

// selectorDrift says that a VM or auto scaling group load balancer has more in the panel than a
// configuration can name: more than one group, VMs next to a group, or a node pool.
func selectorDrift(lb *client.LoadBalancer) bool {
	if !goesByGroups(lb) {
		return false
	}
	kinds := len(lb.BackendGroups)
	if slices.ContainsFunc(lb.Backends, namedByItself) {
		kinds++
	}
	return kinds > 1 || len(attachedASGs(lb)) < len(lb.BackendGroups) // the others are node pools
}

// backendsDiffer says that the panel holds other backends than want asked for. m is the model after
// applyServerState of lb. A panel that does not report groups cannot be checked, and a load balancer
// with no auto scaling group involved and no group attached is not.
func backendsDiffer(want *LbBackendGroupModel, asgInvolved bool, m *LbResourceModel, lb *client.LoadBalancer) bool {
	if lb.BackendGroups == nil || (!asgInvolved && len(lb.BackendGroups) == 0) {
		return false
	}
	got := m.BackendGroup
	return m.BackendSelectorDrift.ValueBool() || !got.ASGID.Equal(want.ASGID) || !got.VMIDs.Equal(want.VMIDs)
}

// describeBackends says which groups the load balancer has in the panel and how many VMs are on it
// one by one.
func describeBackends(lb *client.LoadBalancer) string {
	list := func(ids []int64) string {
		if len(ids) == 0 {
			return "none"
		}
		out := make([]string, len(ids))
		for i, id := range ids {
			out[i] = strconv.FormatInt(id, 10)
		}
		return strings.Join(out, ", ")
	}
	var pools []int64
	for _, g := range lb.BackendGroups {
		if g.ASGID <= 0 {
			pools = append(pools, g.NodePoolID)
		}
	}
	vms := 0
	for _, b := range lb.Backends {
		if len(lb.BackendGroups) == 0 || namedByItself(b) {
			vms++
		}
	}
	return fmt.Sprintf("auto scaling groups: %s; node pools: %s; VMs attached one by one: %d",
		list(attachedASGs(lb)), list(pools), vms)
}

// waitForTerminalStatus polls GetLoadBalancer at lbPollInterval until the LB
// reaches one of the terminal statuses, the context is cancelled, or the
// resource is removed. terminalRemoved=true means IsNotFound is itself a
// terminal success (Delete path). Returns the final LB (may be nil if removed)
// and an error if the status is a terminal failure or the wait exhausts.
func (r *LbResource) waitForTerminalStatus(ctx context.Context, id int64, opts *client.RequestOpts, t lbTerminalSet) (*client.LoadBalancer, error) {
	var consecutiveErrs int
	var last *client.LoadBalancer

	for {
		lb, err := r.c.GetLoadBalancer(ctx, id, opts)
		switch {
		case err == nil:
			consecutiveErrs = 0
			last = lb
			tflog.Debug(ctx, "Polling load balancer", map[string]any{
				"id":     id,
				"status": lb.Status,
			})
			switch {
			case t.isSuccess(lb.Status):
				return lb, nil
			case t.isFailure(lb.Status):
				return lb, fmt.Errorf("terminal status %s", lb.Status)
			}
		case client.IsNotFound(err):
			if t.removedIsSuccess {
				return nil, nil
			}
			return nil, err
		default:
			consecutiveErrs++
			tflog.Warn(ctx, "Transient error polling load balancer", map[string]any{
				"id":                 id,
				"error":              err.Error(),
				"consecutive_errors": consecutiveErrs,
			})
			if consecutiveErrs > lbMaxConsecutiveErrs {
				return last, fmt.Errorf("polling failed after %d consecutive errors: %w", consecutiveErrs, err)
			}
		}

		select {
		case <-ctx.Done():
			return last, ctx.Err()
		case <-time.After(lbPollInterval):
		}
	}
}

// lbTerminalSet describes which statuses end a polling loop and how to interpret them.
type lbTerminalSet struct {
	successStatuses  map[string]struct{}
	failureStatuses  map[string]struct{}
	removedIsSuccess bool
}

func (t lbTerminalSet) isSuccess(s string) bool {
	_, ok := t.successStatuses[s]
	return ok
}

func (t lbTerminalSet) isFailure(s string) bool {
	_, ok := t.failureStatuses[s]
	return ok
}

// lbTerminalApply is the Create/Update wait set. SUCCESS = good; FAIL or DELETED
// are terminal errors (DELETED during create/update is anomalous — scheduler aborted).
var lbTerminalApply = lbTerminalSet{
	successStatuses: map[string]struct{}{
		client.LbStatusSuccess: {},
	},
	failureStatuses: map[string]struct{}{
		client.LbStatusFail:    {},
		client.LbStatusDeleted: {},
	},
}

// lbTerminalDelete is the Delete wait set. Either IsNotFound (already removed) or
// status == DELETED is a success; FAIL is a terminal error.
var lbTerminalDelete = lbTerminalSet{
	successStatuses: map[string]struct{}{
		client.LbStatusDeleted: {},
	},
	failureStatuses: map[string]struct{}{
		client.LbStatusFail: {},
	},
	removedIsSuccess: true,
}

// portsToWire flattens the resource-model port list into the wire shape.
func portsToWire(in []LbPortModel) ([]client.LbPortReq, error) {
	out := make([]client.LbPortReq, 0, len(in))
	for i, p := range in {
		if p.Port.IsNull() || p.TargetPort.IsNull() {
			return nil, fmt.Errorf("port[%d]: port and target_port are required", i)
		}
		out = append(out, client.LbPortReq{
			BalancerPort: int32(p.Port.ValueInt64()),
			BackendPort:  int32(p.TargetPort.ValueInt64()),
		})
	}
	return out, nil
}

// portsFromServer maps client.LbPort back to the model.
func portsFromServer(in []client.LbPort) []LbPortModel {
	if len(in) == 0 {
		return nil
	}
	out := make([]LbPortModel, 0, len(in))
	for _, p := range in {
		out = append(out, LbPortModel{
			Port:       types.Int64Value(int64(p.Port)),
			TargetPort: types.Int64Value(int64(p.TargetPort)),
		})
	}
	return out
}

// vmIDsToWire extracts the VM guid strings from the vm_ids Set into the wire shape.
func vmIDsToWire(ctx context.Context, ids types.Set) ([]client.LbBackendRef, error) {
	if ids.IsNull() || ids.IsUnknown() {
		return nil, errors.New("vm_ids is required for frontend backends")
	}
	var raw []string
	if diags := ids.ElementsAs(ctx, &raw, false); diags.HasError() {
		return nil, fmt.Errorf("decode vm_ids: %s", diagsString(diags))
	}
	out := make([]client.LbBackendRef, 0, len(raw))
	for _, g := range raw {
		out = append(out, client.LbBackendRef{UserVmID: g})
	}
	return out, nil
}

// backendGroupUsesASG says whether the block names an auto scaling group whose id is known.
func backendGroupUsesASG(group *LbBackendGroupModel) bool {
	return group != nil && !group.ASGID.IsNull() && !group.ASGID.IsUnknown()
}

// frontendBackendsToWire is the backends of a create or configure of a VM or auto scaling group load
// balancer: the group alone, or each of the VMs.
func frontendBackendsToWire(ctx context.Context, bg *LbBackendGroupModel) ([]client.LbBackendRef, error) {
	if bg == nil {
		return nil, errors.New("backend_group is required")
	}
	if !bg.ASGID.IsNull() {
		if bg.ASGID.IsUnknown() || bg.ASGID.ValueInt64() < 1 || !bg.VMIDs.IsNull() || !bg.NodePoolID.IsNull() {
			return nil, errors.New("asg_id must be a known positive ID and the only backend selector")
		}
		return []client.LbBackendRef{{ASGID: bg.ASGID.ValueInt64()}}, nil
	}
	return vmIDsToWire(ctx, bg.VMIDs)
}

// vmIDsFromServer builds a Set[String] of guids from the server response.
func vmIDsFromServer(in []client.LbBackend) types.Set {
	if len(in) == 0 {
		return types.SetValueMust(types.StringType, []attr.Value{})
	}
	values := make([]attr.Value, 0, len(in))
	for _, b := range in {
		values = append(values, types.StringValue(b.Guid))
	}
	return types.SetValueMust(types.StringType, values)
}

// ---- pure helpers (unit-testable) ----

const (
	lbMinPorts   = 1
	lbMaxPorts   = 10
	lbMinNameLen = 3
	lbMaxNameLen = 63
)

// lbNameRegex enforces letters/digits/hyphens with no leading or trailing
// hyphen. The panel itself does not validate the name, but the hidden nginx
// VMs derive their hostnames from it, so we want a Linux-hostname-shaped value.
var lbNameRegex = regexp.MustCompile(`^[a-zA-Z0-9](?:[a-zA-Z0-9-]*[a-zA-Z0-9])?$`)

// backendMode reports which mode the given backend_group block expresses: VMs or an auto scaling
// group, which are changed from one to the other in place, or a node pool. A pure helper so
// ModifyPlan and Create/Update share the same definition.
func backendMode(bg *LbBackendGroupModel) (hasVMs, hasPool bool) {
	if bg == nil {
		return false, false
	}
	return modeInUse(bg.VMIDs, bg.NodePoolID) || modeInUse(bg.ASGID, bg.NodePoolID),
		modeInUse(bg.NodePoolID, bg.VMIDs) && modeInUse(bg.NodePoolID, bg.ASGID)
}

// modeInUse reports whether the backend mode held in v is in use, given the other mode's
// value. A planned value may not be known yet (node_pool_id of a pool created in the same
// apply). The two modes are mutually exclusive, so an unknown one has to be the mode in use
// when the other is known to be absent; when the other is set or unknown as well, nothing
// can be told yet and the unknown one does not count.
func modeInUse(v, other attr.Value) bool {
	if v.IsUnknown() {
		return !other.IsUnknown() && other.IsNull()
	}
	return !v.IsNull()
}

// detectModeSwitch returns true iff one mode is set in state and the other in plan
// (i.e. the user moved from vm_ids to node_pool_id or vice versa).
func detectModeSwitch(stateVMs, statePool, planVMs, planPool bool) bool {
	if stateVMs && planPool {
		return true
	}
	if statePool && planVMs {
		return true
	}
	return false
}

// validateCCMDescriptionNotConfigurable mirrors the ModifyPlan rule that rejects
// a user-supplied description on CCM (node_pool_id) load balancers. The panel
// owns the description ("CCM: <name>") and ignores caller-supplied values on both
// create and configure, so we fail the plan to surface the constraint rather
// than let the value silently diverge. Returns "" if OK, else the error summary.
func validateCCMDescriptionNotConfigurable(hasPool, descriptionSet bool) string {
	if hasPool && descriptionSet {
		return "description not configurable for CCM load balancers"
	}
	return ""
}

// diagsString turns a framework diagnostics value into a single error message.
func diagsString(d diag.Diagnostics) string {
	errs := d.Errors()
	if len(errs) == 0 {
		return "unknown error"
	}
	return errs[0].Summary() + ": " + errs[0].Detail()
}

// requireProxySupport fails an apply that switched PROXY protocol on against a panel that does not
// report it: such a panel ignores the switch and the backends would get no header.
func requireProxySupport(want bool, lb *client.LoadBalancer, diags *diag.Diagnostics) {
	if want && lb != nil && lb.ProxyProtocol == nil {
		diags.AddAttributeError(path.Root("proxy_protocol"), "PROXY protocol is not supported by the panel",
			"The panel does not support the PROXY protocol for load balancers yet, so the backends get no PROXY header. "+
				"Set proxy_protocol = false, or apply again once the panel supports it.")
	}
}

// ValidateConfig refuses the frontend-only settings on a Kubernetes (node pool) load balancer, and a
// reserved public IP on an internal one.
func (r *LbResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg LbResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}
	nodePool := cfg.BackendGroup != nil && !cfg.BackendGroup.NodePoolID.IsNull()
	if nodePool {
		if cfg.ProxyProtocol.ValueBool() {
			resp.Diagnostics.AddAttributeError(path.Root("proxy_protocol"), "Not available for a node pool load balancer",
				"proxy_protocol applies to load balancers with backend_group.vm_ids or backend_group.asg_id only.")
		}
		if !cfg.ReservedIPPoolID.IsNull() {
			resp.Diagnostics.AddAttributeError(path.Root("reserved_ip_pool_id"), "Not available for a node pool load balancer",
				"reserved_ip_pool_id applies to load balancers with backend_group.vm_ids or backend_group.asg_id only.")
		}
		if cfg.KeepPublicIPOnDestroy.ValueBool() {
			resp.Diagnostics.AddAttributeError(path.Root("keep_public_ip_on_destroy"), "Not available for a node pool load balancer",
				"keep_public_ip_on_destroy applies to load balancers with backend_group.vm_ids or backend_group.asg_id only.")
		}
	}
	if cfg.ProxyProtocol.ValueBool() && !cfg.Protocol.IsUnknown() && !cfg.Protocol.IsNull() && !strings.EqualFold(cfg.Protocol.ValueString(), "TCP") {
		resp.Diagnostics.AddAttributeError(path.Root("proxy_protocol"), "Only for a TCP load balancer",
			"The PROXY protocol header is sent over TCP only; remove proxy_protocol or set protocol = \"TCP\".")
	}
	if !cfg.ReservedIPPoolID.IsNull() && cfg.Type.ValueString() == client.LbTypeInternal {
		resp.Diagnostics.AddAttributeError(path.Root("reserved_ip_pool_id"), "Only for an external load balancer",
			"An internal load balancer has no public IP; remove reserved_ip_pool_id or set type = \"external\".")
	}
}

// onlyRecordedSettingsChange reports whether plan differs from state in nothing but the settings the
// running load balancer does not have: keep_public_ip_on_destroy, reserved_ip_pool_id and timeouts.
// A value the plan leaves unknown counts as a change.
func onlyRecordedSettingsChange(state, plan tftypes.Value) bool {
	var st, pl map[string]tftypes.Value
	if state.As(&st) != nil || plan.As(&pl) != nil {
		return false
	}
	for k, v := range pl {
		switch k {
		case "keep_public_ip_on_destroy", "reserved_ip_pool_id", "timeouts":
			continue
		}
		if !v.IsFullyKnown() || !v.Equal(st[k]) {
			return false
		}
	}
	return true
}
