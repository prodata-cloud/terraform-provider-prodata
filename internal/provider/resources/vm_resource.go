package resources

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"time"

	"terraform-provider-prodata/internal/client"
	"terraform-provider-prodata/internal/tfutil"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/boolplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                = &VmResource{}
	_ resource.ResourceWithConfigure   = &VmResource{}
	_ resource.ResourceWithModifyPlan  = &VmResource{}
	_ resource.ResourceWithImportState = &VmResource{}
)

type VmResource struct {
	client *client.Client

	// poll, moveOptions and settledAsk replace the pace of the waits for a VM, of the repeats of a
	// move and the bound of the question settledMove asks again in tests; zero values are the real ones.
	poll        time.Duration
	moveOptions []client.MoveOption
	settledAsk  time.Duration
}

// pollInterval is the interval between VM status reads while a VM is stopped and started.
func (r *VmResource) pollInterval() time.Duration {
	if r.poll > 0 {
		return r.poll
	}
	return vmRestartPollInterval
}

// settledAskTime is how long settledMove waits for the answer to the question it asks again.
func (r *VmResource) settledAskTime() time.Duration {
	if r.settledAsk > 0 {
		return r.settledAsk
	}
	return vmSettledAskTime
}

type VmResourceModel struct {
	ID                     types.Int64  `tfsdk:"id"`
	Guid                   types.String `tfsdk:"guid"`
	Region                 types.String `tfsdk:"region"`
	ProjectTag             types.String `tfsdk:"project_tag"`
	Name                   types.String `tfsdk:"name"`
	ImageID                types.Int64  `tfsdk:"image_id"`
	ImageName              types.String `tfsdk:"image_name"`
	ImageSlug              types.String `tfsdk:"image_slug"`
	CPUCores               types.Int64  `tfsdk:"cpu_cores"`
	RAM                    types.Int64  `tfsdk:"ram"`
	DiskSize               types.Int64  `tfsdk:"disk_size"`
	DiskType               types.String `tfsdk:"disk_type"`
	LocalNetworkID         types.Int64  `tfsdk:"local_network_id"`
	PrivateIP              types.String `tfsdk:"private_ip"`
	PublicIPID             types.Int64  `tfsdk:"public_ip_id"`
	PublicIP               types.String `tfsdk:"public_ip"`
	PrimaryInterfaceID     types.Int64  `tfsdk:"primary_interface_id"`
	PublicInterfaceID      types.Int64  `tfsdk:"public_interface_id"`
	Password               types.String `tfsdk:"password"`
	SSHPublicKey           types.String `tfsdk:"ssh_public_key"`
	Description            types.String `tfsdk:"description"`
	DNS                    types.String `tfsdk:"dns"`
	RestartPending         types.Bool   `tfsdk:"restart_pending"`
	DNSConfirmationPending types.Bool   `tfsdk:"dns_confirmation_pending"`
	// UserData is write-only: read from config at create, never stored in state. Change
	// detection is provider-computed (sha256 in private state), so there is no hash field.
	UserData types.String   `tfsdk:"user_data"`
	Status   types.String   `tfsdk:"status"`
	Timeouts timeouts.Value `tfsdk:"timeouts"`
}

func NewVmResource() resource.Resource {
	return &VmResource{}
}

func (r *VmResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vm"
}

func (r *VmResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a ProData virtual machine.",

		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "The unique identifier of the virtual machine.",
				Computed:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"guid": schema.StringAttribute{
				MarkdownDescription: "The VM's globally-unique identifier assigned by the panel. " +
					"Use this to reference the VM as a load balancer backend (`prodata_lb.backend_group.vm_ids`).",
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID override. If not specified, uses the provider's default region.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project tag where the VM will be created. If not specified, uses the provider's default project_tag.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "The name of the virtual machine. Must be 3-63 characters, contain at least one letter, only letters, numbers, and hyphens.",
				Required:            true,
				Validators: []validator.String{
					stringvalidator.LengthBetween(3, 63),
					stringvalidator.RegexMatches(
						regexp.MustCompile(`^[0-9-]*[A-Za-z][A-Za-z0-9-]*$`),
						"must contain only letters, digits and hyphens, and at least one letter",
					),
				},
			},
			"image_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the image to use for the virtual machine.",
				Required:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
				},
			},
			"image_name": schema.StringAttribute{
				MarkdownDescription: "The name of the OS image (e.g., 'Ubuntu 22.04'). Populated from the API.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"image_slug": schema.StringAttribute{
				MarkdownDescription: "The slug of the OS template (e.g., 'ubuntu-22.04'). Null for custom images and VMs created before this feature.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"cpu_cores": schema.Int64Attribute{
				MarkdownDescription: "The number of CPU cores for the virtual machine. Minimum 1. An increase of a running VM with CPU and RAM increase without reboot enabled, up to its CPU limit, is applied without a reboot when nothing else in the same apply needs a stop (`disk_size`, `disk_type`, `dns`, `local_network_id`); otherwise a running VM is stopped and started, and `terraform plan` warns about it. A stopped VM is changed and stays stopped.",
				Required:            true,
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
				},
			},
			"ram": schema.Int64Attribute{
				MarkdownDescription: "The amount of RAM in GB for the virtual machine. Minimum 1. Like `cpu_cores`: an increase up to the VM's RAM limit is applied without a reboot under the same conditions; otherwise a running VM is stopped and started, and `terraform plan` warns about it.",
				Required:            true,
				Validators: []validator.Int64{
					int64validator.AtLeast(1),
				},
			},
			"disk_size": schema.Int64Attribute{
				MarkdownDescription: "The size of the disk in GB. Minimum 10. Can only be increased. Changing this forces a VM reboot.",
				Required:            true,
				Validators: []validator.Int64{
					int64validator.AtLeast(10),
				},
			},
			"disk_type": schema.StringAttribute{
				MarkdownDescription: "The type of disk (HDD, SSD, or NVME). Can only be upgraded (e.g. HDD -> SSD). Changing this forces a VM reboot.",
				Required:            true,
			},
			"local_network_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the local network of the VM's main network interface. " +
					"Changing it moves the interface to another network in place: the VM is not recreated, " +
					"a running VM is stopped (powered off) and started again, and the VM gets a new address " +
					"(see `private_ip`). See \"Moving a VM to another network\" below.",
				Required: true,
			},
			"private_ip": schema.StringAttribute{
				MarkdownDescription: "The private IP address of the virtual machine in its local network. If not " +
					"specified, an available IP is auto-assigned from the local network. Changing it together with " +
					"`local_network_id` sets the address in the new network; changing it alone forces a new resource.",
				Optional: true,
				Computed: true,
				Validators: []validator.String{
					IPv4Address(),
				},
				PlanModifiers: []planmodifier.String{
					privateIPReplace(),
					privateIPFromState(),
				},
			},
			"public_ip_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the public IP to attach to the VM (optional). Changing this forces a new resource.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"public_ip": schema.StringAttribute{
				MarkdownDescription: "The public IP address assigned to the virtual machine (if any).",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"primary_interface_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the VM's main network interface, the one in the network " +
					"`local_network_id`: the value for `interface_id` of a security group attachment. A change " +
					"of `local_network_id` gives the VM a new interface with a new ID. Null when the VM has no " +
					"interface in that network or the panel cannot list the VM's interfaces.",
				Computed: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"public_interface_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the VM's public interface: the value for `interface_id` of a " +
					"security group attachment. It may be set while `public_ip` and `public_ip_id` are empty: " +
					"that is so when the address was attached to the VM in the panel. It is null when the VM has " +
					"no public interface or the panel does not report the field.",
				Computed: true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"password": schema.StringAttribute{
				MarkdownDescription: "The password for the virtual machine. Required when it is created or replaced. Changing it sets " +
					"the new password on the same virtual machine, which is rebooted if it is running; the virtual " +
					"machine is not recreated. Never read back from the API; the value is stored in the Terraform " +
					"state in plain text. See \"Changing the password or SSH key\" below.",
				Optional:  true,
				Sensitive: true,
			},
			"ssh_public_key": schema.StringAttribute{
				MarkdownDescription: "SSH public key for authentication (optional). Changing it replaces the key on " +
					"the same virtual machine without a reboot: the new key takes effect after the next restart. " +
					"Until then a change of `dns` is refused: restart the virtual machine first. Never read back " +
					"from the API; the value is stored in the Terraform state in plain text. See \"Changing the " +
					"password or SSH key\" below.",
				Optional: true,
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Description of the virtual machine (optional).",
				Optional:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"dns": schema.StringAttribute{
				MarkdownDescription: "One to four IPv4 DNS servers separated by single spaces. If omitted, the platform chooses the DNS at creation and Terraform does not manage it. Changing DNS on a running VM powers it off and starts it again. The configured value is a cloud-init setting and does not prove the guest applied it. A change is refused while a changed `ssh_public_key` has not taken effect yet: restart the virtual machine first.",
				Optional:            true,
				Validators:          []validator.String{DNSNameservers()},
			},
			"restart_pending": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "A previous network update stopped a running VM but could not confirm its restart. The next apply attempts to restore it.",
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"dns_confirmation_pending": schema.BoolAttribute{
				Computed:            true,
				MarkdownDescription: "The VM was created but its requested DNS could not be confirmed. Deletion is blocked until the creation is recovered.",
				PlanModifiers:       []planmodifier.Bool{boolplanmodifier.UseStateForUnknown()},
			},
			"user_data": schema.StringAttribute{
				MarkdownDescription: "Cloud-init user data applied at first boot via a NoCloud ISO. " +
					"Must begin with `#cloud-config` or a shebang (`#!`) and not exceed 64 KiB. " +
					"**Write-only**: the raw value is never stored in Terraform state nor shown in a " +
					"plan (this requires Terraform >= 1.11). The provider detects changes by hashing " +
					"the payload (sha256) and **replaces** the VM when it changes (cloud-init only runs " +
					"on first boot, and the API accepts user_data only at create time) — you do NOT set " +
					"a hash yourself. Note: a cloud-init failure inside the guest is not reported back " +
					"by the API, so a successful apply does not by itself prove the script ran without errors.",
				Optional:  true,
				WriteOnly: true,
				Validators: []validator.String{
					stringvalidator.LengthAtMost(65536),
					UserDataPrefix(),
				},
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "The current status of the virtual machine.",
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{
				Create: true,
				Update: true,
			}),
		},
	}
}

func (r *VmResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// Destroying — nothing to plan.
	if req.Plan.Raw.IsNull() {
		return
	}

	var planData VmResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &planData)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Creating — no replacement analysis; Create seeds the user_data baseline. A VM that is replaced
	// by -replace or because it is tainted is planned here too, without a prior state.
	if req.State.Raw.IsNull() {
		resp.Diagnostics.Append(requirePassword(planData.Password)...)
		return
	}

	var stateData VmResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &stateData)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// user_data is write-only (null in plan and state), so it cannot be diffed directly.
	// Read it from the config, hash it, and compare against the sha256 baseline stored in
	// private state at the last Create. A write-only attribute can only force a diff by
	// being appended to RequiresReplace here.
	var configData VmResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &configData)...)
	if resp.Diagnostics.HasError() {
		return
	}
	udState := classifyUserData(configData.UserData)
	var hexNow string
	if udState == userDataPresent {
		hexNow = userDataHashHex(configData.UserData.ValueString())
	}
	storedBlob, diags := req.Private.GetKey(ctx, userDataHashPrivateKey)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	storedHash, storedOK := unmarshalUserDataHash(storedBlob)

	userDataReplace := userDataReplaceNeeded(storedHash, storedOK, udState, hexNow)
	if userDataReplace {
		resp.RequiresReplace = append(resp.RequiresReplace, path.Root("user_data"))
		resp.Diagnostics.AddWarning(
			"user_data change replaces the virtual machine",
			"The user_data payload changed, so this VM will be destroyed and recreated to re-run "+
				"cloud-init at first boot (cloud-init only runs once, and the API accepts user_data "+
				"only at create). A cloud-init failure on the guest is not reported by the API, so a "+
				"successful apply does not by itself prove the new script ran without errors.",
		)
	}

	// Determine whether ANY attribute forces replacement, to warn about the
	// create_before_destroy + same-name uniqueness constraint. The image/etc. replacements are
	// driven by their own RequiresReplace plan modifiers; we mirror the readable ones here
	// (password and ssh_public_key are changed in place) plus the user_data signal computed above.
	// A new private_ip replaces the VM only while the network stays: with a
	// new network it is part of the move (privateIPReplaces is what the attribute's modifier
	// decides on, too).
	requiresReplace := userDataReplace ||
		!stateData.ImageID.Equal(planData.ImageID) ||
		privateIPReplaces(&stateData, &planData) ||
		!stateData.Region.Equal(planData.Region) ||
		!stateData.ProjectTag.Equal(planData.ProjectTag) ||
		!stateData.Description.Equal(planData.Description) ||
		(!stateData.PublicIPID.IsNull() && !stateData.PublicIPID.Equal(planData.PublicIPID))
	if requiresReplace {
		resp.Diagnostics.Append(requirePassword(planData.Password)...)
		// Warn that create_before_destroy will fail due to VM name uniqueness constraint.
		if stateData.Name.Equal(planData.Name) {
			resp.Diagnostics.AddWarning(
				"Resource replacement with same name",
				"This VM is being replaced but the name is unchanged. If you are using "+
					"lifecycle { create_before_destroy = true }, the existing VM will be automatically "+
					"renamed to allow the new VM to be created with the original name.",
			)
		}
		return
	}
	if stateData.RestartPending.ValueBool() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("restart_pending"), types.BoolUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
	}
	if stateData.DNSConfirmationPending.ValueBool() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("dns_confirmation_pending"), types.BoolUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
	}

	// An update in place. A change of the network is a move of the main interface, which stops a
	// running VM: this warning is the only place the user sees it before apply.
	move := networkChangeOf(stateData.LocalNetworkID, planData.LocalNetworkID)
	if move.moves() {
		summary, detail := moveWarning(move)
		resp.Diagnostics.AddWarning(summary, detail)
		resp.Diagnostics.Append(checkMoveTimeout(ctx, planData.Timeouts)...)
		// The interface in the new network is another one, and apply learns its id.
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("primary_interface_id"), types.Int64Unknown())...)
	}
	if managedDNSChanged(stateData.DNS, planData.DNS) {
		resp.Diagnostics.AddWarning("DNS change powers off the virtual machine",
			"If the VM is running, the provider stops it and starts it again after changing DNS. The stop may be an immediate power-off; the guest may require its own DNS configuration. Depending on the image and cloud-init configuration, the changed data may be treated as a new instance, regenerating SSH host keys and rerunning once-per-instance scripts.")
	}

	password := credentialActionOf(stateData.Password, planData.Password)
	key := credentialActionOf(stateData.SSHPublicKey, planData.SSHPublicKey)

	// The VM is read once at most, for cpu_cores and ram and for password and ssh_public_key alike; it
	// stays nil when it cannot be read.
	var vm *client.Vm
	vmRead := false
	readVM := func() *client.Vm {
		if !vmRead {
			vmRead = true
			if read, err := r.readForPlan(ctx, &stateData); err == nil {
				vm = read
			}
		}
		return vm
	}

	// A change of cpu_cores or ram stops a running VM unless the panel can increase it on the fly
	// (resizeWithoutStop, which apply decides by too): the VM is read to know which, and the user is
	// warned before apply when it is stopped. A VM that cannot be read is planned as before, without
	// the warning.
	onTheFly := false
	if resized(&stateData, &planData) {
		if vm := readVM(); vm != nil {
			var why string
			onTheFly, why = resizeWithoutStop(vm, &stateData, &planData)
			if !onTheFly && vm.Status == "RUNNING" {
				resp.Diagnostics.AddWarning(resizeStopSummary,
					fmt.Sprintf("The VM is running, and %s. The provider stops the VM, applies all changes and starts it again. "+
						"A running VM with CPU and RAM increase without reboot enabled is changed without a stop when cpu_cores and ram "+
						"only grow, within its limits, and nothing else in the same apply needs a stop (disk_size, disk_type, dns, local_network_id).", why))
			}
		}
	}

	// What password and ssh_public_key do depends on whether the VM runs, and on whether something
	// else in the same apply stops it: the change then takes effect when it is started again.
	// The stop for a move alone may not happen: the VM may turn out to be in the network already.
	stopsBesidesMove := managedDNSChanged(stateData.DNS, planData.DNS) ||
		!stateData.DiskSize.Equal(planData.DiskSize) ||
		!stateData.DiskType.Equal(planData.DiskType) ||
		resized(&stateData, &planData) && !onTheFly
	stops := move.moves() || stopsBesidesMove
	var current *client.Vm
	if password.changes() || key.changes() && stops {
		current = readVM()
	}
	resp.Diagnostics.Append(credentialWarnings(password, key, current, stops, move.moves() && !stopsBesidesMove)...)

	// Whatever stops and starts the VM leaves its status for apply to say: the plan is made from a
	// state that may be behind the VM, and a start that fails would otherwise contradict a status
	// the plan promised. A change of cpu_cores or ram that is to be made on the fly is no
	// exception: apply decides again on the VM as it is then, which may have been stopped or
	// started since the plan, and a VM that is stopped stays stopped. A new password reboots a
	// running VM.
	if stops || resized(&stateData, &planData) || password.changes() {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
	}
}

// requirePassword fails the plan of a VM that is to be created without a password: Create refuses
// it, and for a replaced VM that would be after the old one is deleted. A password that is not known
// yet is left for Create to check.
func requirePassword(password types.String) diag.Diagnostics {
	var diags diag.Diagnostics
	if !password.IsUnknown() && password.ValueString() == "" {
		diags.AddAttributeError(path.Root("password"), "Password Required",
			"The password attribute is required when a virtual machine is created or replaced. Without it a "+
				"replaced virtual machine would be deleted with its disks and the new one not created. Set password.")
	}
	return diags
}

// resizeStopSummary is the headline of the plan's warning that a change of cpu_cores or ram stops
// and starts the running VM.
const resizeStopSummary = "Changing cpu_cores or ram stops and starts the running virtual machine"

// readForPlan reads the VM of the state for ModifyPlan. A provider that is not configured yet has no
// client: that is an error like any other failed read.
func (r *VmResource) readForPlan(ctx context.Context, state *VmResourceModel) (*client.Vm, error) {
	if r.client == nil {
		return nil, errors.New("the provider is not configured")
	}
	if state.ID.IsNull() || state.ID.IsUnknown() {
		return nil, errors.New("the VM has no id")
	}
	return r.client.GetVmStatus(ctx, state.ID.ValueInt64(), vmRequestOpts(state))
}

// vmRequestOpts are the region and project of the VM of the state.
func vmRequestOpts(state *VmResourceModel) *client.RequestOpts {
	opts := &client.RequestOpts{}
	if !state.Region.IsNull() && !state.Region.IsUnknown() {
		opts.Region = state.Region.ValueString()
	}
	if !state.ProjectTag.IsNull() && !state.ProjectTag.IsUnknown() {
		opts.ProjectTag = state.ProjectTag.ValueString()
	}
	return opts
}

// resized reports whether the plan changes cpu_cores or ram.
func resized(state, plan *VmResourceModel) bool {
	return !state.CPUCores.Equal(plan.CPUCores) || !state.RAM.Equal(plan.RAM)
}

// resizeWithoutStop is the one rule, for ModifyPlan and Update alike, of whether a change of cpu_cores
// and ram is made to the VM as the panel reports it (vm) without stopping it: the VM is RUNNING, has
// the increase without a reboot enabled and both limits reported (an older panel reports none), the
// new values are known, not below the VM's and not above the limits, and nothing else in the same
// apply needs the VM stopped (disk_size, disk_type, dns, the network). When it is not, why says what
// stands in the way, for the plan's warning.
func resizeWithoutStop(vm *client.Vm, state, plan *VmResourceModel) (onTheFly bool, why string) {
	switch {
	case !resized(state, plan):
		return false, "neither cpu_cores nor ram changes"
	case plan.CPUCores.IsUnknown() || plan.RAM.IsUnknown():
		return false, "the new cpu_cores or ram is known only after other resources are applied"
	case !state.DiskSize.Equal(plan.DiskSize) || !state.DiskType.Equal(plan.DiskType):
		return false, "the disk changes in the same apply"
	case plan.DNS.IsUnknown() || managedDNSChanged(state.DNS, plan.DNS):
		return false, "dns changes in the same apply"
	case networkChangeOf(state.LocalNetworkID, plan.LocalNetworkID).moves() || wantsMove(state, plan):
		return false, "local_network_id changes in the same apply"
	case vm.Status != "RUNNING":
		return false, fmt.Sprintf("the VM is %s", vm.Status)
	case vm.HotplugEnabled == nil || vm.HotplugCpuLimit == nil || vm.HotplugRamLimit == nil:
		return false, "the panel does not report CPU and RAM increase without reboot for it"
	case !*vm.HotplugEnabled:
		return false, "CPU and RAM increase without reboot is not enabled for it"
	}
	cpu, ram := plan.CPUCores.ValueInt64(), plan.RAM.ValueInt64()
	switch {
	case cpu < vm.CPUCores || ram < vm.RAM:
		return false, fmt.Sprintf("only an increase is made without reboot (it has %d cores and %d GB)", vm.CPUCores, vm.RAM)
	case cpu > *vm.HotplugCpuLimit || ram > *vm.HotplugRamLimit:
		return false, fmt.Sprintf("it can grow without reboot only up to %d cores and %d GB", *vm.HotplugCpuLimit, *vm.HotplugRamLimit)
	}
	return true, ""
}

func (r *VmResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)
		return
	}

	r.client = c
}

const (
	vmPollInterval = 5 * time.Second
	// vmDefaultCreateTime is a CEILING, not a fixed wait: the provider polls and returns
	// as soon as the VM is ready, so the common Linux path (~10-12m) is unaffected by a
	// higher value. The 30m default covers the longer in-guest cloud-init wait on Windows
	// guests (~1200s) plus the subsequent stop / detach-ISO / restart cycle and polling
	// slack. Overridable via the timeouts{} block.
	vmDefaultCreateTime = 30 * time.Minute
)

// waitForVmReady polls the VM until it reaches a terminal state (RUNNING, STOPPED, or ERROR).
// Tolerates up to 3 consecutive transient polling errors. The overall deadline is carried by
// ctx (the caller wraps it with context.WithTimeout using the timeouts{} create value), so a
// VM whose first boot runs a long cloud-init is bounded by that single timeout.
//
// Note: the backend does not surface a cloud-init failure as VM status ERROR — a VM whose
// cloud-init failed still reports RUNNING — so reaching RUNNING here does not prove the
// user_data script succeeded.
func (r *VmResource) waitForVmReady(ctx context.Context, vmID int64, opts *client.RequestOpts, expectCPU, expectRAM, expectDisk int64) (*client.Vm, error) {
	const (
		maxConsecutiveErrs = 3
		// maxSettleAttempts bounds how long we wait, after the VM is already RUNNING/
		// STOPPED, for the readback cpu/ram/disk to match the request before returning.
		// It eliminates the brief post-create transient where the endpoint reports an
		// intermediate value (which a racing refresh would surface as a spurious diff).
		// Non-convergence is never fatal — we proceed once this budget is spent.
		maxSettleAttempts = 6
	)

	consecutiveErrs := 0
	settleAttempts := 0

	for {
		if err := ctx.Err(); err != nil {
			return nil, fmt.Errorf("timed out waiting for VM %d to become ready: %w", vmID, err)
		}

		vm, err := r.client.GetVmStatus(ctx, vmID, opts)
		if err != nil {
			consecutiveErrs++
			tflog.Warn(ctx, "Transient error polling VM status", map[string]any{
				"id":                 vmID,
				"error":              err.Error(),
				"consecutive_errors": consecutiveErrs,
			})
			if consecutiveErrs >= maxConsecutiveErrs {
				return nil, fmt.Errorf("polling VM %d status: %w (after %d consecutive failures)", vmID, err, consecutiveErrs)
			}
		} else {
			consecutiveErrs = 0

			tflog.Debug(ctx, "Polling VM status", map[string]any{
				"id":     vmID,
				"status": vm.Status,
			})

			switch vm.Status {
			case "RUNNING", "STOPPED":
				// Settle: wait (bounded) for the readback to match the requested sizing so
				// the first refresh doesn't catch a transient intermediate value. Skip the
				// check when no expectation was given; never fail on non-convergence.
				if (expectCPU == 0 && expectRAM == 0 && expectDisk == 0) ||
					(vm.CPUCores == expectCPU && vm.RAM == expectRAM && vm.DiskSize >= expectDisk) {
					return vm, nil
				}
				settleAttempts++
				if settleAttempts >= maxSettleAttempts {
					tflog.Warn(ctx, "VM reached terminal status but cpu/ram/disk did not settle to the requested values within the settle window; proceeding", map[string]any{
						"id":       vmID,
						"want_cpu": expectCPU, "got_cpu": vm.CPUCores,
						"want_ram": expectRAM, "got_ram": vm.RAM,
						"want_disk": expectDisk, "got_disk": vm.DiskSize,
					})
					return vm, nil
				}
			case "ERROR":
				return vm, fmt.Errorf("VM creation failed (id=%d, status=ERROR)", vmID)
			}
		}

		select {
		case <-ctx.Done():
			return nil, fmt.Errorf("timed out waiting for VM %d to become ready: %w", vmID, ctx.Err())
		case <-time.After(vmPollInterval):
		}
	}
}

func (r *VmResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data VmResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Validate password is provided (Required for creation, Optional for import)
	if data.Password.IsNull() || data.Password.ValueString() == "" {
		resp.Diagnostics.AddError(
			"Password Required",
			"The password attribute is required when creating a new virtual machine.",
		)
		return
	}

	// Bound the entire create — the async create call plus the subsequent polling that
	// waits out the backend's in-guest cloud-init wait — by the create timeout (default
	// 30m, overridable via the timeouts{} block).
	createTimeout, diags := data.Timeouts.Create(ctx, vmDefaultCreateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	// Use provider defaults if not specified in resource
	region := data.Region.ValueString()
	if region == "" {
		region = r.client.Region
	}
	projectTag := data.ProjectTag.ValueString()
	if projectTag == "" {
		projectTag = r.client.ProjectTag
	}

	createReq := client.CreateVmRequest{
		Region:         region,
		ProjectTag:     projectTag,
		Name:           data.Name.ValueString(),
		ImageID:        data.ImageID.ValueInt64(),
		CPUCores:       data.CPUCores.ValueInt64(),
		RAM:            data.RAM.ValueInt64(),
		DiskSize:       data.DiskSize.ValueInt64(),
		DiskType:       data.DiskType.ValueString(),
		LocalNetworkID: data.LocalNetworkID.ValueInt64(),
		Password:       data.Password.ValueString(),
	}

	if !data.PrivateIP.IsNull() && !data.PrivateIP.IsUnknown() {
		privateIP := data.PrivateIP.ValueString()
		createReq.PrivateIP = &privateIP
	}

	if !data.PublicIPID.IsNull() && !data.PublicIPID.IsUnknown() {
		publicIPID := data.PublicIPID.ValueInt64()
		createReq.PublicIPID = &publicIPID
	}

	if !data.SSHPublicKey.IsNull() && !data.SSHPublicKey.IsUnknown() {
		sshKey := data.SSHPublicKey.ValueString()
		createReq.SSHPublicKey = &sshKey
	}

	if !data.Description.IsNull() && !data.Description.IsUnknown() {
		desc := data.Description.ValueString()
		createReq.Description = &desc
	}
	if !data.DNS.IsNull() && !data.DNS.IsUnknown() {
		dns := data.DNS.ValueString()
		createReq.DNS = &dns
	}

	// user_data is write-only: it is null in the plan, so read it from the config and
	// forward it. It is never written back to state (enforced before State.Set below).
	var configData VmResourceModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &configData)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if !configData.UserData.IsNull() && !configData.UserData.IsUnknown() {
		createReq.UserData = configData.UserData.ValueStringPointer()
	}

	tflog.Debug(ctx, "Creating virtual machine", map[string]any{
		"name":             createReq.Name,
		"region":           createReq.Region,
		"project_tag":      createReq.ProjectTag,
		"image_id":         createReq.ImageID,
		"cpu_cores":        createReq.CPUCores,
		"ram":              createReq.RAM,
		"disk_size":        createReq.DiskSize,
		"disk_type":        createReq.DiskType,
		"local_network_id": createReq.LocalNetworkID,
		"private_ip":       createReq.PrivateIP,
	})

	createVm := func() (*client.Vm, error) {
		return client.RetryOnBusy(ctx, client.RetryTimeoutLong, func() (*client.Vm, error) {
			return r.client.CreateVm(ctx, createReq)
		})
	}

	vm, err := createVm()

	// Error 666: name conflict — likely a create_before_destroy replacement.
	// Rename the existing VM, then retry.
	if err != nil && client.IsAPIError(err, 666) {
		tflog.Info(ctx, "VM name conflict detected, attempting to rename existing VM", map[string]any{
			"name": createReq.Name,
		})

		opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
		vms, listErr := r.client.GetVms(ctx, opts)
		if listErr != nil {
			// Recovery needs the conflicting VM's id; without the list we cannot
			// rename it, so the original 666 surfaces below. Make the skipped
			// recovery visible rather than silent.
			tflog.Warn(ctx, "Name conflict (666) but listing VMs to locate the conflict failed; cannot auto-recover", map[string]any{
				"name":  createReq.Name,
				"error": listErr.Error(),
			})
		}
		if listErr == nil {
			for _, existing := range vms {
				if existing.Name == createReq.Name {
					newName := existing.Name + "-replacing"
					tflog.Info(ctx, "Renaming existing VM", map[string]any{
						"id":       existing.ID,
						"old_name": existing.Name,
						"new_name": newName,
					})
					renameErr := r.client.RenameVm(ctx, existing.ID, client.RenameVmRequest{Name: newName}, opts)
					if renameErr != nil {
						resp.Diagnostics.AddError(
							"Unable to Create Virtual Machine",
							fmt.Sprintf("Name conflict: a VM with name %q already exists (id=%d). "+
								"Attempted to rename it but failed: %s", createReq.Name, existing.ID, renameErr.Error()),
						)
						return
					}
					vm, err = createVm()
					if err != nil {
						// The existing VM was renamed to free the name but the new create
						// still failed — it is now orphaned under newName. Tell the user
						// exactly how to recover instead of leaving a silently-renamed VM.
						resp.Diagnostics.AddError(
							"Unable to Create Virtual Machine",
							fmt.Sprintf("Name-conflict recovery left an orphaned VM: the existing VM (id=%d) was "+
								"renamed to %q to free the name %q, but creating the new VM still failed: %s. "+
								"Rename VM %d back to %q or delete it.",
								existing.ID, newName, createReq.Name, err.Error(), existing.ID, createReq.Name),
						)
						return
					}
					break
				}
			}
		}
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to Create Virtual Machine", err.Error())
		return
	}

	tflog.Info(ctx, "VM creation initiated, waiting for it to become ready", map[string]any{
		"id":     vm.ID,
		"name":   vm.Name,
		"status": vm.Status,
	})

	// Poll until the VM reaches a ready state (RUNNING/STOPPED) or fails (ERROR).
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
	readyVm, waitErr := r.waitForVmReady(ctx, vm.ID, opts, createReq.CPUCores, createReq.RAM, createReq.DiskSize)

	// Save state even if VM ended up in ERROR — prevents desync on retry.
	resultVm := readyVm
	if resultVm == nil {
		resultVm = vm
	}

	// Set Computed-only attributes from API response
	data.ID = types.Int64Value(resultVm.ID)
	data.Guid = tfutil.StringOrNull(resultVm.Guid)
	data.Region = types.StringValue(region)
	data.ProjectTag = types.StringValue(projectTag)
	data.Status = types.StringValue(resultVm.Status)
	data.PrivateIP = types.StringValue(resultVm.PrivateIP)

	if resultVm.PublicIP != "" {
		data.PublicIP = types.StringValue(resultVm.PublicIP)
	} else {
		data.PublicIP = types.StringNull()
	}

	if resultVm.PublicIPID != 0 {
		data.PublicIPID = types.Int64Value(resultVm.PublicIPID)
	} else {
		data.PublicIPID = types.Int64Null()
	}

	if resultVm.ImageName != "" {
		data.ImageName = types.StringValue(resultVm.ImageName)
	} else {
		data.ImageName = types.StringNull()
	}
	if resultVm.ImageSlug != "" {
		data.ImageSlug = types.StringValue(resultVm.ImageSlug)
	} else {
		data.ImageSlug = types.StringNull()
	}

	data.PublicInterfaceID = types.Int64PointerValue(resultVm.PublicInterfaceID)
	// A VM that did not become ready fails the apply below: its interfaces are not asked for, so that
	// the error is the only thing said. The next refresh reads the id.
	data.PrimaryInterfaceID = types.Int64Null()
	if waitErr == nil {
		data.PrimaryInterfaceID = r.primaryInterfaceID(ctx, &resp.Diagnostics, resultVm, opts)
	}

	// Keep plan values for Required+ForceNew attributes (name, cpu_cores, ram,
	// disk_size, disk_type). The API may temporarily return different values during
	// provisioning (e.g., template defaults before final config is applied).
	// These attributes are immutable (RequiresReplace), so the plan values are
	// the source of truth.
	data.Name = types.StringValue(resultVm.Name)
	if resultVm.Description != "" {
		data.Description = types.StringValue(resultVm.Description)
	}

	// user_data is write-only — guarantee the raw payload never reaches state, on the
	// success path and the error path below.
	data.UserData = types.StringNull()
	data.RestartPending = types.BoolValue(false)
	data.DNSConfirmationPending = types.BoolValue(!data.DNS.IsNull() && !data.DNS.IsUnknown())

	// Save state BEFORE returning error — prevents desync on retry
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)

	// Seed the user_data change-detection baseline (sha256 of the write-only payload) in
	// private state, on the same save as state — including the error-but-created path below
	// — so a created VM never persists without its baseline. ALWAYS write it: a VM created
	// WITHOUT user_data gets sha256("") as a "no payload" sentinel (an empty payload is
	// rejected by the validator, so the sentinel can never collide with a real one), so that
	// later ADDING user_data is detected as a change and replaces the VM. Absent private
	// state is thereby reserved for import/upgrade adoption. This is the ONLY place the
	// baseline is written: user_data changes always force replacement (-> Create), and
	// apply-time Update config can differ from plan for unknowns, so Update/Read never stamp it.
	userDataPayload := ""
	if !configData.UserData.IsNull() && !configData.UserData.IsUnknown() {
		userDataPayload = configData.UserData.ValueString()
	}
	if hashBlob, mErr := marshalUserDataHash(userDataHashHex(userDataPayload)); mErr == nil {
		resp.Diagnostics.Append(resp.Private.SetKey(ctx, userDataHashPrivateKey, hashBlob)...)
	}

	if waitErr != nil {
		resp.Diagnostics.AddError(
			"Virtual Machine Not Ready",
			fmt.Sprintf("VM was created (id=%d) but failed to reach a ready state: %s", resultVm.ID, waitErr.Error()),
		)
		return
	}
	if !data.DNS.IsNull() && !data.DNS.IsUnknown() {
		dns, err := r.client.GetVmDNS(ctx, resultVm.ID, &client.RequestOpts{Region: region, ProjectTag: projectTag})
		if err != nil || dns.Pending || dns.ReconcileRequired || dns.Nameserver == nil || *dns.Nameserver != data.DNS.ValueString() {
			resp.Diagnostics.AddError("Unable to Confirm VM DNS", fmt.Sprintf("VM %d was created, but its DNS could not be confirmed (error: %v). Terraform may mark it tainted. Verify the VM and DNS, run terraform untaint for this resource, then apply again to confirm it. Deletion is blocked until recovery completes.", resultVm.ID, err))
			return
		}
		if dns.RequiresGuestConfiguration {
			resp.Diagnostics.AddWarning("Guest DNS needs configuration", "The VM has no cloud-init; configure DNS inside the guest as well.")
		}
		data.DNSConfirmationPending = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	}

	tflog.Info(ctx, "Virtual machine is ready", map[string]any{
		"id":     resultVm.ID,
		"name":   resultVm.Name,
		"status": resultVm.Status,
	})
}

// pendingSettingsWarning is what a refresh says of settings that wait for a restart of the VM. The
// panel's mark covers every cloud-init change, a new SSH key included, so it is no reason to fail
// the refresh: that would block every plan, destroy too. The panel itself refuses a change of the
// DNS or the gateway until the restart.
func pendingSettingsWarning(vmID int64) (string, string) {
	return "The virtual machine has settings that wait for a restart",
		fmt.Sprintf("VM %d has configuration changes, for example a new SSH key, that take effect after a restart. Until then the platform refuses a change of its DNS or default gateway. To apply them, stop and start the virtual machine; a reboot from inside the guest is not enough.", vmID)
}

func (r *VmResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data VmResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Preserve write-only attributes before API call (never returned by API)
	password := data.Password
	sshPublicKey := data.SSHPublicKey

	opts := &client.RequestOpts{}
	if !data.Region.IsNull() && !data.Region.IsUnknown() {
		opts.Region = data.Region.ValueString()
	}
	if !data.ProjectTag.IsNull() && !data.ProjectTag.IsUnknown() {
		opts.ProjectTag = data.ProjectTag.ValueString()
	}

	vmID := data.ID.ValueInt64()

	tflog.Debug(ctx, "Reading virtual machine", map[string]any{
		"id":          vmID,
		"region":      opts.Region,
		"project_tag": opts.ProjectTag,
	})

	recoveryPending := data.DNSConfirmationPending.ValueBool() || data.RestartPending.ValueBool()
	// The ordinary VM endpoint hides failed creations. Always use the status endpoint so a
	// refresh does not remove an ERROR-status VM from state before it can be cleaned up.
	vm, err := r.client.GetVmStatus(ctx, vmID, opts)
	if err != nil {
		if client.IsNotFound(err) {
			if recoveryPending {
				resp.Diagnostics.AddError("VM recovery requires verification", fmt.Sprintf("VM %d could not be found while network recovery is pending. Verify its actual state before removing it from Terraform state or creating a replacement.", vmID))
				return
			}
			tflog.Warn(ctx, "VM not found, removing from state", map[string]any{"id": vmID})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Virtual Machine", err.Error())
		return
	}

	// A null state means DNS is not managed: preserve compatibility with older panels and with
	// configurations that leave the platform default alone.
	if !data.DNS.IsNull() && !data.DNS.IsUnknown() {
		dns, err := r.client.GetVmDNS(ctx, vmID, opts)
		if err != nil {
			resp.Diagnostics.AddError("Unable to Read VM DNS", err.Error())
			return
		}
		if dns.Pending {
			resp.Diagnostics.AddWarning(pendingSettingsWarning(vmID))
		}
		if dns.Nameserver == nil || dns.ReconcileRequired {
			data.DNS = types.StringNull()
		} else {
			data.DNS = types.StringValue(*dns.Nameserver)
		}
	}

	data.Guid = tfutil.StringOrNull(vm.Guid)
	data.Name = types.StringValue(vm.Name)
	data.Status = types.StringValue(vm.Status)
	data.CPUCores = types.Int64Value(vm.CPUCores)
	data.RAM = types.Int64Value(vm.RAM)
	data.DiskSize = types.Int64Value(vm.DiskSize)
	data.DiskType = types.StringValue(vm.DiskType)
	data.PrivateIP = types.StringValue(vm.PrivateIP)
	// The network of the state is the one the primary_interface_id of the state belongs to.
	previousNetworkID := data.LocalNetworkID
	data.LocalNetworkID = types.Int64Value(vm.LocalNetworkID)

	// Populate image fields from API (supports import + drift detection)
	if vm.ImageID != 0 {
		data.ImageID = types.Int64Value(vm.ImageID)
	}
	if vm.ImageName != "" {
		data.ImageName = types.StringValue(vm.ImageName)
	} else {
		data.ImageName = types.StringNull()
	}
	if vm.ImageSlug != "" {
		data.ImageSlug = types.StringValue(vm.ImageSlug)
	} else {
		data.ImageSlug = types.StringNull()
	}

	if vm.PublicIP != "" {
		data.PublicIP = types.StringValue(vm.PublicIP)
	} else {
		data.PublicIP = types.StringNull()
	}
	data.PublicInterfaceID = types.Int64PointerValue(vm.PublicInterfaceID)

	// A refresh does not fail on the list of interfaces. It keeps the id it had while the VM is in the
	// same network: in another one the interface of that id is not the VM's any more. After an import
	// the state has no network and no id yet.
	if id, err := r.client.GetPrimaryInterfaceID(ctx, vm, opts); err != nil {
		outcome := "kept"
		if !previousNetworkID.Equal(data.LocalNetworkID) {
			outcome = "null, the VM is in another network"
			if previousNetworkID.IsNull() {
				outcome = "null until a read gets the list of interfaces"
			}
			data.PrimaryInterfaceID = types.Int64Null()
		}
		tflog.Warn(ctx, "Unable to list the interfaces of the virtual machine, primary_interface_id is "+outcome, map[string]any{
			"id": vmID, "error": err.Error(),
		})
	} else {
		data.PrimaryInterfaceID = types.Int64PointerValue(id)
	}

	if vm.Description != "" {
		data.Description = types.StringValue(vm.Description)
	} else if !data.Description.IsNull() {
		data.Description = types.StringNull()
	}

	// Restore write-only attributes (never returned by API)
	data.Password = password
	data.SSHPublicKey = sshPublicKey
	// user_data is write-only — kept null in state. The change-detection baseline lives in
	// private state (untouched here; Read has no config to recompute it).
	data.UserData = types.StringNull()

	// public_ip_id: always reflect what the API reports so import works correctly.
	// Computed+UseStateForUnknown ensures that if the user omits it from config,
	// Terraform keeps the state value without showing a diff.
	if vm.PublicIPID != 0 {
		data.PublicIPID = types.Int64Value(vm.PublicIPID)
	} else {
		data.PublicIPID = types.Int64Null()
	}

	tflog.Debug(ctx, "Read virtual machine", map[string]any{
		"id":     vmID,
		"name":   vm.Name,
		"status": vm.Status,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *VmResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state, plan VmResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// timeouts.update is the ceiling of the whole of Update: the rename, the resize and the move of
	// the network.
	updateTimeout, diags := plan.Timeouts.Update(ctx, vmDefaultUpdateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()

	opts := &client.RequestOpts{}
	if !state.Region.IsNull() && !state.Region.IsUnknown() {
		opts.Region = state.Region.ValueString()
	}
	if !state.ProjectTag.IsNull() && !state.ProjectTag.IsUnknown() {
		opts.ProjectTag = state.ProjectTag.ValueString()
	}

	vmID := state.ID.ValueInt64()
	if state.RestartPending.ValueBool() {
		if err := resumePendingVM(ctx, r.client, vmID, opts, r.pollInterval()); err != nil {
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			resp.Diagnostics.AddError("Unable to Restore VM After Network Update", err.Error())
			return
		}
		state.RestartPending = types.BoolValue(false)
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		plan.RestartPending = types.BoolValue(false)
	}
	if state.DNSConfirmationPending.ValueBool() {
		dns, err := r.client.GetVmDNS(ctx, vmID, opts)
		if err != nil || dns.Pending || dns.ReconcileRequired || dns.Nameserver == nil {
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
			resp.Diagnostics.AddError("Unable to Confirm VM DNS", fmt.Sprintf("VM %d still needs DNS confirmation (error: %v).", vmID, err))
			return
		}
		// The saved value came from the create plan, not a confirmed read. Compare the
		// actual value to the current plan even when refresh was disabled.
		state.DNS = types.StringValue(*dns.Nameserver)
		plan.DNSConfirmationPending = types.BoolValue(false)
	}

	cpuChanged := !state.CPUCores.Equal(plan.CPUCores)
	ramChanged := !state.RAM.Equal(plan.RAM)
	diskSizeChanged := !state.DiskSize.Equal(plan.DiskSize)
	diskTypeChanged := !state.DiskType.Equal(plan.DiskType)
	dnsChanged := managedDNSChanged(state.DNS, plan.DNS)

	// Validate disk size before anything is done to the VM
	if diskSizeChanged && plan.DiskSize.ValueInt64() < state.DiskSize.ValueInt64() {
		resp.Diagnostics.AddError(
			"Invalid Disk Size",
			fmt.Sprintf("Disk size can only be increased. Current: %d GB, requested: %d GB.",
				state.DiskSize.ValueInt64(), plan.DiskSize.ValueInt64()),
		)
		return
	}

	// A move of the main network is checked by the panel before the VM is touched, the rename
	// included: a refusal leaves everything as it was.
	var forecast *client.MovedPrimaryLocalNetwork
	if wantsMove(&state, &plan) {
		var err error
		forecast, err = r.client.MovePrimaryLocalNetwork(ctx, vmID, r.moveRequest(&plan, true), opts)
		if err != nil {
			summary, detail := moveRefusal(err, plan.LocalNetworkID.ValueInt64())
			resp.Diagnostics.AddError(summary, detail)
			return
		}
	}
	var dnsForecast *client.ChangedVmDNS
	if dnsChanged {
		var err error
		dnsForecast, err = r.client.ChangeVmDNS(ctx, vmID, plan.DNS.ValueString(), true, opts)
		if err != nil {
			resp.Diagnostics.AddError("Unable to Check VM DNS", err.Error())
			return
		}
	}
	unsettledMove := forecast != nil && forecast.PendingRecovery
	unchecked, failed := r.checkCredentials(ctx, vmID, &state, &plan, opts, unsettledMove)
	if failed != nil {
		resp.Diagnostics.AddError(failed.summary, failed.err.Error())
		return
	}

	// Rename VM if name changed
	if !state.Name.Equal(plan.Name) {
		newName := plan.Name.ValueString()

		tflog.Info(ctx, "Renaming virtual machine", map[string]any{
			"id":       vmID,
			"old_name": state.Name.ValueString(),
			"new_name": newName,
		})

		err := r.client.RenameVm(ctx, vmID, client.RenameVmRequest{Name: newName}, opts)
		if err != nil {
			resp.Diagnostics.AddError("Unable to Rename Virtual Machine", err.Error())
			return
		}
	}

	needsUpdate := cpuChanged || ramChanged || diskSizeChanged || diskTypeChanged || dnsChanged

	// A password or SSH key the panel takes is written to the state at once. The error of a password
	// that is saved but not applied comes last, after the whole state is written.
	credentials := &credentialUpdate{unchecked: unchecked, accepted: func() {
		resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
	}}
	defer func() { resp.Diagnostics.Append(credentials.unapplied...) }()
	// sendAlone sends them when nothing else stops the VM.
	sendAlone := func() {
		if failed := r.changeCredentials(ctx, vmID, &state, &plan, opts, credentials); failed != nil {
			resp.Diagnostics.AddError(failed.summary, failed.err.Error())
		}
	}

	// moved is the panel's answer to a move that was made: the guest may have to be configured.
	var moved *client.MovedPrimaryLocalNetwork
	restartPending := false
	switch {
	case forecast != nil && (forecast.Changed || forecast.PendingRecovery):
		// The main interface moves, and the VM has to be stopped for it. What else changes with it
		// is done in the same stop. A VM with an earlier move that was never settled has no forecast
		// (the panel answers changed=false and pendingRecovery=true): whether it has to move is
		// found out by the move itself, which settles the earlier one first, and it needs the VM
		// stopped if it goes on.
		moved = r.updateWithMove(ctx, &resp.Diagnostics, vmID, &state, &plan, opts, forecast, &restartPending, credentials)
	case forecast != nil:
		// The interface is in the network already and only the panel's record of it is off: the
		// record is put right, and the VM is not stopped for that.
		if _, err := r.movePrimaryNetwork(ctx, vmID, &plan, opts, forecast); err != nil {
			summary, detail := moveRefusal(err, plan.LocalNetworkID.ValueInt64())
			resp.Diagnostics.AddError(summary, detail)
			return
		}
		switch {
		case needsUpdate:
			resp.Diagnostics.Append(r.updateWithoutMove(ctx, vmID, &state, &plan, opts, &restartPending, credentials)...)
		case credentialsDue(&state, &plan):
			sendAlone()
		}
	case needsUpdate:
		resp.Diagnostics.Append(r.updateWithoutMove(ctx, vmID, &state, &plan, opts, &restartPending, credentials)...)
	case credentialsDue(&state, &plan):
		sendAlone()
	}
	if resp.Diagnostics.HasError() {
		if restartPending {
			state.RestartPending = types.BoolValue(true)
			resp.Diagnostics.Append(resp.State.Set(ctx, &state)...)
		}
		return
	}

	// Read back the current VM state. Use GetVmStatus (not GetVm): the /status endpoint
	// includes VMs in ERROR status, so a VM that errored mid-update is still read and its
	// partially-applied state persisted, instead of failing the read and losing state.
	readCtx, cancelRead := readBackContext(ctx)
	defer cancelRead()
	vm, err := r.client.GetVmStatus(readCtx, state.ID.ValueInt64(), opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Read Virtual Machine after update", err.Error())
		return
	}

	// The plan promised the network; Terraform would report a different one as an inconsistent
	// result, which says nothing of what happened.
	if forecast != nil && vm.LocalNetworkID != plan.LocalNetworkID.ValueInt64() {
		resp.Diagnostics.AddError(
			"The virtual machine is not in the network it was moved to",
			fmt.Sprintf("The panel accepted the move of VM %d to network %d, but it reports the VM in network %d. "+
				"Run terraform plan to see where the VM is, and apply again. If it happens again, contact support.",
				vmID, plan.LocalNetworkID.ValueInt64(), vm.LocalNetworkID),
		)
		return
	}
	// moved comes only from a move that was due: the panel says changed=false to a request that is
	// repeated after a reply that was lost, and the VM was moved all the same.
	if moved != nil && moved.RequiresGuestConfiguration {
		summary, detail := guestConfigurationWarning(moved)
		resp.Diagnostics.AddWarning(summary, detail)
	}
	if dnsForecast != nil && dnsForecast.RequiresGuestConfiguration {
		resp.Diagnostics.AddWarning("Guest DNS needs configuration", "The VM has no cloud-init; configure DNS inside the guest as well.")
	}

	plan.ID = state.ID
	plan.Region = state.Region
	plan.ProjectTag = state.ProjectTag
	// Keep the planned name rather than echoing the API name: a rename read-back can
	// race and briefly return the old name, which would trip "Provider produced
	// inconsistent result after apply" (the plan promised the new name).
	plan.Status = types.StringValue(vm.Status)
	plan.CPUCores = types.Int64Value(vm.CPUCores)
	plan.RAM = types.Int64Value(vm.RAM)
	plan.DiskSize = types.Int64Value(vm.DiskSize)
	plan.DiskType = types.StringValue(vm.DiskType)
	plan.PrivateIP = types.StringValue(vm.PrivateIP)
	plan.LocalNetworkID = types.Int64Value(vm.LocalNetworkID)

	// Image fields from API
	if vm.ImageID != 0 {
		plan.ImageID = types.Int64Value(vm.ImageID)
	} else {
		plan.ImageID = state.ImageID
	}
	if vm.ImageName != "" {
		plan.ImageName = types.StringValue(vm.ImageName)
	} else {
		plan.ImageName = types.StringNull()
	}
	if vm.ImageSlug != "" {
		plan.ImageSlug = types.StringValue(vm.ImageSlug)
	} else {
		plan.ImageSlug = types.StringNull()
	}

	if vm.PublicIP != "" {
		plan.PublicIP = types.StringValue(vm.PublicIP)
	} else {
		plan.PublicIP = types.StringNull()
	}
	// The planned id is the one of the state, null included: Update does not change the public
	// interface, and Terraform refuses another value than the promised one. The answer is taken only
	// when the plan does not know the id; one that changed outside Terraform is recorded by the next
	// refresh.
	if plan.PublicInterfaceID.IsUnknown() {
		plan.PublicInterfaceID = types.Int64PointerValue(vm.PublicInterfaceID)
	}
	switch {
	case forecast != nil:
		plan.PrimaryInterfaceID = r.primaryInterfaceID(readCtx, &resp.Diagnostics, vm, opts)
	case plan.PrimaryInterfaceID.IsUnknown():
		// The network was not known at plan and is the one the VM is in: the interface is the same.
		plan.PrimaryInterfaceID = state.PrimaryInterfaceID
	}

	if vm.Description != "" {
		plan.Description = types.StringValue(vm.Description)
	} else if !plan.Description.IsNull() {
		plan.Description = types.StringNull()
	}

	if vm.PublicIPID != 0 {
		plan.PublicIPID = types.Int64Value(vm.PublicIPID)
	} else {
		plan.PublicIPID = types.Int64Null()
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

// primaryInterfaceID is the id of the main interface of a VM that was created or moved. A list of
// interfaces that cannot be read leaves it null and does not fail the apply: the user is warned,
// unless the panel does not have the call at all. The next refresh reads it again.
func (r *VmResource) primaryInterfaceID(ctx context.Context, diags *diag.Diagnostics, vm *client.Vm, opts *client.RequestOpts) types.Int64 {
	id, err := r.client.GetPrimaryInterfaceID(ctx, vm, opts)
	switch {
	case err == nil:
		return types.Int64PointerValue(id)
	case client.IsRouteMissing(err):
		tflog.Warn(ctx, "The panel cannot list the interfaces of a virtual machine, primary_interface_id is null", map[string]any{"id": vm.ID})
	default:
		diags.AddWarning("The id of the main network interface is not known",
			fmt.Sprintf("The interfaces of virtual machine %d could not be listed, so primary_interface_id is null: %v. "+
				"The next refresh reads it again.", vm.ID, err))
	}
	return types.Int64Null()
}

// updateWithoutMove changes cpu, ram and disk of a VM whose network stays: a running VM is stopped
// once for all of it and started once afterwards, and a new password or SSH key is written in the
// same stop, for the start to apply. The ceiling of the update (timeouts.update), or an
// interruption, can end ctx at any step: a VM that the update stopped is started on a context of
// its own (see reserveContext), however the update ended.
func (r *VmResource) updateWithoutMove(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts, restartPending *bool, credentials *credentialUpdate) diag.Diagnostics {
	var diags diag.Diagnostics

	// A change of cpu and ram alone is made to a running VM without a stop when the panel can (the
	// rule of the plan, decided again on the VM as it is now). A refusal of the panel then ends the
	// apply: the VM is not stopped for a change the plan did not say would stop it.
	// GetVmStatus (not GetVm) so an ERROR-status VM is still readable here and treated as
	// not-running, rather than failing the read on a VM the plain endpoint omits. The one read serves
	// both the decision and the stop.
	vm, err := r.client.GetVmStatus(ctx, vmID, opts)
	if err != nil {
		diags.AddError("Unable to Stop VM for update", fmt.Sprintf("read VM: %s", err))
		return diags
	}
	if onlyResize(state, plan) {
		if onTheFly, _ := resizeWithoutStop(vm, state, plan); onTheFly {
			if err := r.updateResources(ctx, vmID, state, plan, opts); err != nil {
				diags.AddError("Unable to Update VM Resources",
					fmt.Sprintf("%s. The VM was not stopped.", err))
				return diags
			}
			// The VM runs, so a new password reboots it: that reboot is waited for.
			if credentialsDue(state, plan) {
				if failed := r.changeCredentials(ctx, vmID, state, plan, opts, credentials); failed != nil {
					diags.AddError(failed.summary, failed.err.Error())
				}
			}
			return diags
		}
	}

	// Stop once before all updates
	needsRestart, err := r.stopIfRunning(ctx, vmID, vm, opts)
	if err != nil {
		diags.AddError("Unable to Stop VM for update", err.Error())
		return diags
	}

	var send func() *updateStepError
	if credentialsDue(state, plan) {
		// The reboot is not waited for: the start of the VM applies the values.
		send = func() *updateStepError {
			_, failed := r.sendCredentials(ctx, vmID, state, plan, opts, credentials)
			return failed
		}
	}
	if failed := r.updateStopped(ctx, vmID, state, plan, opts, send); failed != nil {
		detail := failed.err.Error()
		if needsRestart {
			tflog.Warn(ctx, "VM update failed, attempting to restart VM", map[string]any{"id": vmID, "step": failed.summary})
			startCtx, cancel := reserveContext(ctx)
			defer cancel()
			if err := r.startUpdatedVM(startCtx, vmID, opts); err != nil {
				detail += fmt.Sprintf(" The VM could not be started again: %s", err)
				switch {
				case managedDNSChanged(state.DNS, plan.DNS):
					*restartPending = true
				case credentials.passwordSent:
					credentials.unapplied.Append(passwordNotRebooted(vmID, fmt.Sprintf("it could not be started again: %v", err))...)
				}
			} else {
				detail += " The VM was started again."
			}
		}
		diags.AddError(failed.summary, detail)
		return diags
	}

	// Start once after all updates
	if needsRestart {
		startCtx, cancel := reserveContext(ctx)
		defer cancel()
		if err := r.startAndWait(startCtx, vmID, opts); err != nil {
			switch {
			case managedDNSChanged(state.DNS, plan.DNS):
				*restartPending = true
				diags.AddError("VM updated but not restarted", fmt.Sprintf("Changes were applied, but the VM failed to restart: %s. The next apply will retry the restart.", err))
			case credentials.passwordSent:
				credentials.unapplied.Append(passwordNotStarted(vmID, err)...)
			default:
				diags.AddWarning(
					"VM updated but not restarted",
					fmt.Sprintf("Changes were applied, but the VM failed to restart: %s", err.Error()),
				)
			}
		}
	}
	return diags
}

// updateStopped applies the changes of cpu, ram, disk and dns that the plan asks for to a VM that
// is stopped, in this order. send, when not nil, writes a new SSH key and password, and the order is
// then dns, the key and password, cpu and ram, the disk: the panel refuses a change of dns while a
// key or password written before it is not applied. It does not start the VM, whatever happens.
func (r *VmResource) updateStopped(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts, send func() *updateStepError) *updateStepError {
	resources := func() *updateStepError {
		if !state.CPUCores.Equal(plan.CPUCores) || !state.RAM.Equal(plan.RAM) {
			if err := r.updateResources(ctx, vmID, state, plan, opts); err != nil {
				return &updateStepError{"Unable to Update VM Resources", err}
			}
		}
		return nil
	}
	disk := func() *updateStepError {
		if !state.DiskSize.Equal(plan.DiskSize) || !state.DiskType.Equal(plan.DiskType) {
			if err := r.updateDisk(ctx, vmID, state, plan, opts); err != nil {
				return &updateStepError{"Unable to Update VM Disk", err}
			}
		}
		return nil
	}
	dns := func() *updateStepError {
		if managedDNSChanged(state.DNS, plan.DNS) {
			if _, err := r.client.ChangeVmDNS(ctx, vmID, plan.DNS.ValueString(), false, opts); err != nil {
				return &updateStepError{"Unable to Update VM DNS", err}
			}
		}
		return nil
	}

	steps := []func() *updateStepError{resources, disk, dns}
	if send != nil {
		steps = []func() *updateStepError{dns, send, resources, disk}
	}
	for _, step := range steps {
		if failed := step(); failed != nil {
			return failed
		}
	}
	return nil
}

// onlyResize reports whether cpu_cores or ram is all that changes of what updateWithoutMove does.
func onlyResize(state, plan *VmResourceModel) bool {
	return resized(state, plan) &&
		state.DiskSize.Equal(plan.DiskSize) && state.DiskType.Equal(plan.DiskType) &&
		!managedDNSChanged(state.DNS, plan.DNS)
}

func managedDNSChanged(state, plan types.String) bool {
	return !plan.IsNull() && !plan.IsUnknown() && !state.Equal(plan)
}

// updateResources applies the new cpu and ram to a VM that is stopped, or that the panel can increase
// while it runs (resizeWithoutStop).
func (r *VmResource) updateResources(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts) error {
	tflog.Info(ctx, "Updating VM resources", map[string]any{
		"id":      vmID,
		"old_cpu": state.CPUCores.ValueInt64(),
		"new_cpu": plan.CPUCores.ValueInt64(),
		"old_ram": state.RAM.ValueInt64(),
		"new_ram": plan.RAM.ValueInt64(),
	})

	updateReq := client.UpdateVmResourcesRequest{
		CPUCores: plan.CPUCores.ValueInt64(),
		RAM:      plan.RAM.ValueInt64(),
	}
	if err := r.client.UpdateVmResources(ctx, vmID, updateReq, opts); err != nil {
		return err
	}

	tflog.Info(ctx, "VM resources updated", map[string]any{
		"id":        vmID,
		"cpu_cores": plan.CPUCores.ValueInt64(),
		"ram":       plan.RAM.ValueInt64(),
	})
	return nil
}

// updateDisk applies the new disk size and type to a stopped VM.
func (r *VmResource) updateDisk(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts) error {
	tflog.Info(ctx, "Updating VM disk", map[string]any{
		"id":            vmID,
		"old_disk_size": state.DiskSize.ValueInt64(),
		"new_disk_size": plan.DiskSize.ValueInt64(),
		"old_disk_type": state.DiskType.ValueString(),
		"new_disk_type": plan.DiskType.ValueString(),
	})

	updateReq := client.UpdateVmDiskRequest{}
	if !state.DiskSize.Equal(plan.DiskSize) {
		size := plan.DiskSize.ValueInt64()
		updateReq.DiskSize = &size
	}
	if !state.DiskType.Equal(plan.DiskType) {
		dt := plan.DiskType.ValueString()
		updateReq.DiskType = &dt
	}
	if err := r.client.UpdateVmDisk(ctx, vmID, updateReq, opts); err != nil {
		return err
	}

	tflog.Info(ctx, "VM disk updated", map[string]any{
		"id":        vmID,
		"disk_size": plan.DiskSize.ValueInt64(),
		"disk_type": plan.DiskType.ValueString(),
	})
	return nil
}

func (r *VmResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := strconv.ParseInt(req.ID, 10, 64)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid Import ID",
			fmt.Sprintf("Expected integer VM ID, got: %s\n\n"+
				"Usage: terraform import prodata_vm.example <vm_id>\n"+
				"Example: terraform import prodata_vm.example 123", req.ID),
		)
		return
	}

	tflog.Info(ctx, "Importing virtual machine", map[string]any{"id": id})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("region"), r.client.Region)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_tag"), r.client.ProjectTag)...)
}

func (r *VmResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data VmResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	if data.DNSConfirmationPending.ValueBool() {
		resp.Diagnostics.AddError("VM DNS creation needs recovery", "This VM was created but its DNS was not confirmed. Deletion is blocked to protect it from a tainted replacement. Verify the VM, restore its resource configuration if it was removed or changed to require replacement, run terraform untaint for this resource, and apply again to confirm DNS before deleting or replacing it.")
		return
	}
	if data.RestartPending.ValueBool() {
		resp.Diagnostics.AddError("VM restart needs recovery", "A network update could not confirm the VM's restart. Restore the previous resource configuration if it was removed or changed to require replacement, then apply to restore the VM before deleting or replacing it.")
		return
	}

	opts := &client.RequestOpts{}
	if !data.Region.IsNull() && !data.Region.IsUnknown() {
		opts.Region = data.Region.ValueString()
	}
	if !data.ProjectTag.IsNull() && !data.ProjectTag.IsUnknown() {
		opts.ProjectTag = data.ProjectTag.ValueString()
	}

	vmID := data.ID.ValueInt64()

	tflog.Debug(ctx, "Deleting virtual machine", map[string]any{"id": vmID})

	err := r.client.DeleteVm(ctx, vmID, opts)
	if err != nil && !client.IsAPIError(err, 601) {
		resp.Diagnostics.AddError("Unable to Delete Virtual Machine", err.Error())
		return
	}

	// Some panel versions return success without deleting an ERROR-status VM. Keep the
	// Terraform state until the panel's status endpoint explicitly reports this VM absent.
	// A transport failure or a generic HTTP 404 is not evidence that this VM is gone.
	vm, verifyErr := r.client.GetVmStatus(ctx, vmID, opts)
	if verifyErr == nil {
		resp.Diagnostics.AddError("VM deletion was not confirmed",
			fmt.Sprintf("The panel still reports VM %d with status %s after the delete request. Terraform retains its state; verify and retry deletion.", vmID, vm.Status))
		return
	}
	if !client.IsAPIError(verifyErr, 601) {
		resp.Diagnostics.AddError("VM deletion was not confirmed",
			fmt.Sprintf("Unable to verify that VM %d is absent from the panel: %s. Terraform retains its state; verify and retry deletion.", vmID, verifyErr))
		return
	}

	tflog.Debug(ctx, "Virtual machine no longer visible in panel", map[string]any{"id": vmID})
}

// stopIfRunning stops the VM, as it was just read (vm), if it is RUNNING and waits for STOPPED state.
// Returns true if the VM was stopped (and should be restarted after the operation). When the update
// goes no further and the VM is off or on its way to it because of this stop, as it may be after a
// stop whose answer says nothing final, after a wait that fails and after ctx ends, nothing else was
// done to the VM: it is started again, and the error says what became of it. A stop that the panel
// refuses for good leaves the VM as it was, and the error is the refusal.
func (r *VmResource) stopIfRunning(ctx context.Context, vmID int64, vm *client.Vm, opts *client.RequestOpts) (bool, error) {
	if vm.Status != "RUNNING" {
		return false, nil
	}

	tflog.Info(ctx, "VM is running, stopping before update", map[string]any{"id": vmID})

	if err := r.client.StopVm(ctx, vmID, opts); err != nil {
		stopErr := fmt.Errorf("stop VM: %w", err)
		if !inconclusive(err) {
			return false, stopErr
		}
		// Carried out, perhaps, although the answer says nothing final or did not come. A call that
		// ctx cut short fails that way too (it is no answer of the panel); an answer that is final is
		// the panel's last word, whether or not ctx ended as it was read.
		return false, r.startedAgainAfter(ctx, vmID, opts, stopErr)
	}
	if err := r.client.WaitForVmStatusEvery(ctx, vmID, "STOPPED", 5*time.Minute, r.pollInterval(), opts); err != nil {
		return false, r.startedAgainAfter(ctx, vmID, opts, err)
	}
	return true, nil
}

// startedAgainAfter adds to err what became of a VM that a stop of ours has stopped, or may have
// stopped, when the update goes no further: the stop that was accepted goes on after the wait for it
// is given up, and one that failed without saying may have been carried out. The VM is looked at and
// started again on a context of its own (see reserveContext). Neither kind of stop shows in the
// status at once, so a VM that reads RUNNING is looked at for as long as a lag of the panel's view
// can last before it is taken for up (see startAgain).
func (r *VmResource) startedAgainAfter(ctx context.Context, vmID int64, opts *client.RequestOpts, err error) error {
	return fmt.Errorf("%w; %s", err, startAfterInterruption(ctx, r.client, vmID, opts, r.pollInterval(), true))
}

// startAndWait starts the VM and waits for RUNNING state.
func (r *VmResource) startAndWait(ctx context.Context, vmID int64, opts *client.RequestOpts) error {
	tflog.Info(ctx, "Restarting VM after update", map[string]any{"id": vmID})
	if err := r.startUpdatedVM(ctx, vmID, opts); err != nil {
		return fmt.Errorf("start VM: %w", err)
	}
	return r.client.WaitForVmStatusEvery(ctx, vmID, "RUNNING", 5*time.Minute, r.pollInterval(), opts)
}

// startUpdatedVM starts a VM that the update stopped. An answer that says nothing final (see
// inconclusive) does not end it: the start may have been carried out although its reply did not come,
// and the panel may still be busy with the step that the VM was stopped for, as it is with a step that
// the ceiling of the update cut short. The VM is then looked at and started until it is up, for as long
// as a start after an interruption of the restart cycle is (see startAgain). An answer that is final,
// such as a refusal, is the result at once. ctx is one the VM can still be started on (see
// reserveContext).
func (r *VmResource) startUpdatedVM(ctx context.Context, vmID int64, opts *client.RequestOpts) error {
	err := r.client.StartVm(ctx, vmID, opts)
	if err == nil || !inconclusive(err) {
		return err
	}
	if up, said := startAgain(ctx, r.client, vmID, opts, r.pollInterval(), false); !up {
		return fmt.Errorf("%w; %s", err, said)
	}
	return nil
}
