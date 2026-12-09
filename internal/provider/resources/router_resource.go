package resources

import (
	"context"
	"fmt"
	"sort"
	"strconv"
	"time"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                = &RouterResource{}
	_ resource.ResourceWithConfigure   = &RouterResource{}
	_ resource.ResourceWithImportState = &RouterResource{}
)

const (
	routerDefaultCreateTime = 20 * time.Minute
	routerDefaultUpdateTime = 20 * time.Minute
	routerDefaultDeleteTime = 5 * time.Minute
)

// routerPollInterval is a variable only so tests can shorten it.
var routerPollInterval = 10 * time.Second

type RouterResource struct {
	client *client.Client
}

type RouterResourceModel struct {
	ID                      types.Int64    `tfsdk:"id"`
	Region                  types.String   `tfsdk:"region"`
	ProjectTag              types.String   `tfsdk:"project_tag"`
	Name                    types.String   `tfsdk:"name"`
	PublicIPID              types.Int64    `tfsdk:"public_ip_id"`
	DeletePublicIPOnDestroy types.Bool     `tfsdk:"delete_public_ip_on_destroy"`
	Network                 types.Set      `tfsdk:"network"`
	Status                  types.String   `tfsdk:"status"`
	PublicIP                types.String   `tfsdk:"public_ip"`
	AttachedNetworks        types.List     `tfsdk:"attached_networks"`
	ServiceIPState          types.String   `tfsdk:"service_ip_state"`
	Timeouts                timeouts.Value `tfsdk:"timeouts"`
}

// routerNetworkModel is one configured network of the router.
type routerNetworkModel struct {
	NetworkID        types.Int64  `tfsdk:"network_id"`
	IP               types.String `tfsdk:"ip"`
	OutboundInternet types.Bool   `tfsdk:"outbound_internet"`
}

var routerNetworkAttrTypes = map[string]attr.Type{
	"network_id":        types.Int64Type,
	"ip":                types.StringType,
	"outbound_internet": types.BoolType,
}

var routerAttachedAttrTypes = map[string]attr.Type{
	"network_id":        types.Int64Type,
	"name":              types.StringType,
	"cidr":              types.StringType,
	"router_ip":         types.StringType,
	"is_subnet_gateway": types.BoolType,
	"outbound_internet": types.BoolType,
}

func NewRouterResource() resource.Resource { return &RouterResource{} }

func (r *RouterResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_router"
}

func (r *RouterResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a ProData router: a managed VM that routes between local networks and, with a public IP, " +
			"gives them outbound internet. A Kubernetes cluster needs a router on its network.",
		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "The router ID.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID override. If not specified, uses the provider's default region.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace(), stringplanmodifier.UseStateForUnknown()},
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project tag override. If not specified, uses the provider's default project_tag.",
				Optional:            true,
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.RequiresReplace(), stringplanmodifier.UseStateForUnknown()},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "The router name, unique among your routers. Can be changed in place.",
				Required:            true,
			},
			"public_ip_id": schema.Int64Attribute{
				MarkdownDescription: "ID of a free public IP (`prodata_public_ip`) for the router. Its networks with " +
					"`outbound_internet` reach the internet through it. Can be changed or removed in place.",
				Optional: true,
			},
			"delete_public_ip_on_destroy": schema.BoolAttribute{
				MarkdownDescription: "Delete the router's public IP together with the router. Default `false`: the IP returns to your free public IPs.",
				Optional:            true,
				Computed:            true,
				Default:             booldefault.StaticBool(false),
			},
			"network": schema.SetNestedAttribute{
				MarkdownDescription: "Local networks attached to the router.",
				Optional:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"network_id": schema.Int64Attribute{
							MarkdownDescription: "ID of the local network.",
							Required:            true,
						},
						"ip": schema.StringAttribute{
							MarkdownDescription: "Address the router takes on the network. Omitted, the router takes the network's " +
								"gateway address, so the network's machines route through it without any configuration. Another " +
								"address must be free; machines then reach other networks only through routes you add to them.",
							Optional: true,
						},
						"outbound_internet": schema.BoolAttribute{
							MarkdownDescription: "Let the network's machines reach the internet through the router's public IP " +
								"(outbound only). Requires `public_ip_id` and the router on the network's gateway address. Default `false`.",
							Optional: true,
							Computed: true,
							Default:  booldefault.StaticBool(false),
						},
					},
				},
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "Router status: `STATUS_NEW`, `STATUS_RUNNING`, `STATUS_ERROR`.",
				Computed:            true,
			},
			"public_ip": schema.StringAttribute{
				MarkdownDescription: "The router's public IP address, if it has one.",
				Computed:            true,
			},
			"service_ip_state": schema.StringAttribute{
				MarkdownDescription: "State of the router's service address that Kubernetes clusters on its networks need: " +
					"`NONE`, `PENDING` or `READY`. Empty on panels that do not report it.",
				Computed: true,
			},
			"attached_networks": schema.ListNestedAttribute{
				MarkdownDescription: "The networks the router holds, as the panel reports them, ordered by network ID.",
				Computed:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"network_id":        schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of the local network."},
						"name":              schema.StringAttribute{Computed: true, MarkdownDescription: "Network name."},
						"cidr":              schema.StringAttribute{Computed: true, MarkdownDescription: "Network CIDR."},
						"router_ip":         schema.StringAttribute{Computed: true, MarkdownDescription: "The router's address on the network."},
						"is_subnet_gateway": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether that address is the network's gateway."},
						"outbound_internet": schema.BoolAttribute{Computed: true, MarkdownDescription: "Whether outbound internet is on."},
					},
				},
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true, Update: true, Delete: true}),
		},
	}
}

func (r *RouterResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T. Please report this issue to the provider developers.", req.ProviderData))
		return
	}
	r.client = c
}

func (r *RouterResource) scope(data *RouterResourceModel) (string, string) {
	region := valueOrDefault(data.Region, r.client.Region)
	projectTag := valueOrDefault(data.ProjectTag, r.client.ProjectTag)
	return region, projectTag
}

func routerNetworks(ctx context.Context, set types.Set, diags *diag.Diagnostics) map[int64]routerNetworkModel {
	out := map[int64]routerNetworkModel{}
	if set.IsNull() || set.IsUnknown() {
		return out
	}
	var list []routerNetworkModel
	diags.Append(set.ElementsAs(ctx, &list, false)...)
	for _, n := range list {
		if _, dup := out[n.NetworkID.ValueInt64()]; dup {
			diags.AddAttributeError(path.Root("network"), "Network attached twice",
				fmt.Sprintf("Network %d is listed more than once.", n.NetworkID.ValueInt64()))
		}
		out[n.NetworkID.ValueInt64()] = n
	}
	return out
}

func routerSpec(n routerNetworkModel) client.RouterNetworkSpec {
	spec := client.RouterNetworkSpec{NetworkID: n.NetworkID.ValueInt64()}
	if !n.IP.IsNull() && !n.IP.IsUnknown() {
		spec.IP = n.IP.ValueString()
	}
	return spec
}

func sortedIDs(m map[int64]routerNetworkModel) []int64 {
	ids := make([]int64, 0, len(m))
	for id := range m {
		ids = append(ids, id)
	}
	sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
	return ids
}

func routerCreateHint(err error, name string) string {
	switch {
	case client.IsAPIError(err, 614):
		return fmt.Sprintf("A router named %q already exists. Import it (terraform import prodata_router.<name> <id>) or choose another name. (%s)", name, err)
	case client.IsAPIError(err, 705):
		return "The router limit of this region is reached. (" + err.Error() + ")"
	case client.IsAPIError(err, 771):
		return "A network is already attached to another router. (" + err.Error() + ")"
	case client.IsAPIError(err, 784), client.IsAPIError(err, 917):
		return "A network address is taken or not a usable host address of that network. (" + err.Error() + ")"
	case client.IsAPIError(err, 939):
		return "Outbound internet needs a public IP on the router (public_ip_id). (" + err.Error() + ")"
	case client.IsAPIError(err, 940):
		return "Outbound internet needs the router on the network's gateway address (leave ip unset). (" + err.Error() + ")"
	case client.IsAPIError(err, 938):
		return "The public IP cannot be removed while a network still has outbound internet. (" + err.Error() + ")"
	}
	return err.Error()
}

func (r *RouterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data RouterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, diags := data.Timeouts.Create(ctx, routerDefaultCreateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	region, projectTag := r.scope(&data)
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
	wanted := routerNetworks(ctx, data.Network, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	body := client.CreateRouterRequest{Region: region, ProjectTag: projectTag, Name: data.Name.ValueString(), Networks: []client.RouterNetworkSpec{}}
	for _, id := range sortedIDs(wanted) {
		body.Networks = append(body.Networks, routerSpec(wanted[id]))
	}
	if !data.PublicIPID.IsNull() && !data.PublicIPID.IsUnknown() {
		id := data.PublicIPID.ValueInt64()
		body.PublicIPID = &id
	}

	// Not retried: the name is reserved by the first create, so a second one could only be refused.
	created, err := r.client.CreateRouter(ctx, body, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Create Router", routerCreateHint(err, body.Name))
		return
	}
	data.ID = types.Int64Value(created.ID)
	data.Region = types.StringValue(region)
	data.ProjectTag = types.StringValue(projectTag)
	r.applyServerState(&data, created, wanted, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	current, err := r.waitRunning(ctx, created.ID, opts)
	if err != nil {
		resp.Diagnostics.AddError("Router Did Not Start", err.Error()+" The router is kept in state; destroy it or apply again.")
		return
	}
	current, err = r.syncOutbound(ctx, current, wanted, opts)
	if current != nil {
		r.applyServerState(&data, current, wanted, &resp.Diagnostics)
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
	}
	if err != nil {
		resp.Diagnostics.AddError("Unable to Set Outbound Internet", routerCreateHint(err, body.Name))
	}
}

// waitRunning polls the router until the panel has built it (STATUS_RUNNING).
func (r *RouterResource) waitRunning(ctx context.Context, id int64, opts *client.RequestOpts) (*client.Router, error) {
	failures := 0
	for {
		router, err := r.client.GetRouter(ctx, id, opts)
		switch {
		case err == nil:
			failures = 0
			switch router.Status {
			case client.RouterStatusRunning:
				return router, nil
			case client.RouterStatusError:
				return router, fmt.Errorf("router %d failed to start (status %s)", id, router.Status)
			case client.RouterStatusDeleting, client.RouterStatusDeleted:
				return router, fmt.Errorf("router %d is being deleted (status %s)", id, router.Status)
			}
		case client.IsNotFound(err):
			return nil, fmt.Errorf("router %d disappeared while it was being built", id)
		default:
			failures++
			if failures > 3 {
				return nil, fmt.Errorf("reading router %d failed %d times in a row: %w", id, failures, err)
			}
		}
		select {
		case <-ctx.Done():
			return router, fmt.Errorf("router %d is not running yet: %w", id, ctx.Err())
		case <-time.After(routerPollInterval):
		}
	}
}

// syncOutbound switches outbound internet on and off per network to match the configuration.
// Networks the router does not hold are left alone.
func (r *RouterResource) syncOutbound(ctx context.Context, router *client.Router, wanted map[int64]routerNetworkModel, opts *client.RequestOpts) (*client.Router, error) {
	return r.setOutbound(ctx, router, wanted, opts, true, true)
}

func (r *RouterResource) setOutbound(ctx context.Context, router *client.Router, wanted map[int64]routerNetworkModel, opts *client.RequestOpts, on, off bool) (*client.Router, error) {
	current := router
	for _, n := range router.Networks {
		want := false
		if w, ok := wanted[n.UserNetID]; ok {
			want = w.OutboundInternet.ValueBool()
		}
		if want == n.OutboundInternet || (want && !on) || (!want && !off) {
			continue
		}
		next, err := r.client.SetRouterOutboundInternet(ctx, router.ID, n.UserNetID, want, opts)
		if err != nil {
			return current, fmt.Errorf("network %d: %w", n.UserNetID, err)
		}
		current = next
	}
	return current, nil
}

// applyServerState writes what the panel reports into data. A network's address is null while the
// router holds the gateway address and none was configured; otherwise it is the panel's.
func (r *RouterResource) applyServerState(data *RouterResourceModel, router *client.Router, prior map[int64]routerNetworkModel, diags *diag.Diagnostics) {
	data.Name = types.StringValue(router.Name)
	data.Status = types.StringValue(router.Status)
	data.PublicIP = types.StringValue(router.PublicIP)
	data.ServiceIPState = types.StringValue(router.ServiceIPState)
	if router.PublicIPID != nil {
		data.PublicIPID = types.Int64Value(*router.PublicIPID)
	} else {
		data.PublicIPID = types.Int64Null()
	}
	if router.Region != "" && (data.Region.IsNull() || data.Region.IsUnknown()) {
		data.Region = types.StringValue(router.Region)
	}

	nets := append([]client.RouterNetwork(nil), router.Networks...)
	sort.Slice(nets, func(i, j int) bool { return nets[i].UserNetID < nets[j].UserNetID })
	configured := make([]attr.Value, 0, len(nets))
	attached := make([]attr.Value, 0, len(nets))
	for _, n := range nets {
		// The address shows when it was configured, and when the router is off the gateway address
		// (so that a configuration without an address, which means the gateway, shows the drift).
		ip := types.StringNull()
		if p, ok := prior[n.UserNetID]; (ok && !p.IP.IsNull() && !p.IP.IsUnknown()) || !n.IsSubnetGateway {
			ip = types.StringValue(n.RouterIP)
		}
		obj, d := types.ObjectValue(routerNetworkAttrTypes, map[string]attr.Value{
			"network_id": types.Int64Value(n.UserNetID), "ip": ip, "outbound_internet": types.BoolValue(n.OutboundInternet),
		})
		diags.Append(d...)
		configured = append(configured, obj)
		obj, d = types.ObjectValue(routerAttachedAttrTypes, map[string]attr.Value{
			"network_id": types.Int64Value(n.UserNetID), "name": types.StringValue(n.Name), "cidr": types.StringValue(n.CIDR),
			"router_ip": types.StringValue(n.RouterIP), "is_subnet_gateway": types.BoolValue(n.IsSubnetGateway),
			"outbound_internet": types.BoolValue(n.OutboundInternet),
		})
		diags.Append(d...)
		attached = append(attached, obj)
	}
	elem := types.ObjectType{AttrTypes: routerNetworkAttrTypes}
	if len(configured) == 0 && data.Network.IsNull() {
		data.Network = types.SetNull(elem)
	} else {
		set, d := types.SetValue(elem, configured)
		diags.Append(d...)
		data.Network = set
	}
	list, d := types.ListValue(types.ObjectType{AttrTypes: routerAttachedAttrTypes}, attached)
	diags.Append(d...)
	data.AttachedNetworks = list
}

func (r *RouterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data RouterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	region, projectTag := r.scope(&data)
	router, err := r.client.GetRouter(ctx, data.ID.ValueInt64(), &client.RequestOpts{Region: region, ProjectTag: projectTag})
	if err != nil {
		if client.IsNotFound(err) {
			tflog.Info(ctx, "Router no longer exists; removing it from state", map[string]any{"id": data.ID.ValueInt64()})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Router", err.Error())
		return
	}
	prior := routerNetworks(ctx, data.Network, &resp.Diagnostics)
	if data.ProjectTag.IsNull() || data.ProjectTag.IsUnknown() {
		data.ProjectTag = types.StringValue(projectTag)
	}
	if data.Region.IsNull() || data.Region.IsUnknown() {
		data.Region = types.StringValue(region)
	}
	if data.DeletePublicIPOnDestroy.IsNull() {
		data.DeletePublicIPOnDestroy = types.BoolValue(false)
	}
	r.applyServerState(&data, router, prior, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *RouterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan, state RouterResourceModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, diags := plan.Timeouts.Update(ctx, routerDefaultUpdateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	id := state.ID.ValueInt64()
	region, projectTag := r.scope(&state)
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
	wanted := routerNetworks(ctx, plan.Network, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}

	current, err := r.client.GetRouter(ctx, id, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Read Router", err.Error())
		return
	}
	held := map[int64]client.RouterNetwork{}
	for _, n := range current.Networks {
		held[n.UserNetID] = n
	}

	fail := func(summary string, err error) {
		if current != nil {
			plan.ID = state.ID
			r.applyServerState(&plan, current, wanted, &resp.Diagnostics)
			resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
		}
		resp.Diagnostics.AddError(summary, routerCreateHint(err, plan.Name.ValueString()))
	}

	var wantIP *int64
	if !plan.PublicIPID.IsNull() && !plan.PublicIPID.IsUnknown() {
		pid := plan.PublicIPID.ValueInt64()
		wantIP = &pid
	}
	// The panel attaches a public IP only to a router without one (937), and detaches one only
	// while no network has outbound internet (938): a changed or removed IP is detached first, with
	// outbound internet off on every network, and the new one attached after.
	ipLeaves := current.PublicIPID != nil && (wantIP == nil || *wantIP != *current.PublicIPID)

	// 1. Outbound internet off where it goes, or everywhere when the public IP leaves.
	offTarget := wanted
	if ipLeaves {
		offTarget = map[int64]routerNetworkModel{}
	}
	current, err = r.setOutbound(ctx, current, offTarget, opts, false, true)
	if err != nil {
		fail("Unable to Turn Off Outbound Internet", err)
		return
	}

	// 2. The name, the networks and the public IP's detach (or a first attach) in one PATCH. An
	// address given for a network the router already holds re-addresses it. A network whose
	// address is no longer configured goes back to the gateway address: the panel re-addresses
	// only to an address it is given, so such a network is detached here and attached again below.
	change := client.UpdateRouterRequest{Region: region, ProjectTag: projectTag, Name: plan.Name.ValueString()}
	var reset []client.RouterNetworkSpec
	for _, nid := range sortedIDs(wanted) {
		w := wanted[nid]
		h, ok := held[nid]
		switch {
		case !ok:
			change.AddNetworks = append(change.AddNetworks, routerSpec(w))
		case !w.IP.IsNull() && !w.IP.IsUnknown() && w.IP.ValueString() != h.RouterIP:
			change.AddNetworks = append(change.AddNetworks, routerSpec(w))
		case w.IP.IsNull() && !h.IsSubnetGateway:
			change.RemoveNetworks = append(change.RemoveNetworks, nid)
			reset = append(reset, routerSpec(w))
		}
	}
	for nid := range held {
		if _, ok := wanted[nid]; !ok {
			change.RemoveNetworks = append(change.RemoveNetworks, nid)
		}
	}
	sort.Slice(change.RemoveNetworks, func(i, j int) bool { return change.RemoveNetworks[i] < change.RemoveNetworks[j] })
	switch {
	case ipLeaves:
		remove := true
		change.RemovePublicIP = &remove
	case wantIP != nil && current.PublicIPID == nil:
		change.PublicIPID = wantIP
	}
	next, err := r.client.UpdateRouter(ctx, id, change, opts)
	if err != nil {
		fail("Unable to Update Router", err)
		return
	}
	current = next

	// 3. The new public IP and the networks back on their gateway address.
	if (ipLeaves && wantIP != nil) || len(reset) > 0 {
		second := client.UpdateRouterRequest{Region: region, ProjectTag: projectTag, Name: plan.Name.ValueString(), AddNetworks: reset}
		if ipLeaves {
			second.PublicIPID = wantIP
		}
		next, err = r.client.UpdateRouter(ctx, id, second, opts)
		if err != nil {
			fail("Unable to Update Router", err)
			return
		}
		current = next
	}

	// 4. Outbound internet on, now that the networks and the public IP are in place.
	current, err = r.setOutbound(ctx, current, wanted, opts, true, false)
	if err != nil {
		fail("Unable to Set Outbound Internet", err)
		return
	}
	plan.ID = state.ID
	r.applyServerState(&plan, current, wanted, &resp.Diagnostics)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *RouterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data RouterResourceModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}
	timeout, diags := data.Timeouts.Delete(ctx, routerDefaultDeleteTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	region, projectTag := r.scope(&data)
	err := r.client.DeleteRouter(ctx, data.ID.ValueInt64(), data.DeletePublicIPOnDestroy.ValueBool(), &client.RequestOpts{Region: region, ProjectTag: projectTag})
	if err != nil && !client.IsNotFound(err) {
		resp.Diagnostics.AddError("Unable to Delete Router", err.Error()+
			" A router whose network has a Kubernetes cluster cannot be deleted while the cluster exists.")
	}
}

func (r *RouterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := strconv.ParseInt(req.ID, 10, 64)
	if err != nil {
		resp.Diagnostics.AddError("Invalid Import ID", fmt.Sprintf("Expected a numeric router ID, got %q.", req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
}
