package resources

import (
	"context"
	"fmt"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/objectplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-framework/types/basetypes"
	"github.com/hashicorp/terraform-plugin-log/tflog"

	"terraform-provider-prodata/internal/client"
)

// k8sGatewaySelectionModel is gateway_selection: the VM or router a cluster's nodes route through.
type k8sGatewaySelectionModel struct {
	Type            types.String `tfsdk:"type"`
	ID              types.Int64  `tfsdk:"id"`
	InterfaceID     types.Int64  `tfsdk:"interface_id"`
	ExpectedAddress types.String `tfsdk:"expected_address"`
}

func k8sGatewaySelectionAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{"type": types.StringType, "id": types.Int64Type, "interface_id": types.Int64Type, "expected_address": types.StringType}
}

func k8sSelectedGatewayAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{"network_id": types.Int64Type, "type": types.StringType, "id": types.Int64Type,
		"interface_id": types.Int64Type, "address": types.StringType, "name": types.StringType}
}

// k8sGatewayAttributes are the cluster's gateway and public IP settings.
func k8sGatewayAttributes() map[string]schema.Attribute {
	return map[string]schema.Attribute{
		"gateway_selection": schema.SingleNestedAttribute{
			MarkdownDescription: "The VM or router the nodes route through, as `prodata_gateway_candidates` lists it for " +
				"`network_id`. Newer panels only, and only for a Kubernetes version the region offers with it (checked " +
				"before the order). The region and project must be the API key's current ones. Applied when the cluster " +
				"is created, and on a `kubernetes_version` change made together with a change of this block; a change " +
				"without a version change is refused. Omitted, the panel picks the network's router.",
			Optional: true,
			Attributes: map[string]schema.Attribute{
				"type": schema.StringAttribute{
					MarkdownDescription: "`VM` or `ROUTER`.",
					Required:            true,
					Validators:          []validator.String{stringvalidator.OneOf(client.GatewayTypeVM, client.GatewayTypeRouter)},
				},
				"id": schema.Int64Attribute{
					MarkdownDescription: "ID of the VM or router.",
					Required:            true,
					Validators:          []validator.Int64{int64validator.AtLeast(1)},
				},
				"interface_id": schema.Int64Attribute{
					MarkdownDescription: "ID of its interface on the network.",
					Required:            true,
					Validators:          []validator.Int64{int64validator.AtLeast(1)},
				},
				"expected_address": schema.StringAttribute{
					MarkdownDescription: "The interface's address as listed; the panel refuses the order if it changed.",
					Required:            true,
					Validators:          []validator.String{IPv4Address()},
				},
			},
		},
		"selected_gateway_at_creation": schema.SingleNestedAttribute{
			MarkdownDescription: "The gateway the cluster was ordered with. Read for a cluster with `gateway_selection` " +
				"(set at creation, or added to the configuration of an imported cluster); null otherwise, and on a panel " +
				"that does not report it.",
			Computed:      true,
			PlanModifiers: []planmodifier.Object{objectplanmodifier.UseStateForUnknown()},
			Attributes: map[string]schema.Attribute{
				"network_id":   schema.Int64Attribute{Computed: true, MarkdownDescription: "The local network."},
				"type":         schema.StringAttribute{Computed: true, MarkdownDescription: "`VM` or `ROUTER`."},
				"id":           schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of the VM or router."},
				"interface_id": schema.Int64Attribute{Computed: true, MarkdownDescription: "ID of its interface."},
				"address":      schema.StringAttribute{Computed: true, MarkdownDescription: "The gateway address."},
				"name":         schema.StringAttribute{Computed: true, MarkdownDescription: "Name of the VM or router."},
			},
		},
		"reserved_ip_pool_id": schema.Int64Attribute{
			MarkdownDescription: "ID of a public IP kept from a deleted cluster or load balancer (`keep_public_ip_on_destroy`) " +
				"for this cluster's public endpoint. Requires `public_endpoint_enabled`. The panel does not report it, so " +
				"setting it on an imported cluster, or removing it, only records that; changing it to another IP forces a new resource.",
			Optional:   true,
			Validators: []validator.Int64{int64validator.AtLeast(1)},
			PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplaceIf(
				func(_ context.Context, req planmodifier.Int64Request, resp *int64planmodifier.RequiresReplaceIfFuncResponse) {
					resp.RequiresReplace = !req.StateValue.IsNull() && !req.PlanValue.IsNull()
				},
				"Changing a recorded value forces a new resource.",
				"Changing a recorded value forces a new resource.",
			)},
		},
		"keep_public_ip_on_destroy": schema.BoolAttribute{
			MarkdownDescription: "Keep the public IP when the cluster is destroyed, reserved for a later cluster or load " +
				"balancer (`reserved_ip_pool_id`). Default `false`: the IP is released, also one the cluster was given " +
				"through `reserved_ip_pool_id` (set it to `true` to keep that IP across a replacement). Without " +
				"`reserved_ip_pool_id`, `false` leaves a reservation made in the panel as it is. Changing it alone sends " +
				"nothing to the panel.",
			Optional: true,
			Computed: true,
			Default:  booldefault.StaticBool(false),
		},
	}
}

// k8sGatewaySelection is the configured gateway_selection, nil when it is not set (or not known).
func k8sGatewaySelection(ctx context.Context, v types.Object, diags *diag.Diagnostics) *client.ClusterGatewaySelection {
	if v.IsNull() || v.IsUnknown() {
		return nil
	}
	var m k8sGatewaySelectionModel
	diags.Append(v.As(ctx, &m, basetypes.ObjectAsOptions{})...)
	if diags.HasError() || m.Type.IsUnknown() || m.ID.IsUnknown() || m.InterfaceID.IsUnknown() || m.ExpectedAddress.IsUnknown() {
		return nil
	}
	return &client.ClusterGatewaySelection{Type: m.Type.ValueString(), ID: m.ID.ValueInt64(),
		InterfaceID: m.InterfaceID.ValueInt64(), ExpectedAddress: m.ExpectedAddress.ValueString()}
}

// requireSelectedGateway refuses an order with a gateway the panel cannot take for version: an
// older panel (no order capabilities), or a version whose image does not support it.
func (r *K8sClusterResource) requireSelectedGateway(ctx context.Context, version string, opts *client.RequestOpts, diags *diag.Diagnostics) {
	ok, err := r.c.SelectedGatewayOrderable(ctx, version, opts)
	switch {
	case err != nil && client.IsNotFound(err):
		diags.AddAttributeError(path.Root("gateway_selection"), "Gateway selection is not supported by the panel",
			"This panel cannot order a cluster with a selected gateway. Remove gateway_selection; the cluster then uses the network's router.")
	case err != nil:
		diags.AddAttributeError(path.Root("gateway_selection"), "Unable to check gateway selection",
			fmt.Sprintf("Could not read the panel's Kubernetes order capabilities: %s", err))
	case !ok:
		diags.AddAttributeError(path.Root("gateway_selection"), "Gateway selection is not available for this version",
			fmt.Sprintf("The region does not offer Kubernetes %s with a selected gateway. Choose another version or remove gateway_selection.", version))
	}
}

// refreshSelectedGateway reads the gateway the cluster was ordered with, for a cluster configured
// with gateway_selection or already known to have one. A panel without the
// endpoint, or a failed read, leaves what was known (null for a new cluster): it is information,
// not a reason to fail a refresh.
func (r *K8sClusterResource) refreshSelectedGateway(ctx context.Context, m *K8sClusterModel, opts *client.RequestOpts) {
	if m.SelectedGatewayAtCreation.IsUnknown() {
		m.SelectedGatewayAtCreation = types.ObjectNull(k8sSelectedGatewayAttrTypes())
	}
	if m.ID.IsNull() || m.ID.IsUnknown() || m.ID.ValueInt64() < 1 {
		return
	}
	if m.GatewaySelection.IsNull() && m.SelectedGatewayAtCreation.IsNull() {
		// Ordered without a selection, as far as this configuration knows: no call, which also
		// spares an older panel a request it does not serve.
		return
	}
	cfg, err := r.c.GetClusterNetworkConfiguration(ctx, m.ID.ValueInt64(), opts)
	if err != nil {
		tflog.Debug(ctx, "Cluster network configuration not read", map[string]any{"error": err.Error()})
		return
	}
	m.SelectedGatewayAtCreation = selectedGatewayObject(cfg.SelectedGatewayAtCreation)
}

func selectedGatewayObject(g *client.SelectedGateway) types.Object {
	if g == nil {
		return types.ObjectNull(k8sSelectedGatewayAttrTypes())
	}
	return types.ObjectValueMust(k8sSelectedGatewayAttrTypes(), map[string]attr.Value{
		"network_id": types.Int64Value(g.NetworkID), "type": types.StringValue(g.Type), "id": types.Int64Value(g.ID),
		"interface_id": types.Int64Value(g.InterfaceID), "address": types.StringValue(g.Address), "name": nullIfEmpty(g.Name),
	})
}

func nullIfEmpty(s string) types.String {
	if s == "" {
		return types.StringNull()
	}
	return types.StringValue(s)
}

// sameGateway reports whether a gateway_selection names the gateway the cluster was ordered with.
func sameGateway(sel *client.ClusterGatewaySelection, g *client.SelectedGateway) bool {
	return sel != nil && g != nil && sel.Type == g.Type && sel.ID == g.ID && sel.InterfaceID == g.InterfaceID && sel.ExpectedAddress == g.Address
}

// planGatewayChange refuses a gateway_selection change that would only be recorded: the nodes move
// to another gateway only with a version upgrade, and a selection recorded without one would never
// be sent (an upgrade sends a selection only when it changes). Adding the selection a cluster was
// ordered with, as after an import, is only recorded; removing one changes nothing on the cluster.
func (r *K8sClusterResource) planGatewayChange(ctx context.Context, plan, state K8sClusterModel, versionChanged bool, diags *diag.Diagnostics) {
	if versionChanged || plan.GatewaySelection.IsNull() || plan.GatewaySelection.IsUnknown() || plan.GatewaySelection.Equal(state.GatewaySelection) {
		return
	}
	sel := k8sGatewaySelection(ctx, plan.GatewaySelection, diags)
	if sel == nil {
		return
	}
	if state.GatewaySelection.IsNull() && !state.ID.IsNull() && state.ID.ValueInt64() > 0 {
		opts := r.optsFromState(state.Region, state.ProjectTag)
		if cfg, err := r.c.GetClusterNetworkConfiguration(ctx, state.ID.ValueInt64(), opts); err == nil && sameGateway(sel, cfg.SelectedGatewayAtCreation) {
			return
		}
	}
	diags.AddAttributeError(path.Root("gateway_selection"), "The gateway changes only with a version upgrade",
		"A cluster's nodes move to another gateway only when kubernetes_version changes in the same apply. Change "+
			"kubernetes_version together with gateway_selection, or keep gateway_selection as it was.")
}
