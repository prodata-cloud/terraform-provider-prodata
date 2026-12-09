package datasources

import (
	"context"
	"fmt"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/datasource/schema"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ datasource.DataSourceWithConfigure = &GatewayCandidatesDataSource{}
	_ datasource.DataSourceWithConfigure = &LocalNetworkConnectivityDataSource{}
)

// configuredClient is the provider's client handed to a data source's Configure.
func configuredClient(req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) *client.Client {
	if req.ProviderData == nil {
		return nil
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Data Source Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T. Please report this issue to the provider developers.", req.ProviderData))
	}
	return c
}

var scopeAttributes = map[string]schema.Attribute{
	"region": schema.StringAttribute{
		MarkdownDescription: "Region ID override. If not specified, uses the provider's default region.",
		Optional:            true,
	},
	"project_tag": schema.StringAttribute{
		MarkdownDescription: "Project Tag override. If not specified, uses the provider's default project tag.",
		Optional:            true,
	},
}

// ---- prodata_gateway_candidates ----

type GatewayCandidatesDataSource struct{ client *client.Client }

type gatewayCandidatesModel struct {
	NetworkID  types.Int64             `tfsdk:"network_id"`
	Type       types.String            `tfsdk:"type"`
	Region     types.String            `tfsdk:"region"`
	ProjectTag types.String            `tfsdk:"project_tag"`
	Candidates []gatewayCandidateModel `tfsdk:"candidates"`
}

type gatewayCandidateModel struct {
	Type              types.String `tfsdk:"type"`
	ID                types.Int64  `tfsdk:"id"`
	Name              types.String `tfsdk:"name"`
	Role              types.String `tfsdk:"role"`
	Status            types.String `tfsdk:"status"`
	InterfaceID       types.Int64  `tfsdk:"interface_id"`
	Address           types.String `tfsdk:"address"`
	Available         types.Bool   `tfsdk:"available"`
	UnavailableReason types.String `tfsdk:"unavailable_reason"`
}

func NewGatewayCandidatesDataSource() datasource.DataSource { return &GatewayCandidatesDataSource{} }

func (d *GatewayCandidatesDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_gateway_candidates"
}

func (d *GatewayCandidatesDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := map[string]schema.Attribute{
		"network_id": schema.Int64Attribute{MarkdownDescription: "The local network.", Required: true},
		"type": schema.StringAttribute{
			MarkdownDescription: "`ROUTER` (routers on the network) or `VM` (the customer's VMs on it).",
			Required:            true,
			Validators:          []validator.String{stringvalidator.OneOf(client.GatewayTypeRouter, client.GatewayTypeVM)},
		},
		"candidates": schema.ListNestedAttribute{
			MarkdownDescription: "The candidates; one with `available` set can go into a cluster's `gateway_selection` " +
				"(`type`, `id`, `interface_id`, and `address` as `expected_address`).",
			Computed: true,
			NestedObject: schema.NestedAttributeObject{Attributes: map[string]schema.Attribute{
				"type":               schema.StringAttribute{Computed: true, MarkdownDescription: "`VM` or `ROUTER`."},
				"id":                 schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of the VM or router."},
				"name":               schema.StringAttribute{Computed: true, MarkdownDescription: "Its name."},
				"role":               schema.StringAttribute{Computed: true, MarkdownDescription: "Its role, as the panel reports it."},
				"status":             schema.StringAttribute{Computed: true, MarkdownDescription: "Its status."},
				"interface_id":       schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of its interface on the network; null when not confirmed."},
				"address":            schema.StringAttribute{Computed: true, MarkdownDescription: "The interface's address."},
				"available":          schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether it can be selected now."},
				"unavailable_reason": schema.StringAttribute{Computed: true, MarkdownDescription: "Why not: `NOT_RUNNING`, `INTERFACE_UNCONFIRMED` or `ADDRESS_UNAVAILABLE`; null when available."},
			}},
		},
	}
	for k, v := range scopeAttributes {
		attrs[k] = v
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "The VMs or routers that can be the gateway of a local network, for a Kubernetes cluster's " +
			"`gateway_selection`. Requires a panel that supports gateway selection.",
		Attributes: attrs,
	}
}

func (d *GatewayCandidatesDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configuredClient(req, resp)
}

func (d *GatewayCandidatesDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data gatewayCandidatesModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	list, err := d.client.ListGatewayCandidates(ctx, data.NetworkID.ValueInt64(), data.Type.ValueString(), scopeOpts(data.Region, data.ProjectTag))
	if err != nil {
		resp.Diagnostics.AddError("Unable to List Gateway Candidates", unsupportedHint(err))
		return
	}
	data.Candidates = make([]gatewayCandidateModel, 0, len(list))
	for _, c := range list {
		iface := types.Int64Null()
		if c.InterfaceID != nil {
			iface = types.Int64Value(*c.InterfaceID)
		}
		reason := types.StringNull()
		if c.UnavailableReason != "" {
			reason = types.StringValue(c.UnavailableReason)
		}
		data.Candidates = append(data.Candidates, gatewayCandidateModel{
			Type: types.StringValue(c.Type), ID: types.Int64Value(c.ID), Name: types.StringValue(c.Name),
			Role: types.StringValue(c.Role), Status: types.StringValue(c.Status), InterfaceID: iface,
			Address: types.StringValue(c.Address), Available: types.BoolValue(c.UnavailableReason == "" && c.InterfaceID != nil),
			UnavailableReason: reason,
		})
	}
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// ---- prodata_local_network_connectivity ----

type LocalNetworkConnectivityDataSource struct{ client *client.Client }

type localNetworkConnectivityModel struct {
	NetworkID         types.Int64  `tfsdk:"network_id"`
	Region            types.String `tfsdk:"region"`
	ProjectTag        types.String `tfsdk:"project_tag"`
	RouterConnected   types.Bool   `tfsdk:"router_connected"`
	RouterHasPublicIP types.Bool   `tfsdk:"router_has_public_ip"`
	InternetEnabled   types.Bool   `tfsdk:"internet_enabled"`
}

func NewLocalNetworkConnectivityDataSource() datasource.DataSource {
	return &LocalNetworkConnectivityDataSource{}
}

func (d *LocalNetworkConnectivityDataSource) Metadata(_ context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_local_network_connectivity"
}

func (d *LocalNetworkConnectivityDataSource) Schema(_ context.Context, _ datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	attrs := map[string]schema.Attribute{
		"network_id":           schema.Int64Attribute{MarkdownDescription: "The local network.", Required: true},
		"router_connected":     schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether a router is attached to the network."},
		"router_has_public_ip": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether that router has a public IP."},
		"internet_enabled":     schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether the network's machines reach the internet through it."},
	}
	for k, v := range scopeAttributes {
		attrs[k] = v
	}
	resp.Schema = schema.Schema{
		MarkdownDescription: "Whether a local network reaches the internet through a router (see `prodata_router`). " +
			"Requires a panel that reports it.",
		Attributes: attrs,
	}
}

func (d *LocalNetworkConnectivityDataSource) Configure(_ context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
	d.client = configuredClient(req, resp)
}

func (d *LocalNetworkConnectivityDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data localNetworkConnectivityModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	c, err := d.client.GetLocalNetworkConnectivity(ctx, data.NetworkID.ValueInt64(), scopeOpts(data.Region, data.ProjectTag))
	if err != nil {
		resp.Diagnostics.AddError("Unable to Read Network Connectivity", unsupportedHint(err))
		return
	}
	data.RouterConnected = types.BoolValue(c.RouterConnected)
	data.RouterHasPublicIP = types.BoolValue(c.RouterHasPublicIP)
	data.InternetEnabled = types.BoolValue(c.InternetEnabled)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// unsupportedHint explains a 404, which is also how a panel without the endpoint answers.
func unsupportedHint(err error) string {
	if client.IsNotFound(err) {
		return err.Error() + ". Either the network does not exist in this region and project, or the panel does not support this data source yet."
	}
	return err.Error()
}
