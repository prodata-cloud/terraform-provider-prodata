package datasources

import (
	"context"
	"fmt"

	"terraform-provider-prodata/internal/client"
	"terraform-provider-prodata/internal/tfutil"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ datasource.DataSource              = &VmDataSource{}
	_ datasource.DataSourceWithConfigure = &VmDataSource{}
)

type VmDataSource struct {
	client *client.Client
}

type VmDataSourceModel struct {
	ID             types.Int64  `tfsdk:"id"`
	Guid           types.String `tfsdk:"guid"`
	Region         types.String `tfsdk:"region"`
	ProjectTag     types.String `tfsdk:"project_tag"`
	Name           types.String `tfsdk:"name"`
	Status         types.String `tfsdk:"status"`
	CPUCores       types.Int64  `tfsdk:"cpu_cores"`
	RAM            types.Int64  `tfsdk:"ram"`
	DiskSize       types.Int64  `tfsdk:"disk_size"`
	DiskType       types.String `tfsdk:"disk_type"`
	PrivateIP      types.String `tfsdk:"private_ip"`
	PublicIP       types.String `tfsdk:"public_ip"`
	LocalNetworkID types.Int64  `tfsdk:"local_network_id"`
	Description    types.String `tfsdk:"description"`

	PrimaryInterfaceID types.Int64 `tfsdk:"primary_interface_id"`
	PublicInterfaceID  types.Int64 `tfsdk:"public_interface_id"`
}

func NewVmDataSource() datasource.DataSource {
	return &VmDataSource{}
}

func (d *VmDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_vm"
}

func (d *VmDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Lookup a ProData virtual machine by ID.",

		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "The unique identifier of the virtual machine.",
				Required:            true,
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID override. If not specified, uses the provider's default region.",
				Optional:            true,
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project Tag override. If not specified, uses the provider's default project tag.",
				Optional:            true,
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "The name of the virtual machine.",
				Computed:            true,
			},
			"guid": schema.StringAttribute{
				MarkdownDescription: "The VM's globally-unique identifier assigned by the panel. " +
					"Use this to reference the VM as a load balancer backend (`prodata_lb.backend_group.vm_ids`).",
				Computed: true,
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "The current status of the virtual machine.",
				Computed:            true,
			},
			"cpu_cores": schema.Int64Attribute{
				MarkdownDescription: "The number of CPU cores.",
				Computed:            true,
			},
			"ram": schema.Int64Attribute{
				MarkdownDescription: "The amount of RAM in GB.",
				Computed:            true,
			},
			"disk_size": schema.Int64Attribute{
				MarkdownDescription: "The size of the disk in GB.",
				Computed:            true,
			},
			"disk_type": schema.StringAttribute{
				MarkdownDescription: "The type of disk (HDD, SSD, or NVME).",
				Computed:            true,
			},
			"private_ip": schema.StringAttribute{
				MarkdownDescription: "The private IP address of the virtual machine.",
				Computed:            true,
			},
			"public_ip": schema.StringAttribute{
				MarkdownDescription: "The public IP address of the virtual machine (if any).",
				Computed:            true,
			},
			"local_network_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the local network the VM is attached to.",
				Computed:            true,
			},
			"description": schema.StringAttribute{
				MarkdownDescription: "Description of the virtual machine.",
				Computed:            true,
			},
			"primary_interface_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the VM's main network interface, the one in the network " +
					"`local_network_id`: the value for `interface_id` of a security group attachment. Null when " +
					"the VM has no interface in that network or the panel cannot list the VM's interfaces.",
				Computed: true,
			},
			"public_interface_id": schema.Int64Attribute{
				MarkdownDescription: "The ID of the VM's public interface: the value for `interface_id` of a " +
					"security group attachment. It may be set while `public_ip` is empty: that is so when the " +
					"address was attached to the VM in the panel. It is null when the VM has no public interface " +
					"or the panel does not report the field.",
				Computed: true,
			},
		},
	}
}

func (d *VmDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}

	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError(
			"Unexpected Data Source Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T. Please report this issue to the provider developers.", req.ProviderData),
		)
		return
	}

	d.client = c
}

func (d *VmDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data VmDataSourceModel

	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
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

	tflog.Debug(ctx, "Reading virtual machine", map[string]any{
		"id":          vmID,
		"region":      opts.Region,
		"project_tag": opts.ProjectTag,
	})

	vm, err := d.client.GetVm(ctx, vmID, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Read Virtual Machine", err.Error())
		return
	}

	data.Guid = tfutil.StringOrNull(vm.Guid)
	data.Name = types.StringValue(vm.Name)
	data.Status = types.StringValue(vm.Status)
	data.CPUCores = types.Int64Value(vm.CPUCores)
	data.RAM = types.Int64Value(vm.RAM)
	data.DiskSize = types.Int64Value(vm.DiskSize)
	data.DiskType = types.StringValue(vm.DiskType)
	data.PrivateIP = types.StringValue(vm.PrivateIP)
	data.LocalNetworkID = types.Int64Value(vm.LocalNetworkID)

	if vm.PublicIP != "" {
		data.PublicIP = types.StringValue(vm.PublicIP)
	} else {
		data.PublicIP = types.StringNull()
	}

	if vm.Description != "" {
		data.Description = types.StringValue(vm.Description)
	} else {
		data.Description = types.StringNull()
	}

	data.PublicInterfaceID = types.Int64PointerValue(vm.PublicInterfaceID)

	// A list of interfaces that cannot be read does not fail the lookup. A panel without the call is
	// not worth a warning.
	data.PrimaryInterfaceID = types.Int64Null()
	switch id, err := d.client.GetPrimaryInterfaceID(ctx, vm, opts); {
	case err == nil:
		data.PrimaryInterfaceID = types.Int64PointerValue(id)
	case client.IsRouteMissing(err):
		tflog.Warn(ctx, "The panel cannot list the interfaces of a virtual machine, primary_interface_id is null", map[string]any{"id": vmID})
	default:
		resp.Diagnostics.AddWarning("The id of the main network interface is not known",
			fmt.Sprintf("The interfaces of virtual machine %d could not be listed, so primary_interface_id is null: %v.", vmID, err))
	}

	tflog.Debug(ctx, "Successfully read virtual machine", map[string]any{
		"id":     vmID,
		"name":   vm.Name,
		"status": vm.Status,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
