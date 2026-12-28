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
	_ datasource.DataSource              = &SecurityGroupsDataSource{}
	_ datasource.DataSourceWithConfigure = &SecurityGroupsDataSource{}
)

type SecurityGroupsDataSource struct {
	client *client.Client
}

type SecurityGroupsDataSourceModel struct {
	Region         types.String         `tfsdk:"region"`
	ProjectTag     types.String         `tfsdk:"project_tag"`
	SecurityGroups []SecurityGroupModel `tfsdk:"security_groups"`
}

type SecurityGroupModel struct {
	ID              types.Int64  `tfsdk:"id"`
	Name            types.String `tfsdk:"name"`
	OwnerProjectTag types.String `tfsdk:"owner_project_tag"`
}

func NewSecurityGroupsDataSource() datasource.DataSource {
	return &SecurityGroupsDataSource{}
}

func (d *SecurityGroupsDataSource) Metadata(ctx context.Context, req datasource.MetadataRequest, resp *datasource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_security_groups"
}

func (d *SecurityGroupsDataSource) Schema(ctx context.Context, req datasource.SchemaRequest, resp *datasource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "List the ProData security groups of a project and those shown to it.",

		Attributes: map[string]schema.Attribute{
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID override. If not specified, uses the provider's default region.",
				Optional:            true,
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project Tag override. If not specified, uses the provider's default project tag.",
				Optional:            true,
			},
			"security_groups": schema.ListNestedAttribute{
				MarkdownDescription: "List of available security groups.",
				Computed:            true,
				NestedObject: schema.NestedAttributeObject{
					Attributes: map[string]schema.Attribute{
						"id": schema.Int64Attribute{
							MarkdownDescription: "The unique identifier of the security group.",
							Computed:            true,
						},
						"name": schema.StringAttribute{
							MarkdownDescription: "The name of the security group.",
							Computed:            true,
						},
						"owner_project_tag": schema.StringAttribute{
							MarkdownDescription: "The tag of the project the security group belongs to. It differs from " +
								"the listed project for a group that another project shows to it. Null if the panel does not report it.",
							Computed: true,
						},
					},
				},
			},
		},
	}
}

func (d *SecurityGroupsDataSource) Configure(ctx context.Context, req datasource.ConfigureRequest, resp *datasource.ConfigureResponse) {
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

func (d *SecurityGroupsDataSource) Read(ctx context.Context, req datasource.ReadRequest, resp *datasource.ReadResponse) {
	var data SecurityGroupsDataSourceModel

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

	tflog.Debug(ctx, "Listing security groups", map[string]any{
		"region":      opts.Region,
		"project_tag": opts.ProjectTag,
	})

	groups, err := d.client.GetSecurityGroups(ctx, opts)
	if err != nil {
		resp.Diagnostics.AddError("Unable to List Security Groups", err.Error())
		return
	}

	data.SecurityGroups = make([]SecurityGroupModel, len(groups))
	for i, group := range groups {
		data.SecurityGroups[i] = SecurityGroupModel{
			ID:              types.Int64Value(group.ID),
			Name:            types.StringValue(group.Name),
			OwnerProjectTag: tfutil.StringOrNull(group.ProjectTag),
		}
	}

	tflog.Debug(ctx, "Successfully listed security groups", map[string]any{
		"count": len(groups),
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}
