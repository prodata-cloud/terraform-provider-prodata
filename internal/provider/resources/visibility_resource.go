package resources

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strconv"
	"strings"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
	"github.com/hashicorp/terraform-plugin-framework-validators/setvalidator"
	"github.com/hashicorp/terraform-plugin-framework-validators/stringvalidator"
	"github.com/hashicorp/terraform-plugin-framework/attr"
	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/path"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/booldefault"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/int64planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/planmodifier"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema/stringplanmodifier"
	"github.com/hashicorp/terraform-plugin-framework/schema/validator"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

var (
	_ resource.Resource                   = &VisibilityResource{}
	_ resource.ResourceWithConfigure      = &VisibilityResource{}
	_ resource.ResourceWithImportState    = &VisibilityResource{}
	_ resource.ResourceWithModifyPlan     = &VisibilityResource{}
	_ resource.ResourceWithValidateConfig = &VisibilityResource{}
)

// VisibilityResource manages which projects see one object. The kinds of objects differ only in the
// fields set by their constructors.
type VisibilityResource struct {
	c    *client.Client
	kind client.VisibilityKind

	typeName, idName, idDescription, description string
}

func NewLocalNetworkVisibilityResource() resource.Resource {
	return &VisibilityResource{
		kind:          client.VisibilityLocalNetworks,
		typeName:      "_local_network_visibility",
		idName:        "local_network_id",
		idDescription: "Local network ID.",
		description: "Manages which projects see a local network. Destroy leaves the network visible to its owner " +
			"project only and does not delete it.",
	}
}

func NewSecurityGroupVisibilityResource() resource.Resource {
	return &VisibilityResource{
		kind:          client.VisibilitySecurityGroups,
		typeName:      "_security_group_visibility",
		idName:        "security_group_id",
		idDescription: "Security group ID.",
		description: "Manages which projects see a security group. Destroy leaves the group visible to its owner " +
			"project only and does not delete it.",
	}
}

func NewCustomImageVisibilityResource() resource.Resource {
	return &VisibilityResource{
		kind:          client.VisibilityCustomImages,
		typeName:      "_custom_image_visibility",
		idName:        "image_id",
		idDescription: "ID of a custom image (`is_custom = true`), not of an OS template.",
		description: "Manages which projects see a custom image. Destroy leaves the image visible to its owner " +
			"project only and does not delete it.",
	}
}

func NewVmTemplateVisibilityResource() resource.Resource {
	return &VisibilityResource{
		kind:          client.VisibilityVmTemplates,
		typeName:      "_vm_template_visibility",
		idName:        "vm_template_id",
		idDescription: "ID of a template made from a VM, not the `image_id` of a `prodata_vm`.",
		description: "Manages which projects see a template made from a VM. Destroy leaves the template visible to its " +
			"owner project only and does not delete it.",
	}
}

func (r *VisibilityResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + r.typeName
}

func (r *VisibilityResource) Schema(_ context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: r.description,
		Attributes: map[string]schema.Attribute{
			r.idName: schema.Int64Attribute{Required: true, MarkdownDescription: r.idDescription,
				Validators:    []validator.Int64{int64validator.AtLeast(1)},
				PlanModifiers: []planmodifier.Int64{int64planmodifier.RequiresReplace()}},
			"project_tags": schema.SetAttribute{ElementType: types.StringType, Optional: true,
				MarkdownDescription: "Tags of the projects that see the object. The owner project always sees it, listed " +
					"or not; `[]` leaves it to the owner alone. The number at the end of a tag identifies the project.",
				Validators: []validator.Set{setvalidator.NoNullValues(), setvalidator.ValueStringsAre(stringvalidator.LengthAtLeast(1))}},
			"all_projects": schema.BoolAttribute{Optional: true, Computed: true, Default: booldefault.StaticBool(false),
				MarkdownDescription: "Show the object to all projects, including those created later. Do not set " +
					"`project_tags` together with `true`. Defaults to `false`."},
			"project_tag": schema.StringAttribute{Optional: true, Computed: true,
				MarkdownDescription: "Owner project of the object. Defaults to the provider project; changing it updates the resource in place.",
				Validators:          []validator.String{stringvalidator.LengthAtLeast(1)},
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
		},
	}
}

func (r *VisibilityResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	var ok bool
	r.c, ok = req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Provider Data", fmt.Sprintf("Expected *client.Client, got %T.", req.ProviderData))
	}
}

// visibilityModel is read and written by attribute: the name of the ID differs between the kinds.
type visibilityModel struct {
	id          types.Int64
	projectTags types.Set
	allProjects types.Bool
	projectTag  types.String
}

type attributeGetter interface {
	GetAttribute(context.Context, path.Path, any) diag.Diagnostics
}

func (r *VisibilityResource) model(ctx context.Context, from attributeGetter) (visibilityModel, diag.Diagnostics) {
	var m visibilityModel
	var diags diag.Diagnostics
	diags.Append(from.GetAttribute(ctx, path.Root(r.idName), &m.id)...)
	diags.Append(from.GetAttribute(ctx, path.Root("project_tags"), &m.projectTags)...)
	diags.Append(from.GetAttribute(ctx, path.Root("all_projects"), &m.allProjects)...)
	diags.Append(from.GetAttribute(ctx, path.Root("project_tag"), &m.projectTag)...)
	return m, diags
}

func (r *VisibilityResource) store(ctx context.Context, state *tfsdk.State, m visibilityModel) diag.Diagnostics {
	var diags diag.Diagnostics
	diags.Append(state.SetAttribute(ctx, path.Root(r.idName), m.id)...)
	diags.Append(state.SetAttribute(ctx, path.Root("project_tags"), m.projectTags)...)
	diags.Append(state.SetAttribute(ctx, path.Root("all_projects"), m.allProjects)...)
	diags.Append(state.SetAttribute(ctx, path.Root("project_tag"), m.projectTag)...)
	return diags
}

func (m *visibilityModel) scope(c *client.Client) *client.RequestOpts {
	if m.projectTag.ValueString() == "" {
		m.projectTag = types.StringValue(c.ProjectTag)
	}
	return &client.RequestOpts{ProjectTag: m.projectTag.ValueString(), Lang: "en"}
}

func (r *VisibilityResource) get(ctx context.Context, id int64, opts *client.RequestOpts) (*client.Visibility, error) {
	return client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.Visibility, error) {
		return r.c.GetVisibility(ctx, r.kind, id, opts)
	})
}

func (r *VisibilityResource) replace(ctx context.Context, id int64, body client.VisibilityRequest, opts *client.RequestOpts) (*client.Visibility, error) {
	return client.RetryOnBusy(ctx, client.RetryTimeoutShort, func() (*client.Visibility, error) {
		return r.c.ReplaceVisibility(ctx, r.kind, id, body, opts)
	})
}

// checkVisibilityMode refuses a list together with all_projects = true, and neither of them. An
// unknown value is left for the apply, which checks again.
func checkVisibilityMode(allProjects types.Bool, projectTags types.Set) diag.Diagnostics {
	var diags diag.Diagnostics
	switch {
	case allProjects.IsUnknown():
	case allProjects.ValueBool() && !projectTags.IsNull() && !projectTags.IsUnknown():
		diags.AddAttributeError(path.Root("project_tags"), "Conflicting Visibility",
			"all_projects = true shows the object to every project: remove project_tags, or remove all_projects.")
	case !allProjects.ValueBool() && projectTags.IsNull():
		diags.AddError("Missing Visibility",
			"Set project_tags or all_projects = true. Use project_tags = [] to leave the object to its owner project only.")
	}
	return diags
}

func (r *VisibilityResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var allProjects types.Bool
	var projectTags types.Set
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("all_projects"), &allProjects)...)
	resp.Diagnostics.Append(req.Config.GetAttribute(ctx, path.Root("project_tags"), &projectTags)...)
	if resp.Diagnostics.HasError() {
		return
	}
	resp.Diagnostics.Append(checkVisibilityMode(allProjects, projectTags)...)
}

// tagStrings is the tags of the set, sorted.
func tagStrings(set types.Set) []string {
	var tags []string
	for _, element := range set.Elements() {
		if tag, ok := element.(types.String); ok {
			tags = append(tags, tag.ValueString())
		}
	}
	slices.Sort(tags)
	return tags
}

// visibleProjects is the numbers of the projects that see the object.
func visibleProjects(v *client.Visibility) map[int64]bool {
	visible := map[int64]bool{}
	for _, project := range v.Projects {
		if project.IsVisible {
			visible[project.ID] = true
		}
	}
	return visible
}

// listedTags is project_tags for what the panel shows. A tag of prior stays as it is written while its
// project sees the object, and the tag of the owner always stays; the other projects that see the
// object are added by their current tags.
func listedTags(prior []string, v *client.Visibility) []string {
	visible := visibleProjects(v)
	tags := []string{}
	listed := map[int64]bool{}
	for _, tag := range prior {
		if number, ok := client.ProjectNumber(tag); ok && (visible[number] || number == v.ProjectID) {
			tags = append(tags, tag)
			listed[number] = true
		}
	}
	for _, project := range v.Projects {
		if project.IsVisible && project.ID != v.ProjectID && !listed[project.ID] {
			tags = append(tags, project.ProjectTag)
		}
	}
	return tags
}

// resolveTags finds the projects of the tags among those of the panel's answer. sent is their current
// tags after that of the owner, and missing is the tags of no project of the answer.
func resolveTags(tags []string, v *client.Visibility) (sent []string, numbers map[int64]bool, missing []string) {
	current := map[int64]string{}
	for _, project := range v.Projects {
		current[project.ID] = project.ProjectTag
	}
	sent = []string{v.ProjectTag}
	numbers = map[int64]bool{}
	for _, tag := range tags {
		number, ok := client.ProjectNumber(tag)
		switch {
		case ok && number == v.ProjectID:
		case !ok || current[number] == "":
			missing = append(missing, tag)
		case !numbers[number]:
			sent = append(sent, current[number])
			numbers[number] = true
		}
	}
	return sent, numbers, missing
}

// visibilityMatches says whether the answer is what was asked for: all projects, or the owner and the
// projects of numbers and no other.
func visibilityMatches(v *client.Visibility, allProjects bool, numbers map[int64]bool) bool {
	if v.AllProjects != allProjects {
		return false
	}
	if allProjects {
		return true
	}
	want := map[int64]bool{v.ProjectID: true}
	maps.Copy(want, numbers)
	return maps.Equal(want, visibleProjects(v))
}

func quotedTags(tags []string) string {
	quoted := make([]string, len(tags))
	for i, tag := range tags {
		quoted[i] = strconv.Quote(tag)
	}
	return strings.Join(quoted, ", ")
}

// visibilityErrorDetail explains a refusal of the panel. listed is the tags of a replacement by a
// list: the panel does not say which project it did not find.
func visibilityErrorDetail(err error, projectTag string, listed []string) string {
	// The codes of the panel come first: it may answer any of them with HTTP 404 or 405.
	switch {
	case client.IsAPIError(err, 645) && len(listed) > 0:
		return fmt.Sprintf("%s\n\nA project was not found among the projects of the API key user: project_tag %q or one of "+
			"project_tags %s.", err, projectTag, quotedTags(listed))
	case client.IsAPIError(err, 645):
		return fmt.Sprintf("%s\n\nThe project of project_tag %q was not found among the projects of the API key user.", err, projectTag)
	case client.IsAPIError(err, 714):
		return fmt.Sprintf("%s\n\nproject_tag %q has to be the owner project of the object, and the API key and its user "+
			"need the PROJECT_MANAGEMENT permission in it.", err, projectTag)
	case client.IsAPIError(err, 627):
		return err.Error() + "\n\nA panel that does not support managing visibility through API v2 may answer like this too."
	case client.IsVisibilityUnsupported(err):
		return "The panel does not support managing visibility through API v2.\n\n" + err.Error()
	}
	return err.Error()
}

// checkVisibilityAnswer refuses a successful answer that does not describe an object.
func checkVisibilityAnswer(v *client.Visibility) diag.Diagnostics {
	var diags diag.Diagnostics
	if v.ProjectID <= 0 {
		diags.AddError("Invalid Visibility Response", "The API returned no owner project; state was preserved.")
	}
	return diags
}

// checkReplaced refuses the answer of a replacement that does not show what was asked for.
func checkReplaced(v *client.Visibility, allProjects bool, numbers map[int64]bool) diag.Diagnostics {
	diags := checkVisibilityAnswer(v)
	if !diags.HasError() && !visibilityMatches(v, allProjects, numbers) {
		diags.AddError("Visibility Changed Concurrently",
			"The panel shows another visibility than the one just set: someone changed it at the same time. Apply again.")
	}
	return diags
}

// apply replaces the visibility with that of the plan and stores the plan once the panel shows it.
func (r *VisibilityResource) apply(ctx context.Context, plan tfsdk.Plan, state *tfsdk.State) diag.Diagnostics {
	const summary = "Unable to Set Visibility"
	m, diags := r.model(ctx, plan)
	if diags.HasError() {
		return diags
	}
	diags.Append(checkVisibilityMode(m.allProjects, m.projectTags)...)
	if diags.HasError() {
		return diags
	}
	opts := m.scope(r.c)
	// Held until the object is marked: a destroy of another instance waits and then sees the mark.
	defer r.c.LockVisibility(r.kind, m.id.ValueInt64())()
	current, err := r.get(ctx, m.id.ValueInt64(), opts)
	if err != nil {
		diags.AddError(summary, visibilityErrorDetail(err, m.projectTag.ValueString(), nil))
		return diags
	}
	diags.Append(checkVisibilityAnswer(current)...)
	if diags.HasError() {
		return diags
	}

	body := client.VisibilityRequest{AllProjects: m.allProjects.ValueBool()}
	var listed []string
	var numbers map[int64]bool
	if !body.AllProjects {
		listed = tagStrings(m.projectTags)
		var missing []string
		body.ProjectTags, numbers, missing = resolveTags(listed, current)
		if len(missing) > 0 {
			diags.AddAttributeError(path.Root("project_tags"), summary, fmt.Sprintf(
				"No project of the API key user was found for %s; nothing was changed.", quotedTags(missing)))
			return diags
		}
	}

	replaced, err := r.replace(ctx, m.id.ValueInt64(), body, opts)
	if err != nil {
		diags.AddError(summary, visibilityErrorDetail(err, m.projectTag.ValueString(), listed))
		return diags
	}
	diags.Append(checkReplaced(replaced, body.AllProjects, numbers)...)
	if diags.HasError() {
		return diags
	}
	diags.Append(r.store(ctx, state, m)...)
	if !diags.HasError() {
		r.c.MarkVisibilitySet(r.kind, m.id.ValueInt64())
	}
	return diags
}

func (r *VisibilityResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	resp.Diagnostics.Append(r.apply(ctx, req.Plan, &resp.State)...)
}

func (r *VisibilityResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	resp.Diagnostics.Append(r.apply(ctx, req.Plan, &resp.State)...)
}

// Read keeps the resource unless the panel says that the object does not exist. In the mode of all
// projects the list of the answer is not compared: the panel does not always reach every project.
func (r *VisibilityResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	m, diags := r.model(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts := m.scope(r.c)
	current, err := r.get(ctx, m.id.ValueInt64(), opts)
	if err != nil {
		if client.IsVisibilityNotFound(err) {
			resp.State.RemoveResource(ctx)
			return
		}
		resp.Diagnostics.AddError("Unable to Read Visibility", visibilityErrorDetail(err, m.projectTag.ValueString(), nil))
		return
	}
	resp.Diagnostics.Append(checkVisibilityAnswer(current)...)
	if resp.Diagnostics.HasError() {
		return
	}
	m.allProjects = types.BoolValue(current.AllProjects)
	if current.AllProjects {
		m.projectTags = types.SetNull(types.StringType)
	} else {
		m.projectTags, diags = types.SetValueFrom(ctx, types.StringType, listedTags(tagStrings(m.projectTags), current))
		resp.Diagnostics.Append(diags...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	resp.Diagnostics.Append(r.store(ctx, &resp.State, m)...)
}

// sameProjects says whether two lists name the same projects, leaving out the owner.
func sameProjects(a, b []string, owner int64) bool {
	numbers := func(tags []string) (map[int64]bool, bool) {
		out := map[int64]bool{}
		for _, tag := range tags {
			number, ok := client.ProjectNumber(tag)
			if !ok {
				return nil, false
			}
			if number != owner {
				out[number] = true
			}
		}
		return out, true
	}
	inA, okA := numbers(a)
	inB, okB := numbers(b)
	return okA && okB && maps.Equal(inA, inB)
}

// keepWritten is the values of the state that the plan writes in another way: a project is the number
// of its tag, and the owner sees the object whether it is listed or not.
func keepWritten(plan, state visibilityModel) visibilityModel {
	owner, hasOwner := client.ProjectNumber(state.projectTag.ValueString())
	if number, ok := client.ProjectNumber(plan.projectTag.ValueString()); ok && hasOwner && number == owner {
		plan.projectTag = state.projectTag
	}
	// A list with unknown elements stays as it is written: its projects are not known yet.
	if plan.projectTags.IsUnknown() || slices.ContainsFunc(plan.projectTags.Elements(), attr.Value.IsUnknown) {
		return plan
	}
	// A list with an unknown all_projects can only be a list: true is refused together with one.
	listMode := func(m visibilityModel) bool {
		return !m.allProjects.ValueBool() && !m.projectTags.IsNull()
	}
	if listMode(plan) && listMode(state) && sameProjects(tagStrings(plan.projectTags), tagStrings(state.projectTags), owner) {
		plan.projectTags = state.projectTags
	}
	return plan
}

func (r *VisibilityResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// A destroy has no plan, and a create has no state.
	if req.Plan.Raw.IsNull() || req.State.Raw.IsNull() {
		return
	}
	plan, diags := r.model(ctx, req.Plan)
	resp.Diagnostics.Append(diags...)
	state, diags := r.model(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	kept := keepWritten(plan, state)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("project_tags"), kept.projectTags)...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("project_tag"), kept.projectTag)...)
}

// Delete leaves the object to its owner project: there is no visibility to remove. It leaves the
// panel alone when another instance has set the visibility of the object in this run, such as the one
// that replaces this: leaving the object to its owner would undo that.
func (r *VisibilityResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	m, diags := r.model(ctx, req.State)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	opts := m.scope(r.c)
	defer r.c.LockVisibility(r.kind, m.id.ValueInt64())()
	if r.c.VisibilitySet(r.kind, m.id.ValueInt64()) {
		return
	}
	replaced, err := r.replace(ctx, m.id.ValueInt64(),
		client.VisibilityRequest{ProjectTags: []string{m.projectTag.ValueString()}}, opts)
	if err != nil {
		if !client.IsVisibilityNotFound(err) {
			resp.Diagnostics.AddError("Unable to Remove Visibility", visibilityErrorDetail(err, m.projectTag.ValueString(), nil))
		}
		return
	}
	resp.Diagnostics.Append(checkReplaced(replaced, false, nil)...)
}

func (r *VisibilityResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, err := strconv.ParseInt(req.ID, 10, 64)
	if err != nil || id <= 0 {
		resp.Diagnostics.AddError("Invalid Import ID", fmt.Sprintf("Expected the %s, a positive integer, got %q.", r.idName, req.ID))
		return
	}
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root(r.idName), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_tag"), r.c.ProjectTag)...)
}
