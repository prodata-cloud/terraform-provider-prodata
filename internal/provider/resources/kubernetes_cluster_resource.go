package resources

import (
	"context"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"terraform-provider-prodata/internal/client"
	"terraform-provider-prodata/internal/tfutil"

	"github.com/hashicorp/terraform-plugin-framework-timeouts/resource/timeouts"
	"github.com/hashicorp/terraform-plugin-framework-validators/int64validator"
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
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-log/tflog"
)

var (
	_ resource.Resource                   = &K8sClusterResource{}
	_ resource.ResourceWithConfigure      = &K8sClusterResource{}
	_ resource.ResourceWithModifyPlan     = &K8sClusterResource{}
	_ resource.ResourceWithImportState    = &K8sClusterResource{}
	_ resource.ResourceWithValidateConfig = &K8sClusterResource{}
)

// K8sClusterResource implements the prodata_kubernetes_cluster resource. The
// resource owns the cluster's control plane only; all worker node pools —
// including the first — are managed by the separate prodata_kubernetes_node_pool resource.
type K8sClusterResource struct {
	c            *client.Client
	creationPoll time.Duration
}

// K8sClusterModel mirrors the prodata_kubernetes_cluster schema.
type K8sClusterModel struct {
	ID                    types.Int64  `tfsdk:"id"`
	RequestUUID           types.String `tfsdk:"request_uuid"`
	Region                types.String `tfsdk:"region"`
	ProjectTag            types.String `tfsdk:"project_tag"`
	Name                  types.String `tfsdk:"name"`
	KubernetesVersion     types.String `tfsdk:"kubernetes_version"`
	HighAvailability      types.Bool   `tfsdk:"high_availability"`
	NetworkID             types.Int64  `tfsdk:"network_id"`
	PodCIDR               types.String `tfsdk:"pod_cidr"`
	NodeIPRange           types.String `tfsdk:"node_ip_range"`
	PublicKey             types.String `tfsdk:"public_key"`
	SSHAccessEnabled      types.Bool   `tfsdk:"ssh_access_enabled"`
	PublicEndpointEnabled types.Bool   `tfsdk:"public_endpoint_enabled"`
	MasterFlavorID        types.Int64  `tfsdk:"master_flavor_id"`
	ControlPlaneSize      types.String `tfsdk:"control_plane_size"`

	// ExcludeCredentialsFromState keeps kube_config and private_key_encoded out of state.
	ExcludeCredentialsFromState types.Bool `tfsdk:"exclude_credentials_from_state"`

	// Computed, server-owned.
	APIEndpoint       types.String   `tfsdk:"api_endpoint"`
	ClientVIP         types.String   `tfsdk:"client_vip"`
	KubeConfig        types.Object   `tfsdk:"kube_config"`
	SSHKeyEncoded     types.String   `tfsdk:"ssh_key_encoded"`
	PrivateKeyEncoded types.String   `tfsdk:"private_key_encoded"`
	Status            types.String   `tfsdk:"status"`
	Blocked           types.Bool     `tfsdk:"blocked"`
	NodePoolCount     types.Int64    `tfsdk:"node_pool_count"`
	WorkerNodeCount   types.Int64    `tfsdk:"worker_node_count"`
	MasterNodeCount   types.Int64    `tfsdk:"master_node_count"`
	IPAddressesCount  types.Int64    `tfsdk:"ip_addresses_count"`
	DateCreated       types.String   `tfsdk:"date_created"`
	Timeouts          timeouts.Value `tfsdk:"timeouts"`

	GatewaySelection          types.Object `tfsdk:"gateway_selection"`
	SelectedGatewayAtCreation types.Object `tfsdk:"selected_gateway_at_creation"`
	ReservedIPPoolID          types.Int64  `tfsdk:"reserved_ip_pool_id"`
	KeepPublicIPOnDestroy     types.Bool   `tfsdk:"keep_public_ip_on_destroy"`
}

// K8sKubeConfigModel is the structured kube_config block: the connection fields
// parsed from the cluster's kubeconfig so the kubernetes/helm providers can be
// wired directly. It is the typed source for the computed kube_config object (the
// model field itself is a types.Object so it can hold the unknown value Terraform
// plans for it before apply). The certificate fields are base64 as they appear in
// the kubeconfig (wrap in base64decode()).
type K8sKubeConfigModel struct {
	Host                 types.String `tfsdk:"host"`
	ClusterCACertificate types.String `tfsdk:"cluster_ca_certificate"`
	ClientCertificate    types.String `tfsdk:"client_certificate"`
	ClientKey            types.String `tfsdk:"client_key"`
	Token                types.String `tfsdk:"token"`
	RawConfig            types.String `tfsdk:"raw_config"`
}

// kubeConfigAttrTypes is the object type of the kube_config block, used to build
// the value and to set it unknown in ModifyPlan when a version/master change may
// rotate the credentials. It must stay in lockstep with K8sKubeConfigModel's tags
// and the schema (asserted by the schema-consistency tests).
func kubeConfigAttrTypes() map[string]attr.Type {
	return map[string]attr.Type{
		"host":                   types.StringType,
		"cluster_ca_certificate": types.StringType,
		"client_certificate":     types.StringType,
		"client_key":             types.StringType,
		"token":                  types.StringType,
		"raw_config":             types.StringType,
	}
}

// kubeConfigObject parses the base64 kubeconfig secret into the computed
// kube_config object, or a null object when the cluster has no kubeconfig yet
// (NEW/PROCESSING). A construction error can only mean a static drift between the
// struct and kubeConfigAttrTypes (guarded by a unit test), so it fails safe to null.
func kubeConfigObject(ctx context.Context, secret string) types.Object {
	kc := client.ParseKubeConfig(secret)
	if kc == nil {
		return types.ObjectNull(kubeConfigAttrTypes())
	}
	obj, diags := types.ObjectValueFrom(ctx, kubeConfigAttrTypes(), K8sKubeConfigModel{
		Host:                 tfutil.StringOrNull(kc.Host),
		ClusterCACertificate: tfutil.StringOrNull(kc.ClusterCACertificate),
		ClientCertificate:    tfutil.StringOrNull(kc.ClientCertificate),
		ClientKey:            tfutil.StringOrNull(kc.ClientKey),
		Token:                tfutil.StringOrNull(kc.Token),
		RawConfig:            tfutil.StringOrNull(kc.Raw),
	})
	if diags.HasError() {
		return types.ObjectNull(kubeConfigAttrTypes())
	}
	return obj
}

// credentialsExcluded reports whether exclude_credentials_from_state is on. Only an
// explicit true counts: null (not set) keeps the default of storing the credentials, and
// unknown (a value still being computed at plan time) is not yet a decision.
func credentialsExcluded(v types.Bool) bool {
	return !v.IsNull() && !v.IsUnknown() && v.ValueBool()
}

// clusterCredentials returns the two credential attributes as they belong in state — the
// parsed kube_config and the SSH private key — or nulls when the model excludes them.
// applyServerState is its only caller and every write of server data to state goes through
// applyServerState, so no path can put a credential into state around the flag.
func clusterCredentials(ctx context.Context, exclude types.Bool, cl *client.Cluster) (types.Object, types.String) {
	if credentialsExcluded(exclude) {
		return types.ObjectNull(kubeConfigAttrTypes()), types.StringNull()
	}
	return kubeConfigObject(ctx, cl.Kubeconfig), tfutil.StringOrNull(cl.PrivateKeyEncoded)
}

// planCredentialsExcluded makes the plan say what apply will do when
// exclude_credentials_from_state is on: kube_config and private_key_encoded end up null
// whatever else the plan changes, so they are planned as null instead of "known after
// apply". A known null also makes a configuration that reads them (a kubernetes provider
// fed from kube_config.host, say) fail at plan time, rather than half-way through an apply
// after the cluster has been built.
func planCredentialsExcluded(ctx context.Context, plan K8sClusterModel, resp *resource.ModifyPlanResponse) {
	if !credentialsExcluded(plan.ExcludeCredentialsFromState) {
		return
	}
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("kube_config"), types.ObjectNull(kubeConfigAttrTypes()))...)
	resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("private_key_encoded"), types.StringNull())...)
}

// withKubeconfig returns cl with its kubeconfig filled in when the panel no longer sends it on
// getCluster (newer panels serve it only from GET /getClusterKubeconfig, behind Kubernetes
// WRITE access). Nothing is asked while the credentials stay out of state. A refusal is only
// logged: the caller keeps what it had (see keepPriorCredentials) rather than fail a refresh
// over a credential that is merely not downloadable right now.
func (r *K8sClusterResource) withKubeconfig(ctx context.Context, cl *client.Cluster, exclude types.Bool, opts *client.RequestOpts) *client.Cluster {
	if credentialsExcluded(exclude) || cl.Kubeconfig != "" {
		return cl
	}
	out := *cl
	secret, err := r.c.ClusterKubeconfig(ctx, &out, opts)
	if err != nil {
		tflog.Warn(ctx, "The panel did not hand out the cluster's kubeconfig", map[string]any{
			"id": cl.ID, "reason": client.KuberErrorDetail(err),
		})
		return &out
	}
	out.Kubeconfig = secret
	return &out
}

// keepPriorCredentials puts back the credentials m held before for each one the panel did not
// return now. Newer panels return the SSH private key only in the create response and the
// kubeconfig only from a dedicated endpoint that can refuse (not ready yet, no write access),
// so an empty value there means "not handed out now", not "gone". Unknown or null priors
// (a plan, a first read after import) leave the attribute as applyServerState set it.
func keepPriorCredentials(m *K8sClusterModel, cl *client.Cluster, priorConfig types.Object, priorKey types.String) {
	if credentialsExcluded(m.ExcludeCredentialsFromState) {
		return
	}
	if cl.Kubeconfig == "" && !priorConfig.IsNull() && !priorConfig.IsUnknown() {
		m.KubeConfig = priorConfig
	}
	if cl.PrivateKeyEncoded == "" && !priorKey.IsNull() && !priorKey.IsUnknown() {
		m.PrivateKeyEncoded = priorKey
	}
}

// K8sAutoscalingModel is the optional autoscaling sub-block. Its mere presence
// means "autoscaling enabled"; absence means a fixed-size pool (node_count).
type K8sAutoscalingModel struct {
	MinNodes types.Int64 `tfsdk:"min_nodes"`
	MaxNodes types.Int64 `tfsdk:"max_nodes"`
}

// k8sPollInterval and k8sKubeconfigGrace are variables only so tests can shorten them.
var (
	k8sPollInterval = 30 * time.Second
	// k8sKubeconfigGrace bounds how long create polling waits for the lazily
	// fetched kubeconfig after the cluster is already SUCCESS, so a usable cluster
	// is not tainted by the full create timeout when the kubeconfig lags (G5).
	k8sKubeconfigGrace = 3 * time.Minute
)

const (
	k8sDefaultCreateTime = 90 * time.Minute
	k8sDefaultUpdateTime = 60 * time.Minute
	// k8sDefaultDeleteTime is deliberately long: teardown is async — after the delete
	// ack the backend finalizer runs in the background and its own timeout is 30-45m,
	// at which point the cluster goes FAIL (still reserving its name) rather than
	// DELETED. The provider must wait past that window to observe the real terminal
	// verdict instead of giving up while teardown is still legitimately in progress.
	k8sDefaultDeleteTime  = 45 * time.Minute
	k8sMaxConsecutiveErrs = 3 // ADR-K5: tolerate up to 3 consecutive transient errors

	k8sMinNameLen = 3
	k8sMaxNameLen = 24
)

// k8sVersionRegex is the plain x.y[.z] form (optional leading v) the panel checks steps on.
var k8sVersionRegex = regexp.MustCompile(`^v?(\d{1,9})\.(\d{1,9})(?:\.(\d{1,9}))?$`)

// k8sVersionStepAllowed mirrors the panel's rule for a version change: a newer (or the same)
// patch of the same minor version, or the next minor version. CAPI refuses skipping a minor
// version and kubeadm does not downgrade, so anything else would only fail after the panel had
// accepted it. A version outside the plain form is left to the panel.
func k8sVersionStepAllowed(from, to string) bool {
	f := k8sVersionRegex.FindStringSubmatch(strings.TrimSpace(from))
	t := k8sVersionRegex.FindStringSubmatch(strings.TrimSpace(to))
	if f == nil || t == nil {
		return true
	}
	num := func(m []string, i int) int {
		n, _ := strconv.Atoi(m[i])
		return n
	}
	if num(t, 1) != num(f, 1) {
		return false
	}
	if num(t, 2) == num(f, 2) {
		return num(t, 3) >= num(f, 3)
	}
	return num(t, 2) == num(f, 2)+1
}

// k8sNameRegex: lowercase letters, digits and hyphens; no leading/trailing
// hyphen. The backend silently lowercases names, so we require lowercase up front
// to keep state stable.
var k8sNameRegex = regexp.MustCompile(`^[a-z0-9](?:[a-z0-9-]*[a-z0-9])?$`)

// clusterLocks serializes mutating operations per cluster within this process
// (ADR-K7). The backend does not enforce its `blocked` flag, so concurrent
// applies in one run that touch the same cluster (e.g. cluster + node pool) are
// kept in order here. Cross-run/CI races are out of scope (deferred G8b).
var clusterLocks sync.Map // map[int64]*sync.Mutex

// lockCluster acquires the per-cluster mutex and returns the unlock function.
func lockCluster(id int64) func() {
	m, _ := clusterLocks.LoadOrStore(id, &sync.Mutex{})
	mu, ok := m.(*sync.Mutex)
	if !ok {
		// Unreachable: clusterLocks only ever stores *sync.Mutex.
		panic("clusterLocks held a non-*sync.Mutex value")
	}
	mu.Lock()
	return mu.Unlock
}

// ensureMutable verifies a cluster can be mutated (ADR-K7): it refuses to mutate
// a FAILed cluster and waits out an in-flight (blocked) operation until the
// cluster is unblocked or the context deadline hits. Returns an error suitable
// for a diagnostic.
func (r *K8sClusterResource) ensureMutable(ctx context.Context, id int64, opts *client.RequestOpts) error {
	for {
		cl, err := r.c.GetCluster(ctx, id, opts)
		if err != nil {
			return err
		}
		if cl.Status == client.ClusterStatusFail {
			return fmt.Errorf("cluster %d is in FAIL state and cannot be modified; inspect it in the panel and recreate", id)
		}
		if !cl.Blocked {
			return nil
		}
		tflog.Debug(ctx, "Cluster is blocked by an in-flight operation, waiting", map[string]any{"id": id})
		select {
		case <-ctx.Done():
			return fmt.Errorf("timed out waiting for cluster %d to become unblocked: %w", id, ctx.Err())
		case <-time.After(k8sPollInterval):
		}
	}
}

func NewK8sClusterResource() resource.Resource {
	return &K8sClusterResource{}
}

func (r *K8sClusterResource) Metadata(_ context.Context, req resource.MetadataRequest, resp *resource.MetadataResponse) {
	resp.TypeName = req.ProviderTypeName + "_kubernetes_cluster"
}

func (r *K8sClusterResource) Schema(ctx context.Context, _ resource.SchemaRequest, resp *resource.SchemaResponse) {
	resp.Schema = schema.Schema{
		MarkdownDescription: "Manages a ProData Managed Kubernetes cluster's control plane. Cluster " +
			"creation is asynchronous; `terraform apply` blocks until the cluster reaches a usable " +
			"state (SUCCESS with a kubeconfig) or the create timeout elapses. Worker capacity is " +
			"managed as independent `prodata_kubernetes_node_pool` resources — a cluster with zero " +
			"node pools is a valid, control-plane-only steady state.",
		Attributes: map[string]schema.Attribute{
			"request_uuid": schema.StringAttribute{Computed: true, MarkdownDescription: "Durable creation request UUID, retained before the first reservation and when the canonical cluster ID is not yet confirmed.", PlanModifiers: []planmodifier.String{stringplanmodifier.UseStateForUnknown()}},
			"id": schema.Int64Attribute{
				MarkdownDescription: "Cluster ID, assigned by the panel.",
				Computed:            true,
				PlanModifiers:       []planmodifier.Int64{int64planmodifier.UseStateForUnknown()},
			},
			"region": schema.StringAttribute{
				MarkdownDescription: "Region ID. If omitted, uses the provider default. The create endpoint " +
					"places the cluster in the caller's current region; changing this forces a new resource.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"project_tag": schema.StringAttribute{
				MarkdownDescription: "Project tag the cluster belongs to. If omitted, uses the provider default. " +
					"Changing this forces a new resource.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
			},
			"name": schema.StringAttribute{
				MarkdownDescription: "Cluster name. 3-24 characters, lowercase letters / digits / hyphens, must " +
					"not start or end with a hyphen. Must be unique across your whole account (the backend " +
					"enforces uniqueness per parent user, not per region/project). Changing it forces a new resource.",
				Required: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
				},
				Validators: []validator.String{
					stringvalidator.LengthBetween(k8sMinNameLen, k8sMaxNameLen),
					stringvalidator.RegexMatches(k8sNameRegex,
						"must be lowercase letters, digits and hyphens, and must not start or end with a hyphen"),
				},
			},
			"kubernetes_version": schema.StringAttribute{
				MarkdownDescription: "Kubernetes version (e.g. `v1.31.4`). Must be a version offered by the " +
					"`prodata_kubernetes_versions` data source in this region. Upgrading is applied in place " +
					"(asynchronous rollout).",
				Required: true,
			},
			"high_availability": schema.BoolAttribute{
				MarkdownDescription: "Highly-available control plane (multiple master nodes). Defaults to false. " +
					"Changing it forces a new resource.",
				Optional:      true,
				Computed:      true,
				Default:       booldefault.StaticBool(false),
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
			},
			"network_id": schema.Int64Attribute{
				MarkdownDescription: "Local network ID the cluster's nodes attach to. Changing it forces a new " +
					"resource. The API does not return this value, so it is write-once: preserved across reads " +
					"and accepted from configuration without replacement after `terraform import`.",
				Required:      true,
				PlanModifiers: []planmodifier.Int64{WriteOnceInt64()},
				Validators:    []validator.Int64{int64validator.AtLeast(1)},
			},
			"pod_cidr": schema.StringAttribute{
				MarkdownDescription: "Pod network CIDR. Must be a `/16` (e.g. `10.244.0.0/16`). " +
					"Changing it forces a new resource.",
				Required:      true,
				PlanModifiers: []planmodifier.String{stringplanmodifier.RequiresReplace()},
				Validators: []validator.String{
					stringvalidator.RegexMatches(regexp.MustCompile(`^(\d{1,3}\.){3}\d{1,3}/16$`),
						"must be a CIDR with a /16 prefix, e.g. 10.244.0.0/16"),
				},
			},
			"node_ip_range": schema.StringAttribute{
				MarkdownDescription: "Control-plane IP range within the local network, as `start-end` " +
					"(e.g. `10.0.0.10-10.0.0.20`). Optional: when omitted, the platform auto-allocates a free " +
					"contiguous range from `network_id` (sized for the master and worker node capacity) and " +
					"reports it back here. When set explicitly, the value is used as-is, but it is checked against " +
					"`network_id` before the cluster is created: it must lie inside the network's CIDR and must " +
					"not contain the network's gateway. Changing it forces a new resource.",
				Optional: true,
				Computed: true,
				PlanModifiers: []planmodifier.String{
					stringplanmodifier.RequiresReplace(),
					stringplanmodifier.UseStateForUnknown(),
				},
				// Static checks only (well-formed IPv4, start < end); the checks that need the
				// local network (CIDR, gateway) run in ModifyPlan / Create — see preflightNodeIPRange.
				Validators: []validator.String{IPv4Range()},
			},
			"public_key": schema.StringAttribute{
				MarkdownDescription: "SSH public key authorized on the nodes (used when `ssh_access_enabled` is true). " +
					"Write-once: not read back from the API. Changing it forces a new resource.",
				Optional:      true,
				PlanModifiers: []planmodifier.String{WriteOnceString()},
			},
			"ssh_access_enabled": schema.BoolAttribute{
				MarkdownDescription: "Authorize the `public_key` for SSH access to the nodes. Defaults to false. " +
					"Changing it forces a new resource.",
				Optional:      true,
				Computed:      true,
				Default:       booldefault.StaticBool(false),
				PlanModifiers: []planmodifier.Bool{WriteOnceBool()},
			},
			"public_endpoint_enabled": schema.BoolAttribute{
				MarkdownDescription: "Provision a public IP for the cluster API endpoint. Defaults to false. " +
					"Changing it forces a new resource.",
				Optional:      true,
				Computed:      true,
				Default:       booldefault.StaticBool(false),
				PlanModifiers: []planmodifier.Bool{boolplanmodifier.RequiresReplace()},
			},
			"master_flavor_id": schema.Int64Attribute{
				MarkdownDescription: "Master node configuration (flavor) ID, from the " +
					"`prodata_kubernetes_flavors` data source. Mutually exclusive with " +
					"`control_plane_size` — set exactly one. When you set `control_plane_size` instead, " +
					"this is resolved and exported as a computed value. Changing it rolls the control-plane machines while preserving the cluster ID. Disk shrinking is not supported.",
				Optional:   true,
				Computed:   true,
				Validators: []validator.Int64{int64validator.AtLeast(1)},
				PlanModifiers: []planmodifier.Int64{
					int64planmodifier.UseStateForUnknown(),
				},
			},
			"control_plane_size": schema.StringAttribute{
				MarkdownDescription: "Control-plane size class — `small`, `medium`, or `large` — a " +
					"convenience alias that selects the master flavor for you based on " +
					"`high_availability` (the provider maps the size onto the region's master-flavor " +
					"catalog by capacity). Mutually exclusive with `master_flavor_id` — set exactly one. " +
					"Changing it rolls the control-plane machines while preserving the cluster ID.",
				Optional: true,
				Validators: []validator.String{
					stringvalidator.OneOf("small", "medium", "large"),
				},
			},
			"exclude_credentials_from_state": schema.BoolAttribute{
				MarkdownDescription: "Keep the cluster's credentials out of Terraform state. When `true`, `kube_config` " +
					"and `private_key_encoded` are always null. Read the kubeconfig with the " +
					"`prodata_kubernetes_kubeconfig` ephemeral resource instead (Terraform 1.10 or later). " +
					"Unset or `false`, the credentials are stored in state as before. Turning it on removes the " +
					"credentials from the state written from then on; earlier state versions kept by your backend " +
					"still contain them. Changing it is an in-place update that changes nothing on the cluster. Like any " +
					"in-place update, it plans `kube_config` and `private_key_encoded` as known after apply — as null " +
					"when you turn the flag on — so leave the argument unset unless you mean to turn it on.",
				Optional: true,
			},

			// ---- computed, server-owned ----
			"api_endpoint": schema.StringAttribute{
				MarkdownDescription: "Kubernetes API server endpoint.",
				Computed:            true,
			},
			"client_vip": schema.StringAttribute{
				MarkdownDescription: "The address a private cluster's API is reached on from its client network: a virtual IP " +
					"held by the control plane, the API server's certificate name, and so the cluster's endpoint. Null for a " +
					"public cluster, for a private cluster built before it was introduced and not yet upgraded, while an " +
					"upgrade that gives one is still rolling out, and from a platform that does not report it.",
				Computed: true,
			},
			"kube_config": schema.SingleNestedAttribute{
				MarkdownDescription: "Structured cluster credentials parsed from the kubeconfig, for wiring the " +
					"`kubernetes` and `helm` providers directly. Sensitive. Null until the cluster reaches `SUCCESS`. " +
					"The certificate fields are base64-encoded exactly as they appear in the kubeconfig — wrap them in " +
					"`base64decode()` when passing them to the kubernetes provider.",
				Computed:  true,
				Sensitive: true,
				Attributes: map[string]schema.Attribute{
					"host": schema.StringAttribute{
						MarkdownDescription: "Kubernetes API server URL.",
						Computed:            true,
					},
					"cluster_ca_certificate": schema.StringAttribute{
						MarkdownDescription: "Base64-encoded cluster CA certificate.",
						Computed:            true,
					},
					"client_certificate": schema.StringAttribute{
						MarkdownDescription: "Base64-encoded client certificate for cluster-admin access.",
						Computed:            true,
					},
					"client_key": schema.StringAttribute{
						MarkdownDescription: "Base64-encoded client key for cluster-admin access.",
						Computed:            true,
					},
					"token": schema.StringAttribute{
						MarkdownDescription: "Bearer token, when the cluster uses token auth (empty otherwise).",
						Computed:            true,
					},
					"raw_config": schema.StringAttribute{
						MarkdownDescription: "The full kubeconfig as plain YAML.",
						Computed:            true,
					},
				},
			},
			"ssh_key_encoded": schema.StringAttribute{
				MarkdownDescription: "Base64-encoded SSH public key registered on the nodes.",
				Computed:            true,
			},
			"private_key_encoded": schema.StringAttribute{
				MarkdownDescription: "Base64-encoded SSH private key for the nodes. Sensitive.",
				Computed:            true,
				Sensitive:           true,
			},
			"status": schema.StringAttribute{
				MarkdownDescription: "Lifecycle status: `NEW`, `PROCESSING`, `SUCCESS`, `FAIL`, `DELETING`, or " +
					"`DELETED`. `DELETING` is a lingering state while the cluster's asynchronous teardown runs.",
				Computed: true,
			},
			"blocked": schema.BoolAttribute{
				MarkdownDescription: "True while a mutating operation is in flight on the cluster.",
				Computed:            true,
			},
			"node_pool_count": schema.Int64Attribute{
				MarkdownDescription: "Number of node pools (including the default and master pools).",
				Computed:            true,
			},
			"worker_node_count": schema.Int64Attribute{
				MarkdownDescription: "Total worker node count across pools.",
				Computed:            true,
			},
			"master_node_count": schema.Int64Attribute{
				MarkdownDescription: "Master node count.",
				Computed:            true,
			},
			"ip_addresses_count": schema.Int64Attribute{
				MarkdownDescription: "Number of IP addresses allocated to the cluster.",
				Computed:            true,
			},
			"date_created": schema.StringAttribute{
				MarkdownDescription: "Server-reported creation timestamp.",
				Computed:            true,
				PlanModifiers:       []planmodifier.String{stringplanmodifier.UseStateForUnknown()},
			},
			"timeouts": timeouts.Attributes(ctx, timeouts.Opts{Create: true, Update: true, Delete: true}),
		},
	}
	for name, a := range k8sGatewayAttributes() {
		resp.Schema.Attributes[name] = a
	}
}

func (r *K8sClusterResource) Configure(_ context.Context, req resource.ConfigureRequest, resp *resource.ConfigureResponse) {
	if req.ProviderData == nil {
		return
	}
	c, ok := req.ProviderData.(*client.Client)
	if !ok {
		resp.Diagnostics.AddError("Unexpected Resource Configure Type",
			fmt.Sprintf("Expected *client.Client, got: %T", req.ProviderData))
		return
	}
	r.c = c
}

// ValidateConfig enforces that exactly one of master_flavor_id / control_plane_size
// is set. An unknown value (a variable, a data source or another resource's attribute —
// Terraform validates with those unknown before it plans) is not "unset":
// it may resolve to either, so the check waits until both values are known. Terraform
// validates again with the real values during plan and apply, so a configuration that
// ends up with both or neither is still rejected.
func (r *K8sClusterResource) ValidateConfig(ctx context.Context, req resource.ValidateConfigRequest, resp *resource.ValidateConfigResponse) {
	var cfg K8sClusterModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	if resp.Diagnostics.HasError() {
		return
	}

	if !cfg.ReservedIPPoolID.IsNull() && !cfg.PublicEndpointEnabled.IsUnknown() && !cfg.PublicEndpointEnabled.ValueBool() {
		resp.Diagnostics.AddAttributeError(path.Root("reserved_ip_pool_id"), "A reserved public IP needs a public endpoint",
			"reserved_ip_pool_id gives the cluster's public endpoint its IP; set public_endpoint_enabled = true or remove it.")
	}

	if cfg.MasterFlavorID.IsUnknown() || cfg.ControlPlaneSize.IsUnknown() {
		return
	}

	// Exactly one of master_flavor_id / control_plane_size must be set.
	flavorSet := !cfg.MasterFlavorID.IsNull()
	sizeSet := !cfg.ControlPlaneSize.IsNull()
	switch {
	case flavorSet && sizeSet:
		resp.Diagnostics.AddAttributeError(
			path.Root("control_plane_size"),
			"master_flavor_id and control_plane_size are mutually exclusive",
			"Set exactly one of master_flavor_id (an explicit flavor ID) or control_plane_size "+
				"(small/medium/large, resolved for you).",
		)
	case !flavorSet && !sizeSet:
		resp.Diagnostics.AddAttributeError(
			path.Root("control_plane_size"),
			"a control-plane size is required",
			"Set control_plane_size (small/medium/large) or master_flavor_id.",
		)
	}
}

// panelMinPublicKeyBytes: the panel (KuberService.createCluster) takes a public_key as given
// only when it is longer than this many bytes; with ssh_access_enabled and anything shorter,
// the empty string included, it generates the SSH key pair itself.
const panelMinPublicKeyBytes = 5

// warnGeneratedKeyNotKept warns, when a cluster is created, about the one combination in
// which turning the exclusion on loses something: ssh_access_enabled without a public_key
// makes the platform generate the nodes' SSH key pair, and the private half reaches
// Terraform only as private_key_encoded — which the exclusion keeps out of state. A value
// that is still unknown may yet resolve to a key (or to false), so it is not judged.
//
// It is a create-time warning on purpose. Its advice — set public_key — can only work for
// a cluster that does not exist yet: the SSH key is fixed when the cluster is created, and
// the provider accepts a public_key added to an existing cluster without sending it
// anywhere (see the Update method).
func warnGeneratedKeyNotKept(cfg K8sClusterModel, diags *diag.Diagnostics) {
	if !credentialsExcluded(cfg.ExcludeCredentialsFromState) {
		return
	}
	// Only an explicit true is judged: ValueBool is false for null and for a value that is
	// not known yet alike.
	if !cfg.SSHAccessEnabled.ValueBool() {
		return
	}
	if cfg.PublicKey.IsUnknown() || len(cfg.PublicKey.ValueString()) > panelMinPublicKeyBytes {
		return
	}
	diags.AddAttributeWarning(
		path.Root("exclude_credentials_from_state"),
		"The nodes' SSH private key will not be kept",
		"ssh_access_enabled is true and public_key is not set (or is 5 bytes or shorter, which the platform "+
			"ignores), so the platform generates the SSH key pair for "+
			"the nodes and Terraform would receive the private key only as private_key_encoded — which "+
			"exclude_credentials_from_state keeps out of state. Set public_key to authorize your own key "+
			"(recommended), or leave exclude_credentials_from_state off.",
	)
}

// ModifyPlan does four things:
//   - runs the node_ip_range preflight (planNodeIPRange);
//   - when a cluster is created with exclude_credentials_from_state on, warns if the platform
//     would generate an SSH key pair whose private half is then not kept
//     (warnGeneratedKeyNotKept);
//   - when the kubernetes_version changes in place, the backend rewrites the
//     credentials / api_endpoint and the cluster transits PROCESSING, so those computed
//     values must be unknown in the plan (ADR-K3) — otherwise Terraform's "computed
//     output must be consistent" check fails after apply;
//   - with exclude_credentials_from_state on, plans the credentials as null
//     (planCredentialsExcluded), overriding the unknowns above.
func (r *K8sClusterResource) ModifyPlan(ctx context.Context, req resource.ModifyPlanRequest, resp *resource.ModifyPlanResponse) {
	// Destroy plan — nothing to do.
	if req.Plan.Raw.IsNull() {
		return
	}

	var cfg, plan K8sClusterModel
	resp.Diagnostics.Append(req.Config.Get(ctx, &cfg)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// Create plan — no prior state to diff; the node_ip_range preflight, the generated-key
	// warning and the credential exclusion are all that apply.
	if req.State.Raw.IsNull() {
		r.planNodeIPRange(ctx, cfg, plan, nil, &resp.Diagnostics)
		warnGeneratedKeyNotKept(cfg, &resp.Diagnostics)
		planCredentialsExcluded(ctx, plan, resp)
		return
	}

	var state K8sClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	if resp.Diagnostics.HasError() {
		return
	}

	// A new node_ip_range / network_id (the cluster will be replaced): check the new pairing.
	// This stateful call is also the only place where the *warnings* for such a change reach
	// the user — Terraform core drops warnings of the create-form re-plan that follows.
	// An unchanged existing cluster is not re-checked here (see planNodeIPRange).
	r.planNodeIPRange(ctx, cfg, plan, &state, &resp.Diagnostics)

	versionChanged := !plan.KubernetesVersion.Equal(state.KubernetesVersion)
	r.planGatewayChange(ctx, plan, state, versionChanged, &resp.Diagnostics)
	hardwareChanged := !plan.MasterFlavorID.Equal(state.MasterFlavorID) || !plan.ControlPlaneSize.Equal(state.ControlPlaneSize)
	if hardwareChanged {
		resp.Diagnostics.AddWarning("Control-plane resizing uses a gradual replacement", "Changing the selected master flavor rolls control-plane machines one at a time while the cluster keeps its ID, requiring capacity and one spare node IP for a surge machine. The update requires a compatible panel and Kubernetes service. Disk shrinking is refused.")
		if cfg.MasterFlavorID.IsNull() && !plan.ControlPlaneSize.IsNull() && !plan.ControlPlaneSize.Equal(state.ControlPlaneSize) {
			resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("master_flavor_id"), types.Int64Unknown())...)
		}
	}
	if versionChanged && !plan.KubernetesVersion.IsUnknown() && !state.KubernetesVersion.IsNull() {
		from, to := state.KubernetesVersion.ValueString(), plan.KubernetesVersion.ValueString()
		if !k8sVersionStepAllowed(from, to) {
			resp.Diagnostics.AddAttributeError(path.Root("kubernetes_version"),
				"Unsupported Kubernetes version change",
				fmt.Sprintf("The cluster runs %s and cannot move to %s: Kubernetes can only be upgraded to a "+
					"newer patch of the same minor version or to the next minor version (no skipping a minor "+
					"version, no downgrade). Upgrade one minor version at a time.", from, to))
			return
		}
	}

	// ADR-K3: a version upgrade rolls the control plane and can rewrite the kubeconfig /
	// api_endpoint (and the credentials), and transits the cluster through
	// PROCESSING / blocked, so those and the volatile status/count fields must be
	// unknown in the plan — otherwise Terraform's "provider produced inconsistent
	// result after apply" check fails. kube_config is a nested object, blanked as a
	// whole ObjectUnknown. Hardware changes roll the control plane too, so the same volatile fields are reopened.
	if versionChanged || hardwareChanged {
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("kube_config"), types.ObjectUnknown(kubeConfigAttrTypes()))...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("api_endpoint"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("client_vip"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("ssh_key_encoded"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("private_key_encoded"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("status"), types.StringUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("blocked"), types.BoolUnknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("node_pool_count"), types.Int64Unknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("worker_node_count"), types.Int64Unknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("master_node_count"), types.Int64Unknown())...)
		resp.Diagnostics.Append(resp.Plan.SetAttribute(ctx, path.Root("ip_addresses_count"), types.Int64Unknown())...)
	}

	// Last, so that it wins over the unknowns set above: with the exclusion on, the
	// credentials stay null even when a version upgrade rewrites them server-side.
	planCredentialsExcluded(ctx, plan, resp)
}

// planNodeIPRange runs the plan-time node_ip_range checks. state is nil on a create plan.
//
// It looks at the *configured* value, not the planned one: node_ip_range is
// Optional+Computed, so the plan carries the old (or an unknown) range whenever the
// user left it out, and checking that would be wrong.
//
//   - not configured, create plan: a warning that the platform will auto-allocate;
//   - configured and unknown (e.g. fed by another resource): skipped here; the value is
//     validated again once known, and Terraform re-runs ModifyPlan with the final values
//     right before Create;
//   - configured, create plan or the range / network_id changes: preflight against the
//     network. Terraform core re-plans every replacement with a null prior state, so a
//     replacement for ANY reason (name, pod_cidr, -replace, …) also arrives here
//     as a create plan and is checked (only its errors reach the user, see ModifyPlan);
//   - configured but identical to state with the same network (or network_id merely
//     adopted after an import): NOT checked. An in-place update and a plain destroy of an
//     existing cluster whose range already contains the gateway must keep working.
func (r *K8sClusterResource) planNodeIPRange(ctx context.Context, cfg, plan K8sClusterModel, state *K8sClusterModel, diags *diag.Diagnostics) {
	if cfg.NodeIPRange.IsUnknown() {
		return
	}
	if cfg.NodeIPRange.IsNull() {
		if state == nil {
			diags.AddAttributeWarning(
				path.Root("node_ip_range"),
				"node_ip_range is not set",
				"The platform will auto-allocate the control-plane IP range from network_id. That range "+
					"is sized from the capacity known at creation time and is never widened afterwards, so "+
					"node pools added later can run out of addresses. Set node_ip_range explicitly to "+
					"choose the addresses; it must lie inside the network's CIDR and must not contain the "+
					"network's gateway.",
			)
		}
		return
	}
	if state != nil {
		rangeChanged := !plan.NodeIPRange.Equal(state.NodeIPRange)
		// network_id is write-once: null in state after an import is adoption of the
		// configured value, not a change, so it must not trigger a check.
		networkChanged := !state.NetworkID.IsNull() && !plan.NetworkID.Equal(state.NetworkID)
		if !rangeChanged && !networkChanged {
			return
		}
	}
	if plan.NetworkID.IsNull() || plan.NetworkID.IsUnknown() || r.c == nil {
		return
	}
	region, projectTag := r.resolveScope(plan.Region, plan.ProjectTag)
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}
	r.preflightNodeIPRange(ctx, cfg.NodeIPRange.ValueString(), plan.NetworkID.ValueInt64(), opts, false, diags)
}

// nodeIPRangePlanLookupTimeout bounds the plan-time network lookup. The API client has no
// HTTP timeout on purpose, and ModifyPlan's context has no deadline, so without this a hung
// panel would hang `terraform plan` (which never talked to the API for a create before).
var nodeIPRangePlanLookupTimeout = 30 * time.Second

// preflightNodeIPRange fetches the local network and checks the range against its CIDR and
// gateway (checkNodeIPRange).
//
// The lookup uses the v2 local-networks endpoint, which only sees networks of the request's
// project, whereas the panel's cluster-create accepts any network of the organisation. So a
// failed lookup must never block anything:
//   - at plan time (atCreate=false) it becomes a "skipped" warning (silent if the plan was
//     cancelled);
//   - in Create (atCreate=true) it is skipped silently — the plan already warned, and a
//     failure there would otherwise strand a replacement after the old cluster is deleted.
//
// Findings about a network that WAS read are reported at both points; Create adds no
// warnings, to avoid showing the same ones again.
func (r *K8sClusterResource) preflightNodeIPRange(ctx context.Context, rng string, networkID int64, opts *client.RequestOpts, atCreate bool, diags *diag.Diagnostics) {
	attr := path.Root("node_ip_range")

	lookupCtx := ctx
	if !atCreate {
		var cancel context.CancelFunc
		lookupCtx, cancel = context.WithTimeout(ctx, nodeIPRangePlanLookupTimeout)
		defer cancel()
	}
	network, err := r.c.GetLocalNetwork(lookupCtx, networkID, opts)
	if err != nil {
		if atCreate || ctx.Err() != nil {
			tflog.Debug(ctx, "node_ip_range preflight skipped: local network lookup failed",
				map[string]any{"network_id": networkID, "error": err.Error()})
			return
		}
		diags.AddAttributeWarning(attr, "Unable to check node_ip_range against the local network (skipped)",
			fmt.Sprintf("Could not read local network %d: %s. The range was not checked.", networkID, err))
		return
	}
	if network.ID == 0 {
		network.ID = networkID // an empty response body must not read as "network 0"
	}

	errs, warns := checkNodeIPRange(*network, rng)
	if !atCreate {
		for _, w := range warns {
			diags.AddAttributeWarning(attr, "Suspicious node_ip_range", w+".")
		}
	}
	for _, e := range errs {
		diags.AddAttributeError(attr, "Invalid node_ip_range for network_id",
			e+". This check runs whenever the cluster is created, including a replacement forced by "+
				"another attribute; if you are destroying with such a change pending, use "+
				"`terraform destroy -refresh=false`.")
	}
}

// ---- Create ----

func (r *K8sClusterResource) Create(ctx context.Context, req resource.CreateRequest, resp *resource.CreateResponse) {
	var plan K8sClusterModel
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	region, projectTag := r.resolveScope(plan.Region, plan.ProjectTag)
	opts := &client.RequestOpts{Region: region, ProjectTag: projectTag}

	createTimeout, diags := plan.Timeouts.Create(ctx, k8sDefaultCreateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, createTimeout)
	defer cancel()

	if err := r.initializeClusterCreation(ctx, &plan, region, projectTag, resp); err != nil {
		resp.Diagnostics.AddError("Unable to Retain Cluster Request", err.Error())
		return
	}
	reservationStarted := false
	defer func() {
		if !reservationStarted && resp.Diagnostics.HasError() {
			// Only local validation and GETs preceded this refusal; no reservation was sent.
			resp.State.RemoveResource(ctx)
		}
	}()

	wire := client.CreateClusterRequest{
		ClusterName:  plan.Name.ValueString(),
		KuberVersion: plan.KubernetesVersion.ValueString(),
		NeedPublicIP: plan.PublicEndpointEnabled.ValueBool(),
		PublicKey:    plan.PublicKey.ValueString(),
		AuthorizeSSH: plan.SSHAccessEnabled.ValueBool(),
		PodSubnet:    plan.PodCIDR.ValueString(),
		LocalNetID:   plan.NetworkID.ValueInt64(),
		IsHA:         plan.HighAvailability.ValueBool(),
	}
	if !plan.ReservedIPPoolID.IsNull() && !plan.ReservedIPPoolID.IsUnknown() {
		pool := plan.ReservedIPPoolID.ValueInt64()
		wire.ReservedIPPoolID = &pool
	}
	wire.GatewaySelection = k8sGatewaySelection(ctx, plan.GatewaySelection, &resp.Diagnostics)
	if resp.Diagnostics.HasError() {
		return
	}
	// node_ip_range is Optional+Computed: only pin it on the wire when the user set it.
	// When omitted (unknown/null in the plan) the backend auto-allocates a free range
	// and echoes it back, which Read reflects into state.
	if !plan.NodeIPRange.IsNull() && !plan.NodeIPRange.IsUnknown() {
		// Last look before anything is created. Terraform re-runs ModifyPlan with the final
		// values right before Create, so this only matters if that was somehow skipped; an
		// unreadable network is not an error here (see preflightNodeIPRange).
		r.preflightNodeIPRange(ctx, plan.NodeIPRange.ValueString(), plan.NetworkID.ValueInt64(), opts, true, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
		wire.Addresses = []string{plan.NodeIPRange.ValueString()}
	}

	// Resolve the master flavor from the region's HA-filtered catalog. Two paths:
	//   - control_plane_size set -> map small/medium/large onto a flavor by capacity rank;
	//   - master_flavor_id set   -> validate it is an available flavor for this region/HA.
	// The fetch is also a useful preflight: an invalid or cross-region master_flavor_id
	// otherwise fails as an opaque backend HTTP 500 from the create POST.
	haDesc := "standard"
	if plan.HighAvailability.ValueBool() {
		haDesc = "high-availability"
	}
	useSize := !plan.ControlPlaneSize.IsNull() && !plan.ControlPlaneSize.IsUnknown()
	flavors, ferr := r.c.GetMasterNodeConfigs(ctx, plan.HighAvailability.ValueBool(), opts)
	switch {
	case useSize:
		// control_plane_size needs the catalog to resolve — fail loudly if we can't read it.
		if ferr != nil {
			resp.Diagnostics.AddError(
				"Unable to resolve control_plane_size",
				fmt.Sprintf("Could not list %s master flavors for region %q to map control_plane_size: %s",
					haDesc, region, client.KuberErrorDetail(ferr)),
			)
			return
		}
		size := plan.ControlPlaneSize.ValueString()
		id, ok := client.FlavorIDBySize(flavors, size)
		if !ok {
			resp.Diagnostics.AddAttributeError(
				path.Root("control_plane_size"),
				"Cannot map control_plane_size to a master flavor",
				fmt.Sprintf("No %s master flavor matches control_plane_size %q in region %q. The "+
					"control-plane catalog must be a small/medium/large (3-tier) ladder for this to work; "+
					"set master_flavor_id explicitly instead.", haDesc, size, region),
			)
			return
		}
		wire.MasterNodeConfigID = id
	default:
		wantID := plan.MasterFlavorID.ValueInt64()
		wire.MasterNodeConfigID = wantID
		if ferr == nil { // best-effort preflight; transient read failures fall through to the POST
			found := false
			ids := make([]string, 0, len(flavors))
			for i := range flavors {
				ids = append(ids, strconv.FormatInt(flavors[i].ID, 10))
				if flavors[i].ID == wantID {
					found = true
				}
			}
			if !found {
				resp.Diagnostics.AddError(
					"Invalid master_flavor_id for this region",
					fmt.Sprintf("master_flavor_id %d is not an available %s master flavor in region %q. "+
						"Available ids: [%s]. Use the prodata_kubernetes_flavors data source (with the same "+
						"high_availability value) to select a valid flavor, or set control_plane_size.",
						wantID, haDesc, region, strings.Join(ids, ", ")),
				)
				return
			}
		}
	}

	// ADR-K6: adopt-or-error. If a cluster with this name already exists in the
	// scope, a lost create response (e.g. a 429 on read-back) must not orphan it.
	// The message branches on the found cluster's status: a DELETING or FAILED
	// same-name cluster still holds the name but must not be imported (see
	// adoptConflictDiag), whereas a live one can be adopted via terraform import.
	existing, adoptErr := r.findClusterByName(ctx, plan.Name.ValueString(), opts)
	if adoptErr != nil {
		resp.Diagnostics.AddError("Unable to verify cluster name availability", client.KuberErrorDetail(adoptErr))
		return
	}
	if existing != nil {
		summary, detail := adoptConflictDiag(existing)
		resp.Diagnostics.AddError(summary, detail)
		return
	}

	if err := r.c.RequireClusterCreationAPI(ctx, opts); err != nil {
		resp.Diagnostics.AddError("Durable Cluster Creation API Required", err.Error())
		return
	}
	if wire.GatewaySelection != nil {
		r.requireSelectedGateway(ctx, wire.KuberVersion, opts, &resp.Diagnostics)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	plan.MasterFlavorID = types.Int64Value(wire.MasterNodeConfigID)
	reservationStarted = true
	r.createDurableCluster(ctx, &plan, wire, opts, resp)

}

// kubeconfigPendingDiag builds the (summary, detail) warning for a cluster that reached
// SUCCESS before the panel produced its kubeconfig. What to do next depends on
// exclude_credentials_from_state: with it on, a refresh would store nothing, and what needs
// the kubeconfig is the ephemeral resource.
func kubeconfigPendingDiag(id int64, exclude types.Bool) (summary, detail string) {
	next := "Run `terraform refresh` once it is available."
	if credentialsExcluded(exclude) {
		next = "The kubeconfig is not kept in state, so there is nothing to refresh; the " +
			"prodata_kubernetes_kubeconfig ephemeral resource reads it from the panel and fails until it is available."
	}
	return "Cluster is ready but its kubeconfig is not yet available",
		fmt.Sprintf("Cluster %d reached SUCCESS but the panel has not populated its kubeconfig yet "+
			"(it is fetched lazily server-side). %s", id, next)
}

// ---- Read ----

func (r *K8sClusterResource) Read(ctx context.Context, req resource.ReadRequest, resp *resource.ReadResponse) {
	var data K8sClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	opts := r.optsFromState(data.Region, data.ProjectTag)
	if r.readClusterCreation(ctx, &data, opts, resp) {
		return
	}

	id := data.ID.ValueInt64()

	cl, err := r.c.GetCluster(ctx, id, opts)
	if err != nil {
		if client.IsKuberNotFound(err) {
			resp.Diagnostics.AddWarning("Cluster Absence Is Unverified", "The canonical cluster could not be read. Its identity is retained until the scoped API confirms durable deletion: "+client.KuberErrorDetail(err))
			return
		}
		resp.Diagnostics.AddError("Unable to read Kubernetes cluster", client.KuberErrorDetail(err))
		return
	}
	if cl.CreationRequestUUID != "" {
		if data.RequestUUID.ValueString() != "" && data.RequestUUID.ValueString() != cl.CreationRequestUUID {
			resp.Diagnostics.AddError("Cluster Creation Identity Changed", "The canonical row returned another creation UUID; prior ownership is retained.")
			return
		}
		if data.RequestUUID.ValueString() == "" {
			data.RequestUUID = types.StringValue(cl.CreationRequestUUID)
			if r.readClusterCreation(ctx, &data, opts, resp) {
				return
			}
		}
	}
	if cl.ID != id {
		resp.Diagnostics.AddError("Cluster Identity Was Not Confirmed", "The response belongs to another canonical cluster; the existing identity is retained.")
		return
	}
	if cl.Status == client.ClusterStatusDeleted {
		if cl.ConfirmedDeletion(id) {
			resp.State.RemoveResource(ctx)
		} else {
			resp.Diagnostics.AddWarning("Cluster Deletion Is Unverified", "The API returned a legacy or incomplete deletion status. The cluster identity is retained until its exact durable teardown is verified.")
		}
		return
	}

	region := valueOrDefault(data.Region, r.c.Region)
	projectTag := valueOrDefault(data.ProjectTag, r.c.ProjectTag)

	priorConfig, priorKey := data.KubeConfig, data.PrivateKeyEncoded
	cl = r.withKubeconfig(ctx, cl, data.ExcludeCredentialsFromState, opts)
	r.applyServerState(ctx, &data, cl, region, projectTag)
	keepPriorCredentials(&data, cl, priorConfig, priorKey)
	r.refreshSelectedGateway(ctx, &data, opts)
	if !data.MasterFlavorID.IsNull() && !data.MasterFlavorID.IsUnknown() && data.MasterFlavorID.ValueInt64() > 0 {
		hardware, hardwareErr := r.c.ControlPlaneHardware(ctx, id, opts)
		if hardwareErr != nil {
			resp.Diagnostics.AddWarning("Control-plane rollout could not be verified", "Cluster ownership and metadata were refreshed. "+hardwareErr.Error())
		} else {
			data.MasterFlavorID = types.Int64Value(hardware.MasterFlavorID)
			if !*hardware.Ready {
				if data.Status.ValueString() != client.ClusterStatusFail && data.Status.ValueString() != client.ClusterStatusDeleting {
					data.Status = types.StringValue(client.ClusterStatusProcessing)
				}
				data.Blocked = types.BoolValue(true)
				resp.Diagnostics.AddWarning("Control-plane rollout is incomplete", "The requested template is present, but replacement machines have not converged. The cluster identity is retained and deletion remains available.")
			}
		}
	}

	resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
}

// ---- Update ----

func (r *K8sClusterResource) Update(ctx context.Context, req resource.UpdateRequest, resp *resource.UpdateResponse) {
	var state, plan K8sClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &state)...)
	resp.Diagnostics.Append(req.Plan.Get(ctx, &plan)...)
	if resp.Diagnostics.HasError() {
		return
	}

	plan.RequestUUID = state.RequestUUID
	opts := r.optsFromState(state.Region, state.ProjectTag)
	id := state.ID.ValueInt64()

	updateTimeout, diags := plan.Timeouts.Update(ctx, k8sDefaultUpdateTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, updateTimeout)
	defer cancel()
	hardwareChanged := !plan.MasterFlavorID.Equal(state.MasterFlavorID) || !plan.ControlPlaneSize.Equal(state.ControlPlaneSize)
	// Adding the size alias after an import may select the very same flavor. Resolve
	// it before requiring a mutable cluster so this state-only adoption remains possible.
	if hardwareChanged && !plan.ControlPlaneSize.IsNull() && !plan.ControlPlaneSize.IsUnknown() {
		catalog, err := r.c.GetMasterNodeConfigs(ctx, plan.HighAvailability.ValueBool(), opts)
		if err != nil {
			resp.Diagnostics.AddError("Unable to resolve control_plane_size", err.Error())
			return
		}
		flavorID, ok := client.FlavorIDBySize(catalog, plan.ControlPlaneSize.ValueString())
		if !ok {
			resp.Diagnostics.AddError("Unable to resolve control_plane_size", "The selected region/HA catalog does not map this size alias.")
			return
		}
		plan.MasterFlavorID = types.Int64Value(flavorID)
		hardwareChanged = flavorID != state.MasterFlavorID.ValueInt64()
	}
	if hardwareChanged || !plan.KubernetesVersion.Equal(state.KubernetesVersion) {
		unlock := lockCluster(id)
		defer unlock()
		if err := r.ensureMutable(ctx, id, opts); err != nil {
			resp.Diagnostics.AddError("Cluster is not in a modifiable state", client.KuberErrorDetail(err))
			return
		}
	}

	// upgraded is the converged cluster of a version upgrade, carrying the kubeconfig the wait
	// fetched for it.
	var upgraded *client.Cluster
	versionChanged := !plan.KubernetesVersion.Equal(state.KubernetesVersion)

	// Kubernetes version upgrade (in-place, async) — the only change that calls the cluster.
	// Every other in-place change (exclude_credentials_from_state, timeouts) only rewrites
	// state, so it must not depend on the cluster's condition: the flag in particular is
	// how credentials get out of state, and a FAILed or busy cluster is no reason to keep them.
	if !plan.KubernetesVersion.Equal(state.KubernetesVersion) {
		// ADR-K7: serialize per-cluster mutations within this process and refuse to
		// act on a FAILed or in-flight (blocked) cluster. The lock is held through the
		// read-back below.
		var upgradeErr error
		if gw := k8sGatewaySelection(ctx, plan.GatewaySelection, &resp.Diagnostics); gw != nil && !plan.GatewaySelection.Equal(state.GatewaySelection) {
			// Only a changed selection is sent: the nodes keep their gateway through a plain upgrade,
			// and re-sending an old selection would fail once its address had moved.
			r.requireSelectedGateway(ctx, plan.KubernetesVersion.ValueString(), opts, &resp.Diagnostics)
			if resp.Diagnostics.HasError() {
				return
			}
			_, upgradeErr = r.c.UpdateClusterVersionWithGateway(ctx, id, plan.KubernetesVersion.ValueString(), *gw, opts)
		} else if !resp.Diagnostics.HasError() {
			_, upgradeErr = r.c.UpdateClusterVersion(ctx, id, plan.KubernetesVersion.ValueString(), opts)
		}
		if resp.Diagnostics.HasError() {
			return
		}
		if upgradeErr != nil {
			resp.Diagnostics.AddError("Unable to upgrade Kubernetes version", client.KuberErrorDetail(upgradeErr))
			return
		}
		var waitErr error
		upgraded, _, waitErr = r.waitForClusterReady(ctx, id, plan.KubernetesVersion.ValueString(), opts)
		if waitErr != nil {
			resp.Diagnostics.AddError("Cluster did not stabilize after version upgrade",
				fmt.Sprintf("cluster %d: %s", id, waitErr.Error()))
			return
		}
	}
	if hardwareChanged {
		if err := r.resizeControlPlane(ctx, id, &state, &plan, opts); err != nil {
			resp.Diagnostics.AddError("Unable to update control-plane hardware", err.Error())
			return
		}
	}

	// Read the cluster back to capture server-owned fields. ModifyPlan marked the
	// volatile computed fields unknown for this update, so they must be resolved from
	// a fresh read before writing state — persisting an unknown trips Terraform's
	// "inconsistent result after apply" check. If the read keeps failing, keep the
	// prior state and ask for a refresh rather than corrupt it.
	final, readErr := r.getClusterWithRetry(ctx, id, opts)
	if readErr != nil {
		next := "Nothing was changed on the cluster; run `terraform apply` again."
		if !plan.KubernetesVersion.Equal(state.KubernetesVersion) {
			next = "The version upgrade itself succeeded; run `terraform refresh` to reconcile Terraform state."
		}
		if hardwareChanged {
			next = "The control-plane hardware operation was accepted; run terraform refresh to reconcile state."
		}
		resp.Diagnostics.AddError(
			"Unable to read the cluster back after the update",
			fmt.Sprintf("Reading cluster %d back failed: %s. %s", id, client.KuberErrorDetail(readErr), next),
		)
		return
	}
	if hardwareChanged && (final.MasterNodeConfig == nil || final.MasterNodeConfig.ID != plan.MasterFlavorID.ValueInt64()) {
		resp.Diagnostics.AddError("Control-plane readback is stale", "The hardware operation completed, but the cluster readback does not yet report the requested master flavor. Refresh and retry.")
		return
	}
	region := valueOrDefault(state.Region, r.c.Region)
	projectTag := valueOrDefault(state.ProjectTag, r.c.ProjectTag)
	if final.Kubeconfig == "" && upgraded != nil && upgraded.Kubeconfig != "" {
		f := *final
		f.Kubeconfig = upgraded.Kubeconfig
		final = &f
	}
	final = r.withKubeconfig(ctx, final, plan.ExcludeCredentialsFromState, opts)
	r.applyServerState(ctx, &plan, final, region, projectTag)
	// The plan holds these computed values as unknown; what was stored is in state. An upgrade
	// can rewrite the kubeconfig (the API address follows the control plane), so the stored
	// one is not carried over it.
	priorConfig := state.KubeConfig
	if versionChanged {
		priorConfig = types.ObjectNull(kubeConfigAttrTypes())
	}
	keepPriorCredentials(&plan, final, priorConfig, state.PrivateKeyEncoded)
	resp.Diagnostics.Append(resp.State.Set(ctx, &plan)...)
	if versionChanged && final.Kubeconfig == "" && !credentialsExcluded(plan.ExcludeCredentialsFromState) {
		resp.Diagnostics.AddWarning("The cluster's kubeconfig is not available after the upgrade",
			fmt.Sprintf("Cluster %d was upgraded, but the panel did not hand out its kubeconfig yet, so kube_config "+
				"is empty. Run `terraform refresh` once it is available.", id))
	}
}

func (r *K8sClusterResource) resizeControlPlane(ctx context.Context, id int64, state, plan *K8sClusterModel, opts *client.RequestOpts) error {
	flavors, err := r.c.GetMasterNodeConfigs(ctx, plan.HighAvailability.ValueBool(), opts)
	if err != nil {
		return err
	}
	flavorID := plan.MasterFlavorID.ValueInt64()
	if !plan.ControlPlaneSize.IsNull() && !plan.ControlPlaneSize.IsUnknown() {
		var ok bool
		flavorID, ok = client.FlavorIDBySize(flavors, plan.ControlPlaneSize.ValueString())
		if !ok {
			return fmt.Errorf("cannot resolve control_plane_size from the region's HA-filtered master catalog")
		}
	}
	var selected *client.MasterNodeConfig
	for i := range flavors {
		if flavors[i].ID == flavorID {
			selected = &flavors[i]
			break
		}
	}
	if selected == nil {
		return fmt.Errorf("master_flavor_id is unavailable for the selected region and HA mode")
	}
	plan.MasterFlavorID = types.Int64Value(flavorID)
	if flavorID == state.MasterFlavorID.ValueInt64() {
		return nil
	}
	view, err := r.c.ResizeControlPlaneHardware(ctx, id, flavorID, opts)
	if err != nil {
		return err
	}
	for {
		if view.MasterFlavorID != flavorID || view.VCPU != int64(selected.CPU) || view.RAM != int64(selected.RAM) || view.DiskSize != int64(selected.SSD) {
			return fmt.Errorf("control-plane hardware readback differs from the requested master flavor; refresh and retry")
		}
		if *view.Ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(k8sPollInterval):
		}
		view, err = r.c.ControlPlaneHardware(ctx, id, opts)
		if err != nil {
			return err
		}
	}
}

// ---- Delete ----

func (r *K8sClusterResource) Delete(ctx context.Context, req resource.DeleteRequest, resp *resource.DeleteResponse) {
	var data K8sClusterModel
	resp.Diagnostics.Append(req.State.Get(ctx, &data)...)
	if resp.Diagnostics.HasError() {
		return
	}

	opts := r.optsFromState(data.Region, data.ProjectTag)
	id := data.ID.ValueInt64()

	deleteTimeout, diags := data.Timeouts.Delete(ctx, k8sDefaultDeleteTime)
	resp.Diagnostics.Append(diags...)
	if resp.Diagnostics.HasError() {
		return
	}
	ctx, cancel := context.WithTimeout(ctx, deleteTimeout)
	defer cancel()

	if data.RequestUUID.ValueString() != "" {
		complete, err := r.cancelClusterCreation(ctx, &data, opts)
		if err != nil {
			resp.Diagnostics.AddError("Cluster Creation Cleanup Is Unverified", err.Error())
			return
		}
		if complete {
			return
		}
		id = data.ID.ValueInt64()
		resp.Diagnostics.Append(resp.State.Set(ctx, &data)...)
		if resp.Diagnostics.HasError() {
			return
		}
	}
	if id < 1 {
		resp.Diagnostics.AddError("Cluster Identity Is Unverified", "A positive canonical ID or exact creation cancellation is required before release.")
		return
	}

	unlock := lockCluster(id)
	defer unlock()

	before, readErr := r.c.GetCluster(ctx, id, opts)
	if readErr != nil || before.ID != id {
		detail := "The canonical cluster identity could not be confirmed; ownership is retained."
		if readErr != nil {
			detail = client.KuberErrorDetail(readErr) + ". " + detail
		}
		resp.Diagnostics.AddError("Unable to Verify Cluster Before Deletion", detail)
		return
	}
	if before.ConfirmedDeletion(id) {
		return
	}
	knownDrain := before.Status == client.ClusterStatusDeleting && before.KnownDeletion(id)
	if !knownDrain {
		if err := r.c.RequireClusterDeletionAPI(ctx, id, opts); err != nil {
			resp.Diagnostics.AddError("Durable Cluster Deletion API Required", err.Error())
			return
		}
		// Without the parameter the panel leaves a reservation as it is: an IP the cluster was given
		// through reserved_ip_pool_id stays reserved, so a replacement can take it again. Sending
		// keepPublicIp=false would drop it, and the replacement's create would then be refused.
		del := r.c.DeleteCluster
		if data.KeepPublicIPOnDestroy.ValueBool() {
			del = r.c.DeleteClusterKeepingIP
		}
		if err := del(ctx, id, opts); err != nil {
			resp.Diagnostics.AddError("Unable to delete Kubernetes cluster", client.KuberErrorDetail(err))
			return
		}
	}

	// Delete is a synchronous soft-delete; confirm the cluster reads back DELETED
	// (or gone). Tolerate a few transient errors, then surface the real one
	// instead of spinning silently to the timeout (ADR-K5).
	var consecutiveErrs int
	var lastErr error
	for {
		cl, err := r.c.GetCluster(ctx, id, opts)
		switch {
		case err == nil:
			consecutiveErrs = 0
			if cl.ID != id {
				resp.Diagnostics.AddError("Cluster Identity Was Not Confirmed", "The deletion readback belongs to another canonical cluster; ownership is retained.")
				return
			}
			switch classifyDeletePoll(cl.Status) {
			case deletePollDone:
				if !cl.ConfirmedDeletion(id) {
					resp.Diagnostics.AddError("Cluster Deletion Is Unverified", "The cluster has no verified durable teardown proof. Its canonical identity is retained; retry with the matching backend after the known operation is reconciled.")
				}
				return
			case deletePollFailed:
				// The backend put the cluster in FAIL (e.g. its teardown finalizer
				// timed out). It is not gone and still reserves its name, so leave it
				// in state (do NOT RemoveResource) and surface the failure.
				resp.Diagnostics.AddError(
					"Kubernetes cluster teardown failed",
					fmt.Sprintf("Kubernetes cluster %d teardown failed — it is in FAILED state and still "+
						"reserves its name. Re-run `terraform destroy` to retry, or resolve it in the panel.", id),
				)
				return
			case deletePollPending:
				// DELETING (or a still-transitional status) — teardown is in progress;
				// keep polling until DELETED, FAIL, or the delete timeout.
			}
		case client.IsKuberNotFound(err):
			resp.Diagnostics.AddError("Cluster Absence Is Unverified", "A missing response does not confirm physical teardown; the canonical cluster remains managed: "+client.KuberErrorDetail(err))
			return
		default:
			consecutiveErrs++
			lastErr = err
			if consecutiveErrs > k8sMaxConsecutiveErrs {
				resp.Diagnostics.AddError("Unable to confirm cluster deletion",
					fmt.Sprintf("cluster %d: %s", id, client.KuberErrorDetail(err)))
				return
			}
		}
		select {
		case <-ctx.Done():
			msg := ctx.Err().Error()
			if lastErr != nil {
				msg = fmt.Sprintf("%s (last error: %s)", msg, lastErr.Error())
			}
			resp.Diagnostics.AddError("Kubernetes cluster did not finish deleting",
				fmt.Sprintf("cluster %d: %s", id, msg))
			return
		case <-time.After(k8sPollInterval):
		}
	}
}

// ---- ImportState ----

func (r *K8sClusterResource) ImportState(ctx context.Context, req resource.ImportStateRequest, resp *resource.ImportStateResponse) {
	id, region, projectTag, err := parseK8sImportID(req.ID)
	if err != nil {
		resp.Diagnostics.AddError(
			"Invalid Import ID",
			fmt.Sprintf("Expected a cluster ID or `{region}/{id}@{project_tag}`, got: %q\n\n"+
				"Examples:\n  terraform import prodata_kubernetes_cluster.example 42\n"+
				"  terraform import prodata_kubernetes_cluster.example UZ-5/42@my-project", req.ID),
		)
		return
	}
	if region == "" {
		region = r.c.Region
	}
	if projectTag == "" {
		projectTag = r.c.ProjectTag
	}
	tflog.Info(ctx, "Importing Kubernetes cluster", map[string]any{"id": id, "region": region, "project_tag": projectTag})
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("id"), id)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("region"), region)...)
	resp.Diagnostics.Append(resp.State.SetAttribute(ctx, path.Root("project_tag"), projectTag)...)
}

// ---- helpers ----

func (r *K8sClusterResource) resolveScope(region, projectTag types.String) (string, string) {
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

func (r *K8sClusterResource) optsFromState(region, projectTag types.String) *client.RequestOpts {
	opts := &client.RequestOpts{}
	if !region.IsNull() && !region.IsUnknown() && region.ValueString() != "" {
		opts.Region = region.ValueString()
	}
	if !projectTag.IsNull() && !projectTag.IsUnknown() && projectTag.ValueString() != "" {
		opts.ProjectTag = projectTag.ValueString()
	}
	return opts
}

// findClusterByName returns the non-DELETED cluster with the given name in the
// resolved scope, or nil if none exists. Used for create-time adopt-or-error, which
// branches on the returned cluster's Status (a DELETING or FAILED same-name cluster
// is reported differently from a live collision — see adoptConflictDiag).
func (r *K8sClusterResource) findClusterByName(ctx context.Context, name string, opts *client.RequestOpts) (*client.Cluster, error) {
	clusters, err := r.c.ListClusters(ctx, opts)
	if err != nil {
		return nil, err
	}
	want := strings.ToLower(name)
	for i := range clusters {
		if strings.ToLower(clusters[i].Name) == want && clusters[i].Status != client.ClusterStatusDeleted {
			return &clusters[i], nil
		}
	}
	return nil, nil
}

// adoptConflictDiag builds the (summary, detail) diagnostic for a same-named cluster
// found at create time, branching on its lifecycle status. A DELETING cluster's name
// frees up once teardown finishes, and a FAILED cluster keeps reserving its name
// until it is deleted — neither should be adopted via terraform import, so those get
// tailored guidance; any other (live) status is a genuine collision the user can
// import instead.
func adoptConflictDiag(existing *client.Cluster) (summary, detail string) {
	switch existing.Status {
	case client.ClusterStatusDeleting:
		return "A cluster with this name is still being deleted",
			fmt.Sprintf("a cluster named %q is still being deleted; wait for teardown to finish, then retry", existing.Name)
	case client.ClusterStatusFail:
		return "A cluster with this name exists in FAILED state",
			fmt.Sprintf("a cluster named %q exists in FAILED state; delete it before recreating", existing.Name)
	default:
		return "A cluster with this name already exists",
			fmt.Sprintf("Cluster %q already exists (id %d) in this region/project. Import it "+
				"(terraform import) or choose a different name.", existing.Name, existing.ID)
	}
}

// deletePollOutcome classifies one delete-time observation of a cluster's status
// (see classifyDeletePoll).
type deletePollOutcome int

const (
	// deletePollPending means teardown is still in progress — including the dedicated
	// DELETING state — so the caller keeps polling.
	deletePollPending deletePollOutcome = iota
	// deletePollDone means the cluster reads DELETED: teardown finished and the
	// destroy succeeded.
	deletePollDone
	// deletePollFailed means the cluster reads FAIL: teardown failed (e.g. the backend
	// finalizer timed out). The cluster still reserves its name and must be left in state.
	deletePollFailed
)

// classifyDeletePoll maps a cluster status observed while waiting out a delete to a
// deletePollOutcome. DELETING is the lingering async-teardown state and stays
// pending; only DELETED is success and only FAIL is a failure.
func classifyDeletePoll(status string) deletePollOutcome {
	switch status {
	case client.ClusterStatusDeleted:
		return deletePollDone
	case client.ClusterStatusFail:
		return deletePollFailed
	default:
		// NEW / PROCESSING / SUCCESS / DELETING — teardown not finished; keep polling.
		return deletePollPending
	}
}

// clusterUpgradeConverged reports whether an in-place version upgrade has settled:
// the cluster is SUCCESS, reports the requested version, and has no operation still
// in flight. It guards waitForClusterReady's upgrade mode against returning on the
// stale pre-upgrade SUCCESS snapshot before the control plane has rolled.
func clusterUpgradeConverged(cl *client.Cluster, wantVersion string) bool {
	return cl.Status == client.ClusterStatusSuccess && cl.KubeVersion == wantVersion && !cl.Blocked
}

// getClusterWithRetry reads a cluster, tolerating up to k8sMaxConsecutiveErrs
// transient errors so a post-mutation read-back is not derailed by a transient
// blip. Returns the last error if every attempt fails.
func (r *K8sClusterResource) getClusterWithRetry(ctx context.Context, id int64, opts *client.RequestOpts) (*client.Cluster, error) {
	var lastErr error
	for attempt := 0; ; attempt++ {
		cl, err := r.c.GetCluster(ctx, id, opts)
		if err == nil {
			return cl, nil
		}
		lastErr = err
		if attempt >= k8sMaxConsecutiveErrs {
			return nil, lastErr
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(k8sPollInterval):
		}
	}
}

// waitForClusterReady polls until the cluster reaches the desired state. In create
// mode (wantVersion == "") SUCCESS with a non-empty kubeconfig is success, with a
// bounded grace for the lazily-fetched kubeconfig (G5). In upgrade mode
// (wantVersion != "") it waits for the cluster to settle on the requested version
// (clusterUpgradeConverged). FAIL or DELETED is a terminal error. Tolerates up to
// k8sMaxConsecutiveErrs transient errors (ADR-K5).
//
// Newer panels do not put the kubeconfig on getCluster; it is fetched from their kubeconfig
// endpoint here (client.ClusterKubeconfig). The second result is that endpoint's last refusal
// when the wait ends without a kubeconfig; a refusal that waiting cannot change (no write
// access, say) ends the kubeconfig grace at once.
func (r *K8sClusterResource) waitForClusterReady(ctx context.Context, id int64, wantVersion string, opts *client.RequestOpts) (*client.Cluster, error, error) {
	var consecutiveErrs int
	var last *client.Cluster
	var kubeconfigDeadline time.Time
	var kubeconfigErr error

	for {
		cl, err := r.c.GetCluster(ctx, id, opts)
		switch {
		case err == nil:
			consecutiveErrs = 0
			last = cl
			tflog.Debug(ctx, "Polling cluster", map[string]any{"id": id, "status": cl.Status})
			switch cl.Status {
			case client.ClusterStatusSuccess:
				// Converged means create mode -> SUCCESS, or upgrade mode -> SUCCESS on
				// the requested version with no operation still in flight. Until then,
				// keep polling rather than return a stale pre-upgrade snapshot.
				if wantVersion == "" || clusterUpgradeConverged(cl, wantVersion) {
					if cl.Kubeconfig == "" {
						secret, kerr := r.c.ClusterKubeconfig(ctx, cl, opts)
						cl.Kubeconfig, kubeconfigErr = secret, kerr
						if kerr != nil && !client.IsKubeconfigNotReady(kerr) && !client.IsRetryableTransient(kerr) {
							return cl, kubeconfigErr, nil
						}
					}
					if cl.Kubeconfig != "" {
						return cl, nil, nil
					}
					// SUCCESS but the kubeconfig (and private key) are fetched lazily
					// server-side (G5) and can lag — also right after an upgrade rewrites
					// them. Give it a bounded grace, then accept SUCCESS rather than burn
					// the timeout (ADR-K3). The caller warns when it is still empty.
					if kubeconfigDeadline.IsZero() {
						kubeconfigDeadline = time.Now().Add(k8sKubeconfigGrace)
					} else if !time.Now().Before(kubeconfigDeadline) {
						return cl, kubeconfigErr, nil
					}
				}
			case client.ClusterStatusFail, client.ClusterStatusDeleted:
				return cl, nil, fmt.Errorf("terminal status %s", cl.Status)
			}
		case client.IsKuberNotFound(err):
			return last, nil, fmt.Errorf("cluster %d disappeared while waiting", id)
		default:
			consecutiveErrs++
			tflog.Warn(ctx, "Transient error polling cluster", map[string]any{
				"id": id, "error": err.Error(), "consecutive_errors": consecutiveErrs,
			})
			if consecutiveErrs > k8sMaxConsecutiveErrs {
				return last, nil, fmt.Errorf("polling failed after %d consecutive errors: %w", consecutiveErrs, err)
			}
		}

		select {
		case <-ctx.Done():
			return last, kubeconfigErr, ctx.Err()
		case <-time.After(r.clusterOperationPoll()):
		}
	}
}

// applyServerState writes server-owned fields from a Cluster onto the model.
// Write-once / RequiresReplace inputs the API does not echo back (public_key,
// ssh_access_enabled) are preserved from the existing model rather than
// overwritten. node_ip_range IS echoed (the backend may auto-allocate it), so it
// is read back here like any server-known value.
func (r *K8sClusterResource) applyServerState(ctx context.Context, m *K8sClusterModel, cl *client.Cluster, region, projectTag string) {
	m.ID = types.Int64Value(cl.ID)
	m.Region = types.StringValue(region)
	m.ProjectTag = types.StringValue(projectTag)
	m.Name = types.StringValue(cl.Name)
	m.KubernetesVersion = types.StringValue(cl.KubeVersion)
	m.HighAvailability = types.BoolValue(cl.IsHA)
	m.PublicEndpointEnabled = types.BoolValue(cl.IsPublic)
	m.PodCIDR = types.StringValue(cl.PodSubnet)
	// node_ip_range is now echoed by the API (the backend may auto-allocate it), so it
	// is read back like any server-known value rather than preserved write-once.
	m.NodeIPRange = types.StringValue(cl.NodeIPRange)

	m.APIEndpoint = tfutil.StringOrNull(cl.APIEndpoint)
	m.ClientVIP = tfutil.StringOrNull(cl.ClientVIP)
	m.KubeConfig, m.PrivateKeyEncoded = clusterCredentials(ctx, m.ExcludeCredentialsFromState, cl)
	m.SSHKeyEncoded = tfutil.StringOrNull(cl.SSHKeyEncoded) // the public half; not a secret
	m.Status = types.StringValue(cl.Status)
	m.Blocked = types.BoolValue(cl.Blocked)
	m.NodePoolCount = types.Int64Value(int64(cl.NodePoolCount))
	m.WorkerNodeCount = types.Int64Value(int64(cl.WorkerNodeCount))
	m.MasterNodeCount = types.Int64Value(int64(cl.MasterNodeCount))
	m.IPAddressesCount = types.Int64Value(cl.IPAddressesCount)
	m.DateCreated = tfutil.StringOrNull(cl.DateCreated)

	if cl.MasterNodeConfig != nil {
		m.MasterFlavorID = types.Int64Value(cl.MasterNodeConfig.ID)
	}
	if m.SelectedGatewayAtCreation.IsUnknown() {
		m.SelectedGatewayAtCreation = types.ObjectNull(k8sSelectedGatewayAttrTypes())
	}
	if m.KeepPublicIPOnDestroy.IsNull() || m.KeepPublicIPOnDestroy.IsUnknown() {
		m.KeepPublicIPOnDestroy = types.BoolValue(false)
	}
	if m.GatewaySelection.IsUnknown() {
		m.GatewaySelection = types.ObjectNull(k8sGatewaySelectionAttrTypes())
	}
}

// parseK8sImportID accepts a bare integer id or the composite
// "{region}/{id}@{project_tag}" form (ADR-K6). Region/project_tag are empty for
// the bare form so the caller applies provider defaults.
func parseK8sImportID(s string) (id int64, region, projectTag string, err error) {
	if strings.ContainsAny(s, "/@") {
		slash := strings.IndexByte(s, '/')
		at := strings.LastIndexByte(s, '@')
		if slash <= 0 || at <= slash+1 || at >= len(s)-1 {
			return 0, "", "", fmt.Errorf("malformed composite import id %q", s)
		}
		region = s[:slash]
		idStr := s[slash+1 : at]
		projectTag = s[at+1:]
		parsed, perr := strconv.ParseInt(idStr, 10, 64)
		if perr != nil {
			return 0, "", "", fmt.Errorf("id segment %q is not an integer", idStr)
		}
		return parsed, region, projectTag, nil
	}
	parsed, perr := strconv.ParseInt(s, 10, 64)
	if perr != nil {
		return 0, "", "", fmt.Errorf("%q is not an integer", s)
	}
	return parsed, "", "", nil
}

// valueOrDefault returns the string value or the fallback when null/empty.
func valueOrDefault(v types.String, fallback string) string {
	if v.IsNull() || v.IsUnknown() || v.ValueString() == "" {
		return fallback
	}
	return v.ValueString()
}
