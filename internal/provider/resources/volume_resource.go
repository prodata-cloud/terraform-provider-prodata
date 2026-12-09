package resources

import (
	"context"
	"fmt"
	"strconv"
	"strings"
	"time"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                = &VolumeResource{}
	_ resource.ResourceWithConfigure   = &VolumeResource{}
	_ resource.ResourceWithImportState = &VolumeResource{}
)

type VolumeResource struct {
	client *client.Client
}

type VolumeResourceModel struct {
	ID         types.Int64  `tfsdk:"id"`
	Region     types.String `tfsdk:"region"`
	ProjectTag types.String `tfsdk:"project_tag"`
	Name       types.String `tfsdk:"name"`
	Type       types.String `tfsdk:"type"`
	Size       types.Int64  `tfsdk:"size"`
}

func NewVolumeResource() resource.Resource {
	return &VolumeResource{}
}

func (r *VolumeResource) Metadata(ctx context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_volume"
}

func (r *VolumeResource) Schema(ctx context.Context, req resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a ProData volume.",

		Attributes: map[string]schema.Attribute{
			"id": schema.Int64Attribute{
				MarkdownDescription: "The unique identifier of the volume.",
				Computed:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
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
				MarkdownDescription: "Project tag where the volume will be created. If not specified, uses the provider's default project_tag.",
				Optional:            true,
				Computed:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "The name of the volume.",
				Required:            true,
			},
			"type": schema.StringAttribute{
				MarkdownDescription: "The type of the volume (HDD or SSD).",
				Required:            true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
			},
			"size": schema.Int64Attribute{
				MarkdownDescription: "The size of the volume in GB. Changing this forces a new resource.",
				Required:            true,
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.RequiresReplace(),
				},
			},
		},
	}
}

func (r *VolumeResource) Configure(ctx context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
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

func (r *VolumeResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var data VolumeResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	region := data.Region.ValueString()
	if region == "" {
		region = r.client.Region
	}
	projectTag := data.ProjectTag.ValueString()
	if projectTag == "" {
		projectTag = r.client.ProjectTag
	}

	createReq := client.CreateVolumeRequest{
		Region:     region,
		ProjectTag: projectTag,
		Name:       data.Name.ValueString(),
		Type:       data.Type.ValueString(),
		Size:       data.Size.ValueInt64(),
	}

	tflog.Debug(ctx, "Creating volume", map[string]any{
		"name":        createReq.Name,
		"region":      createReq.Region,
		"project_tag": createReq.ProjectTag,
		"type":        createReq.Type,
		"size":        createReq.Size,
	})

	// A 503 is retried only while it says nothing was reserved (no capacity, say). Newer panels
	// answer 366870 when the creation they accepted is still running: the name is reserved and
	// sending the request again could only be refused (614) and leave the first volume behind,
	// so the provider waits for that volume instead.
	stillRunning := false
	volume, err := client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.Volume, error) {
		v, err := r.client.CreateVolume(ctx, createReq)
		if client.IsAPIError(err, volumeCreationStillRunning) {
			stillRunning = true
			return nil, nil
		}
		return v, err
	})
	if err == nil && stillRunning {
		opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
		volume, err = awaitCreatedVolume(ctx, r.client, createReq, opts, volumeAwaitInterval, volumeAwaitTimeout)
	}
	if err != nil {
		detail := err.Error()
		if client.IsAPIError(err, 614) {
			detail = fmt.Sprintf("A volume named %q already exists in this region and project. Import it "+
				"(terraform import prodata_volume.<name> <id>) or choose a different name. (%s)", createReq.Name, err)
		}
		resp.Diagnostics.AddError("Unable to Create Volume", detail)
		return
	}

	data.ID = types.Int64Value(volume.ID)
	data.Region = types.StringValue(region)
	data.ProjectTag = types.StringValue(projectTag)
	data.Name = types.StringValue(volume.Name)
	data.Type = types.StringValue(volume.Type)
	data.Size = types.Int64Value(volume.Size)

	tflog.Debug(ctx, "Created volume", map[string]any{
		"id":   volume.ID,
		"name": volume.Name,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// volumeCreationStillRunning is the panel's answer to a create whose volume is reserved but
// not ready when the panel stops waiting; a background reconciler finishes it.
const volumeCreationStillRunning = 366870

var (
	volumeAwaitInterval = 10 * time.Second
	volumeAwaitTimeout  = 15 * time.Minute
)

// awaitCreatedVolume waits for the volume a still-running create reserved to show up in the
// volume list (it is listed once ready) and returns it. A listed volume of that name but another
// type or size is somebody else's, which is an error, not a match.
func awaitCreatedVolume(ctx context.Context, c *client.Client, want client.CreateVolumeRequest, opts *client.RequestOpts, interval, timeout time.Duration) (*client.Volume, error) {
	deadline := time.Now().Add(timeout)
	for {
		volumes, err := c.GetVolumes(ctx, opts)
		if err == nil {
			for i := range volumes {
				v := volumes[i]
				if v.Name != want.Name {
					continue
				}
				if !strings.EqualFold(v.Type, want.Type) || v.Size != want.Size {
					return nil, fmt.Errorf("the panel reported the creation of volume %q as still running, "+
						"and a volume of that name now exists with type %s and size %d instead of %s and %d; "+
						"check it in the console", want.Name, v.Type, v.Size, want.Type, want.Size)
				}
				return &v, nil
			}
		} else {
			tflog.Warn(ctx, "Listing volumes while waiting for a created volume failed", map[string]any{"error": err.Error()})
		}
		if !time.Now().Before(deadline) {
			return nil, fmt.Errorf("the panel accepted the creation of volume %q but it was not ready after %s; "+
				"it may still finish or be refused. Check it in the console, then import it "+
				"(terraform import) or run apply again", want.Name, timeout)
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(interval):
		}
	}
}

func (r *VolumeResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data VolumeResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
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

	volumeID := data.ID.ValueInt64()

	tflog.Debug(ctx, "Reading volume", map[string]any{
		"id":          volumeID,
		"region":      opts.Region,
		"project_tag": opts.ProjectTag,
	})

	volume, err := r.client.GetVolume(ctx, volumeID, opts)
	if err != nil {
		if client.IsNotFound(err) {
			tflog.Warn(ctx, "Volume not found, removing from state", map[string]any{"id": volumeID})
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Volume", err.Error())
		return
	}

	// The by-id GET /volumes/{id} endpoint keeps returning soft-deleted volumes
	// (success:true) after deletion, while the list endpoint drops them — so an
	// out-of-band deletion would otherwise never be detected as drift. Confirm the
	// volume is still live via the authoritative list. A transient list failure is
	// NOT treated as deletion (keep prior state; a later refresh reconciles).
	if volumes, lerr := r.client.GetVolumes(ctx, opts); lerr == nil {
		stillPresent := false
		for i := range volumes {
			if volumes[i].ID == volumeID {
				stillPresent = true
				break
			}
		}
		if !stillPresent {
			tflog.Warn(ctx, "Volume absent from list (deleted out-of-band), removing from state", map[string]any{"id": volumeID})
			resp.State.RemoveResource(ctx)
			return
		}
	}

	data.Name = types.StringValue(volume.Name)
	data.Type = types.StringValue(volume.Type)
	data.Size = types.Int64Value(volume.Size)

	tflog.Debug(ctx, "Read volume", map[string]any{
		"id":   volumeID,
		"name": volume.Name,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

func (r *VolumeResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var plan VolumeResourceModel
	var state VolumeResourceModel

	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	volumeID := state.ID.ValueInt64()

	updateReq := client.UpdateVolumeRequest{
		Name: plan.Name.ValueString(),
	}
	if !plan.Region.IsNull() && !plan.Region.IsUnknown() {
		updateReq.Region = plan.Region.ValueString()
	}
	if !plan.ProjectTag.IsNull() && !plan.ProjectTag.IsUnknown() {
		updateReq.ProjectTag = plan.ProjectTag.ValueString()
	}

	tflog.Debug(ctx, "Updating volume", map[string]any{
		"id":          volumeID,
		"name":        updateReq.Name,
		"region":      updateReq.Region,
		"project_tag": updateReq.ProjectTag,
	})

	volume, err := r.client.UpdateVolume(ctx, volumeID, updateReq)
	if err != nil {
		resp.Diagnostics.AddError("Unable to Update Volume", err.Error())
		return
	}

	plan.ID = state.ID
	plan.Name = types.StringValue(volume.Name)
	plan.Type = types.StringValue(volume.Type)
	plan.Size = types.Int64Value(volume.Size)

	tflog.Debug(ctx, "Updated volume", map[string]any{
		"id":   volumeID,
		"name": volume.Name,
	})

	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
}

func (r *VolumeResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data VolumeResourceModel

	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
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

	volumeID := data.ID.ValueInt64()

	tflog.Debug(ctx, "Deleting volume", map[string]any{
		"id":          volumeID,
		"region":      opts.Region,
		"project_tag": opts.ProjectTag,
	})

	err := r.client.DeleteVolume(ctx, volumeID, opts)
	if err != nil {
		if client.IsNotFound(err) {
			return
		}
		resp.Diagnostics.AddError("Unable to Delete Volume", err.Error())
		return
	}

	tflog.Debug(ctx, "Deleted volume", map[string]any{"id": volumeID})
}

func (r *VolumeResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := strconv.ParseInt(req.ID, 10, 64)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid Import ID",
			fmt.Sprintf("Expected integer volume ID, got: %s\n\n"+
				"Usage: terraform import prodata_volume.example <volume_id>\n"+
				"Example: terraform import prodata_volume.example 123", req.ID),
		)
		return
	}

	tflog.Info(ctx, "Importing volume", map[string]any{"id": id})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("region"), r.client.Region)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_tag"), r.client.ProjectTag)...)
}
