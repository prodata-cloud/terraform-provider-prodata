package provider

import (
	"context"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"sync/atomic"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/knownvalue"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
	"github.com/hashicorp/terraform-plugin-testing/tfjsonpath"
)

const (
	lbCreateRoute = "POST /api/loadbalancer/createLoadbalancer"
	lbConfigRoute = "POST /api/loadbalancer/configureLoadbalancer/9" // 9: the first balancer of the panel
)

func lbASGHCL(asg int64, ports []int, arguments ...string) string {
	return lbHCL(fmt.Sprintf("asg_id = %d", asg), ports, arguments...)
}

// lbGroupState checks that the state has the auto scaling group and no VM of its own.
func lbGroupState(asg string) resource.TestCheckFunc {
	return resource.ComposeTestCheckFunc(
		resource.TestCheckResourceAttr(lbAddr, "backend_group.asg_id", asg),
		resource.TestCheckNoResourceAttr(lbAddr, "backend_group.vm_ids.#"),
		resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false"),
	)
}

// lbImportedGroup is lbGroupState of an import.
func lbImportedGroup(asg string) resource.ImportStateCheckFunc {
	return func(states []*terraform.InstanceState) error {
		if len(states) != 1 {
			return fmt.Errorf("%d resources imported", len(states))
		}
		attributes := states[0].Attributes
		if vms, ok := attributes["backend_group.vm_ids.#"]; ok || attributes["backend_group.asg_id"] != asg ||
			attributes["backend_selector_drift"] != "false" {
			return fmt.Errorf("imported asg_id %q, vm_ids.# %q, drift %q; want asg_id %s alone",
				attributes["backend_group.asg_id"], vms, attributes["backend_selector_drift"], asg)
		}
		return nil
	}
}

// holds checks the groups attached to the only load balancer and its machines.
func (p *lbPanel) holds(asgs []int64, guids ...string) resource.TestCheckFunc {
	return func(*terraform.State) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		b := p.balancer()
		got, _ := p.backends(b)
		slices.Sort(got)
		slices.Sort(guids)
		if !slices.Equal(b.asgs, asgs) || len(b.pools) != 0 || !slices.Equal(got, guids) {
			return fmt.Errorf("the panel has the groups %v, the pools %v and the backends %v; want %v and %v",
				b.asgs, b.pools, got, asgs, guids)
		}
		return nil
	}
}

// lbNotCreated expects that there is no load balancer in the panel nor in the state.
func lbNotCreated(t *testing.T, p *lbPanel, config string) resource.TestStep {
	return resource.TestStep{
		PreConfig: func() {
			p.do(func() {
				if len(p.balancers) != 0 {
					t.Errorf("%d load balancers were created", len(p.balancers))
				}
			})
		},
		Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
		ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, lbAddr)},
	}
}

// A load balancer of an auto scaling group is created with the group alone, and no change of the
// group's size, down to no machine at all, makes a difference in the plan.
func TestLbASGLocalTerraformFollowsTheGroup(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	group := p.addASG(61, "guid-1", "guid-2")
	config := lbConfig(p, lbASGHCL(61, []int{80}))
	// refresh reads the balancer of the group with these machines and expects an empty plan.
	refresh := func(status string, machines ...string) resource.TestStep {
		return resource.TestStep{
			PreConfig: func() {
				p.do(func() { group.machines, p.balancer().status = machines, status })
			},
			RefreshState: true,
			Check: resource.ComposeTestCheckFunc(lbGroupState("61"),
				resource.TestCheckResourceAttr(lbAddr, "status", status)),
		}
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, Check: resource.ComposeTestCheckFunc(lbGroupState("61"),
			resource.TestCheckResourceAttr(lbAddr, "status", "SUCCESS"),
			p.holds([]int64{61}, "guid-1", "guid-2"))},
		refresh(client.LbStatusProcessing, "guid-1", "guid-2", "guid-3"),
		refresh(client.LbStatusSuccess, "guid-1", "guid-2", "guid-3"),
		refresh(client.LbStatusSuccess),
		refresh(client.LbStatusSuccess, "guid-4"),
	}})
	sent := p.sent(lbCreateRoute)
	if len(sent) != 1 {
		t.Fatalf("%d create requests", len(sent))
	}
	if got := fmt.Sprint(sent[0]["backends"]); got != "[map[asgId:61]]" {
		t.Errorf("create backends = %s, want the group alone", got)
	}
	if _, ok := sent[0]["replaceBackendSelectors"]; ok {
		t.Errorf("a create asked to replace the backends: %v", sent[0])
	}
}

func TestLbASGLocalTerraformCreatesWithAGroupWithoutMachines(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: lbConfig(p, lbASGHCL(61, []int{80})), Check: resource.ComposeTestCheckFunc(lbGroupState("61"),
			resource.TestCheckResourceAttr(lbAddr, "status", "SUCCESS"), p.holds([]int64{61}))},
	}})
}

// What the panel refuses a create for reaches the user with the panel's code and text, and no load
// balancer is left.
func TestLbASGLocalTerraformRefusedCreate(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61)
	other := p.addASG(62)
	p.do(func() { other.network = lbOtherNetwork })
	config := func(asg int64) string { return lbConfig(p, lbASGHCL(asg, []int{80})) }
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(62), ExpectError: sgError("Unable to create load balancer", "api error [805]", lbForeignNetworkText)},
		lbNotCreated(t, p, config(62)),
		{Config: config(99), ExpectError: sgError("Unable to create load balancer", "api error [804]", "Auto Scaling Group 99 not found.")},
		lbNotCreated(t, p, config(99)),
		{PreConfig: func() {
			p.do(func() {
				p.refusals[lbCreateRoute] = []sgRefusal{{http.StatusForbidden, 714, "Access denied"}}
			})
		}, Config: config(61), ExpectError: sgError("Unable to create load balancer", "api error [714]", "Access denied")},
		lbNotCreated(t, p, config(61)),
	}})
}

// A panel that does not know an auto scaling group as a backend is said to be that, without advice
// about vm_ids.
func TestLbASGLocalTerraformOnAnOlderPanel(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.oldPanel = true
	config := lbConfig(p, lbASGHCL(61, []int{80}))
	// Anchored at the end: nothing follows the explanation.
	want := regexp.MustCompile(sgError("Unable to create load balancer",
		"api error [748]: the panel does not support an auto scaling group as a load balancer backend. Upgrade the panel.",
	).String() + `\s*$`)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ExpectError: want},
		lbNotCreated(t, p, config),
	}})
}

// backend_group names exactly one of vm_ids, node_pool_id and asg_id, and asg_id is positive.
func TestLbASGLocalTerraformRefusesInvalidSelectors(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	config := func(backends string) string { return lbConfig(p, lbHCL(backends, []int{80})) }
	refused := func(backends string, texts ...string) resource.TestStep {
		return resource.TestStep{Config: config(backends), ExpectError: sgError(texts...)}
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		refused(`asg_id = 61, vm_ids = ["guid-1"]`, "Exactly one of these attributes must be configured", "backend_group.asg_id"),
		refused(`asg_id = 61, node_pool_id = 7`, "Exactly one of these attributes must be configured", "backend_group.asg_id"),
		refused(``, "Exactly one of these attributes must be configured", "backend_group.asg_id"),
		refused(`asg_id = 0`, "backend_group.asg_id value must be at least 1"),
		refused(`asg_id = -1`, "backend_group.asg_id value must be at least 1"),
		{Config: config(`asg_id = 1`), PlanOnly: true, ExpectNonEmptyPlan: true},
	}})
	if changes := p.changes(); len(changes) != 0 {
		t.Errorf("a plan changed the panel: %v", changes)
	}
}

// The import of a load balancer with an auto scaling group records the group, not its machines.
func TestLbASGLocalTerraformImports(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, id string
		machines []string
	}{
		{"by id", "9", []string{"guid-1", "guid-2"}},
		{"by region, id and project", "TEST/9@chosen", []string{"guid-1", "guid-2"}},
		{"group without machines", "9", nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, tc.machines...)
			p.addBalancer(&lbBalancer{asgs: []int64{61}})
			config := lbConfig(p, lbASGHCL(61, []int{80}))
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config, ResourceName: lbAddr, ImportState: true, ImportStateId: tc.id, ImportStatePersist: true,
					ImportStateCheck: lbImportedGroup("61")},
				{Config: config, PlanOnly: true},
			}})
		})
	}
}

// A destroy that keeps the public IP asks for that and leaves the group as it is.
func TestLbASGLocalTerraformDestroyKeepsThePublicIP(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	group := p.addASG(61, "guid-1")
	config := lbConfig(p, lbASGHCL(61, []int{80}, "keep_public_ip_on_destroy = true"))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{Config: config, Destroy: true},
	}})
	want := []string{lbCreateRoute, "POST /api/loadbalancer/deleteLoadbalancer/9?keepPublicIp=true"}
	if got := p.changes(); !slices.Equal(got, want) {
		t.Errorf("changes %v, want %v", got, want)
	}
	p.do(func() {
		if len(p.alive()) != 0 || p.groups[61] != group || !slices.Equal(group.machines, []string{"guid-1"}) {
			t.Errorf("balancers %d, group %+v", len(p.alive()), group)
		}
	})
}

// lbOldStateServer gives Terraform, while old is set, the state of a load balancer as a provider
// without asg_id and backend_selector_drift writes it: without the two.
type lbOldStateServer struct {
	tfprotov6.ProviderServer
	old     *atomic.Bool
	removed *atomic.Int64 // values taken out
}

func (s lbOldStateServer) ApplyResourceChange(ctx context.Context, req *tfprotov6.ApplyResourceChangeRequest) (*tfprotov6.ApplyResourceChangeResponse, error) {
	resp, err := s.ProviderServer.ApplyResourceChange(ctx, req)
	if err == nil && req.TypeName == "prodata_lb" {
		resp.NewState, err = s.strip(ctx, resp.NewState)
	}
	return resp, err
}

func (s lbOldStateServer) ReadResource(ctx context.Context, req *tfprotov6.ReadResourceRequest) (*tfprotov6.ReadResourceResponse, error) {
	resp, err := s.ProviderServer.ReadResource(ctx, req)
	if err == nil && req.TypeName == "prodata_lb" {
		resp.NewState, err = s.strip(ctx, resp.NewState)
	}
	return resp, err
}

func (s lbOldStateServer) strip(ctx context.Context, state *tfprotov6.DynamicValue) (*tfprotov6.DynamicValue, error) {
	if !s.old.Load() || state == nil {
		return state, nil
	}
	schemas, err := s.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		return nil, err
	}
	typ := schemas.ResourceSchemas["prodata_lb"].ValueType()
	value, err := state.Unmarshal(typ)
	if err != nil {
		return nil, err
	}
	added := []*tftypes.AttributePath{
		tftypes.NewAttributePath().WithAttributeName("backend_selector_drift"),
		tftypes.NewAttributePath().WithAttributeName("backend_group").WithAttributeName("asg_id"),
	}
	value, err = tftypes.Transform(value, func(at *tftypes.AttributePath, v tftypes.Value) (tftypes.Value, error) {
		if v.IsNull() || !slices.ContainsFunc(added, at.Equal) {
			return v, nil
		}
		s.removed.Add(1)
		return tftypes.NewValue(v.Type(), nil), nil
	})
	if err != nil {
		return nil, err
	}
	stripped, err := tfprotov6.NewDynamicValue(typ, value)
	return &stripped, err
}

// lbOldStateTest runs test with the two new attributes taken out of the state while old is set, which
// it is at the start.
func lbOldStateTest(t *testing.T, old *atomic.Bool, test resource.TestCase) {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	var removed atomic.Int64
	old.Store(true)
	factory := testAccProtoV6ProviderFactories["prodata"]
	test.ProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
		"prodata": func() (tfprotov6.ProviderServer, error) {
			server, err := factory()
			return lbOldStateServer{server, old, &removed}, err
		},
	}
	resource.UnitTest(t, test)
	if removed.Load() == 0 {
		t.Error("nothing was taken out of the state: the test proves nothing")
	}
}

// The state written before asg_id existed plans nothing: a balancer of VMs, one of a node pool, and
// one of VMs of which one is a member of an auto scaling group that is not attached.
func TestLbLocalTerraformStateWithoutASGAttributesPlansNothing(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name, backends string
		prepare        func(p *lbPanel)
		check          resource.TestCheckFunc
	}{
		{"vm_ids", `vm_ids = ["guid-1", "guid-2"]`, func(*lbPanel) {},
			resource.TestCheckResourceAttr(lbAddr, "backend_group.vm_ids.#", "2")},
		{"node_pool_id", `node_pool_id = 7`, func(p *lbPanel) { p.do(func() { p.pools[7] = []string{"guid-n"} }) },
			resource.TestCheckResourceAttr(lbAddr, "backend_group.node_pool_id", "7")},
		{"vm_ids with a member of a group", `vm_ids = ["guid-1", "guid-m"]`, func(p *lbPanel) { p.addASG(61, "guid-m") },
			resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(lbAddr, "backend_group.vm_ids.#", "2"),
				resource.TestCheckTypeSetElemAttr(lbAddr, "backend_group.vm_ids.*", "guid-m"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			tc.prepare(p)
			config := lbConfig(p, lbHCL(tc.backends, []int{80}))
			var old atomic.Bool
			lbOldStateTest(t, &old, resource.TestCase{Steps: []resource.TestStep{
				{Config: config, Check: resource.TestCheckNoResourceAttr(lbAddr, "backend_selector_drift")},
				// The first plan of a PlanOnly step does not refresh: it is the plan from the state as it is.
				{PreConfig: func() { old.Store(false) }, Config: config, PlanOnly: true},
				{RefreshState: true, Check: resource.ComposeTestCheckFunc(tc.check,
					resource.TestCheckNoResourceAttr(lbAddr, "backend_group.asg_id"))},
			}})
			if sent := p.sent("POST /api/loadbalancer/configureLoadbalancer"); len(sent) != 0 {
				t.Errorf("the load balancer was changed: %v", sent)
			}
		})
	}
}

// A change planned from such a state without a refresh, which is what would have filled the new
// attributes in, is applied all the same.
func TestLbLocalTerraformStateWithoutASGAttributesTakesAChange(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	config := func(ports ...int) string { return lbConfig(p, lbHCL(`vm_ids = ["guid-1"]`, ports)) }
	var old atomic.Bool
	lbOldStateTest(t, &old, resource.TestCase{
		AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: config(80)},
			{PreConfig: func() { old.Store(false) }, Config: config(80, 443), ConfigPlanChecks: lbUpdate(),
				Check: resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false")},
		},
	})
}

// A change of the settings that the running load balancer does not have, planned from such a state
// without a refresh, is recorded and the load balancer is not configured. A change that replaces it
// still does.
func TestLbLocalTerraformStateWithoutASGAttributesRecordsSettings(t *testing.T) {
	t.Parallel()
	const vms, pool = `vm_ids = ["guid-1"]`, `node_pool_id = 7`
	const timeouts = `timeouts = { update = "30m" }`
	for _, tc := range []struct {
		name, backends, before, after string
		status                        string // of the load balancer when the state was written
		replaced                      bool
		attribute, value              string // what the state has after the apply
	}{
		{"vm_ids, keep_public_ip_on_destroy", vms, "", "keep_public_ip_on_destroy = true",
			client.LbStatusSuccess, false, "keep_public_ip_on_destroy", "true"},
		{"vm_ids, timeouts", vms, "", timeouts, client.LbStatusSuccess, false, "timeouts.update", "30m"},
		{"node_pool_id, timeouts", pool, "", timeouts, client.LbStatusSuccess, false, "timeouts.update", "30m"},
		{"vm_ids, reserved_ip_pool_id", vms, "", "reserved_ip_pool_id = 5",
			client.LbStatusSuccess, false, "reserved_ip_pool_id", "5"},
		{"vm_ids, timeouts, not settled", vms, "", timeouts, client.LbStatusProcessing, false, "timeouts.update", "30m"},
		{"node_pool_id, timeouts, failed", pool, "", timeouts, client.LbStatusFail, false, "timeouts.update", "30m"},
		{"vm_ids, another reserved_ip_pool_id", vms, "reserved_ip_pool_id = 5", "reserved_ip_pool_id = 6",
			client.LbStatusSuccess, true, "reserved_ip_pool_id", "6"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.do(func() { p.pools[7] = []string{"guid-n"} })
			config := func(argument string) string { return lbConfig(p, lbHCL(tc.backends, []int{80}, argument)) }
			var old atomic.Bool

			steps := []resource.TestStep{{Config: config(tc.before)}}
			if tc.status != client.LbStatusSuccess {
				steps = append(steps, resource.TestStep{
					PreConfig:    func() { p.do(func() { p.balancer().status = tc.status }) },
					RefreshState: true,
					Check:        resource.TestCheckResourceAttr(lbAddr, "status", tc.status),
				})
			}
			change := resource.TestStep{
				PreConfig: func() { old.Store(false) }, Config: config(tc.after), ConfigPlanChecks: lbUpdate(),
				Check: resource.ComposeTestCheckFunc(
					func(*terraform.State) error {
						if sent := p.sent(lbConfigRoute); len(sent) != 0 {
							return fmt.Errorf("the load balancer was configured: %v", sent)
						}
						return nil
					},
					resource.TestCheckResourceAttr(lbAddr, tc.attribute, tc.value),
					resource.TestCheckResourceAttr(lbAddr, "status", tc.status),
					// As planned: the state still has none, and the next refresh fills it in.
					resource.TestCheckNoResourceAttr(lbAddr, "backend_selector_drift"),
				),
			}
			if tc.replaced {
				change.ConfigPlanChecks = resource.ConfigPlanChecks{
					PreApply: sgActions(plancheck.ResourceActionDestroyBeforeCreate, lbAddr),
				}
				change.Check = resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(lbAddr, tc.attribute, tc.value),
					resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false"),
				)
			}
			steps = append(steps, change, resource.TestStep{
				RefreshState: true,
				Check:        resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false"),
			})

			lbOldStateTest(t, &old, resource.TestCase{
				AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
				Steps:                steps,
			})
			for _, line := range p.changes() {
				if strings.Contains(line, "configureLoadbalancer") {
					t.Errorf("the load balancer was configured: %s", line)
				}
			}
		})
	}
}

// lbKept checks that the load balancer keeps the id and the addresses it had at the first such
// check: it was changed, not replaced.
func lbKept() resource.TestCheckFunc {
	var first string
	return func(state *terraform.State) error {
		rs, ok := state.RootModule().Resources[lbAddr]
		if !ok {
			return fmt.Errorf("%s is not in the state", lbAddr)
		}
		a := rs.Primary.Attributes
		if a["id"] == "" || a["public_ip"] == "" || a["private_ip"] == "" {
			return fmt.Errorf("id %q, public_ip %q, private_ip %q", a["id"], a["public_ip"], a["private_ip"])
		}
		got := a["id"] + " " + a["public_ip"] + " " + a["private_ip"]
		if first == "" {
			first = got
		}
		if got != first {
			return fmt.Errorf("the load balancer is %s, was %s", got, first)
		}
		return nil
	}
}

// configured checks the configures sent so far: their number, and the backends of the last one with
// whether it asked to replace the groups.
func (p *lbPanel) configured(number int, backends string, replace bool) resource.TestCheckFunc {
	return func(*terraform.State) error {
		sent := p.sent(lbConfigRoute)
		if len(sent) != number {
			return fmt.Errorf("%d configure requests, want %d", len(sent), number)
		}
		last := sent[number-1]
		_, asked := last["replaceBackendSelectors"]
		if got := fmt.Sprint(last["backends"]); got != backends || asked != replace ||
			(replace && last["replaceBackendSelectors"] != true) {
			return fmt.Errorf("configure backends %s, replaceBackendSelectors %v; want %s, %t",
				got, last["replaceBackendSelectors"], backends, replace)
		}
		return nil
	}
}

// lbUnchanged expects that the state still has what config says: the plan made from it as it is
// recorded, and then from the panel, is empty.
func lbUnchanged(config string) resource.TestStep {
	return resource.TestStep{Config: config, PlanOnly: true}
}

// lbStillPlanned expects that config still differs from the state by an update.
func lbStillPlanned(config string, checks ...plancheck.PlanCheck) resource.TestStep {
	return resource.TestStep{
		Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
		ConfigPlanChecks: resource.ConfigPlanChecks{
			PostApplyPostRefresh: append(sgActions(plancheck.ResourceActionUpdate, lbAddr), checks...),
		},
	}
}

func lbPlansGroup(asg int64) plancheck.PlanCheck {
	return plancheck.ExpectKnownValue(lbAddr, tfjsonpath.New("backend_group").AtMapKey("asg_id"), knownvalue.Int64Exact(asg))
}

// VMs, one auto scaling group and another one are changed into each other in place.
func TestLbASGLocalTerraformChangesTheBackendInPlace(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1", "guid-2")
	p.addASG(62, "guid-3")
	vms := lbConfig(p, lbHCL(`vm_ids = ["guid-a", "guid-b"]`, []int{80}))
	group := func(asg int64) string { return lbConfig(p, lbASGHCL(asg, []int{80})) }
	one := lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}))
	kept := lbKept()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: vms, Check: kept},
		{Config: group(61), ConfigPlanChecks: lbUpdate(), Check: resource.ComposeTestCheckFunc(kept, lbGroupState("61"),
			p.configured(1, "[map[asgId:61]]", true), p.holds([]int64{61}, "guid-1", "guid-2"))},
		{Config: group(62), ConfigPlanChecks: lbUpdate(), Check: resource.ComposeTestCheckFunc(kept, lbGroupState("62"),
			p.configured(2, "[map[asgId:62]]", true), p.holds([]int64{62}, "guid-3"))},
		{Config: one, ConfigPlanChecks: lbUpdate(), Check: resource.ComposeTestCheckFunc(kept,
			resource.TestCheckNoResourceAttr(lbAddr, "backend_group.asg_id"),
			resource.TestCheckResourceAttr(lbAddr, "backend_group.vm_ids.#", "1"),
			p.configured(3, "[map[userVmId:guid-v]]", true), p.holds(nil, "guid-v"))},
	}})
}

// A group on another network is refused, and the one before stays in the panel and in the state.
func TestLbASGLocalTerraformRefusedChangeOfGroup(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	other := p.addASG(62)
	p.do(func() { other.network = lbOtherNetwork })
	config := func(asg int64) string { return lbConfig(p, lbASGHCL(asg, []int{80})) }
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(61)},
		{Config: config(62), ExpectError: sgError("Unable to update load balancer", "api error [805]", lbForeignNetworkText)},
		{PreConfig: func() {
			p.do(func() {
				if b := p.balancer(); !slices.Equal(b.asgs, []int64{61}) {
					t.Errorf("attached %v, want 61", b.asgs)
				}
			})
		}, Config: config(61), PlanOnly: true},
		lbStillPlanned(config(62), lbPlansGroup(62)),
	}})
}

// What was added to the load balancer in the panel is planned away and removed by the apply.
func TestLbASGLocalTerraformRemovesBackendsAddedOutside(t *testing.T) {
	t.Parallel()
	attach := func(asg int64) func(*lbPanel, *lbBalancer) {
		return func(_ *lbPanel, b *lbBalancer) { b.asgs = append(b.asgs, asg) }
	}
	pool := func(p *lbPanel, b *lbBalancer) {
		p.pools[7] = nil
		b.pools = []int64{7}
	}
	const vms, group = `vm_ids = ["guid-v"]`, `asg_id = 61`
	for _, tc := range []struct {
		name, backends string
		add            func(*lbPanel, *lbBalancer)
		asgs           []int64
		guids          []string
	}{
		{"a VM next to a group", group, func(_ *lbPanel, b *lbBalancer) { b.vms = []string{"guid-x"} }, []int64{61}, []string{"guid-1", "guid-2"}},
		{"a group next to VMs", vms, attach(62), nil, []string{"guid-v"}},
		{"a group without machines next to VMs", vms, attach(63), nil, []string{"guid-v"}},
		{"a pool without nodes next to VMs", vms, pool, nil, []string{"guid-v"}},
		{"a second group", group, attach(62), []int64{61}, []string{"guid-1", "guid-2"}},
		{"a pool without nodes next to a group", group, pool, []int64{61}, []string{"guid-1", "guid-2"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1", "guid-2")
			p.addASG(62, "guid-3")
			p.addASG(63)
			config := lbConfig(p, lbHCL(tc.backends, []int{80}))
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config},
				{PreConfig: func() { p.do(func() { tc.add(p, p.balancer()) }) }, Config: config,
					ConfigPlanChecks: lbUpdate(),
					Check: resource.ComposeTestCheckFunc(p.holds(tc.asgs, tc.guids...),
						resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false"))},
			}})
		})
	}
}

// A group that was detached in the panel is attached again.
func TestLbASGLocalTerraformAttachesADetachedGroupAgain(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	config := lbConfig(p, lbASGHCL(61, []int{80}))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: func() { p.do(func() { p.balancer().asgs = nil }) }, Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: append(sgActions(plancheck.ResourceActionUpdate, lbAddr), lbPlansGroup(61)),
			},
			Check: resource.ComposeTestCheckFunc(lbGroupState("61"), p.holds([]int64{61}, "guid-1"))},
	}})
}

// A deleted group leaves the load balancer in the state: the refusal of the apply does not read as
// the balancer being gone, and another backend is set on the same one.
func TestLbASGLocalTerraformDeletedGroup(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	group := lbConfig(p, lbASGHCL(61, []int{80}))
	vms := lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}))
	kept := lbKept()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: group, Check: kept},
		{PreConfig: func() { p.do(func() { p.deleteASG(61) }) }, Config: group,
			ExpectError: sgError("Unable to update load balancer", "api error [804]", "Auto Scaling Group 61 not found.")},
		{Config: vms, ConfigPlanChecks: lbUpdate(), Check: resource.ComposeTestCheckFunc(kept, p.holds(nil, "guid-v"))},
	}})
}

// A balancer of VMs that the panel now feeds from a node pool alone is replaced by the balancer of
// that pool: it was not created for a pool, and configuring it cannot make it one.
func TestLbASGLocalTerraformNodePoolOverAFrontendBalancer(t *testing.T) {
	t.Parallel()
	replaced := resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionDestroyBeforeCreate, lbAddr)}
	t.Run("changed in the panel", func(t *testing.T) {
		t.Parallel()
		p := newLbPanel(t)
		p.do(func() { p.pools[7] = []string{"guid-n"} })
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}))},
			{PreConfig: func() { p.do(func() { b := p.balancer(); b.vms, b.pools = nil, []int64{7} }) },
				Config: lbConfig(p, lbHCL(`node_pool_id = 7`, []int{80})), ConfigPlanChecks: replaced,
				Check: resource.TestCheckResourceAttr(lbAddr, "source", client.LbSourceCCM)},
		}})
		if sent := p.sent(lbConfigRoute); len(sent) != 0 {
			t.Errorf("the panel was asked to change the load balancer: %v", sent)
		}
	})
	t.Run("imported", func(t *testing.T) {
		t.Parallel()
		p := newLbPanel(t)
		p.do(func() { p.pools[7] = []string{"guid-n"} })
		p.addBalancer(&lbBalancer{pools: []int64{7}})
		config := lbConfig(p, lbHCL(`node_pool_id = 7`, []int{80}))
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config, ResourceName: lbAddr, ImportState: true, ImportStateId: "9", ImportStatePersist: true},
			{Config: config, ConfigPlanChecks: replaced,
				Check: resource.TestCheckResourceAttr(lbAddr, "source", client.LbSourceCCM)},
		}})
	})
}

const lbIgnoreBackends = "lifecycle { ignore_changes = [backend_group] }"

// lbUndescribed is what the panel can add to a balancer of VMs so that backend_group in the state
// names no single backend: both asg_id and vm_ids, or none of the three.
var lbUndescribed = []struct {
	name string
	add  func(p *lbPanel, b *lbBalancer)
}{
	{"a group next to VMs", func(_ *lbPanel, b *lbBalancer) { b.asgs = []int64{61} }},
	{"a node pool alone", func(p *lbPanel, b *lbBalancer) {
		p.pools[7] = nil
		b.vms, b.pools = nil, []int64{7}
	}},
}

func lbUndescribedError() *regexp.Regexp {
	return sgError("backend_group does not describe the backends in the panel",
		"the panel has backends on this load balancer that the configuration does not describe",
		"Remove backend_group from ignore_changes and set exactly one of the three")
}

// lbRenamed is config with another name of the load balancer.
func lbRenamed(config string) string { return strings.Replace(config, `"web"`, `"renamed"`, 1) }

// lbRecorded checks the name and the only port in the state that a plan starts from.
type lbRecorded struct {
	name string
	port int
}

func (c lbRecorded) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	want := fmt.Sprintf("%s [map[port:%d target_port:8080]]", c.name, c.port)
	for _, change := range req.Plan.ResourceChanges {
		if change.Address != lbAddr {
			continue
		}
		before, _ := change.Change.Before.(map[string]any)
		if got := fmt.Sprintf("%v %v", before["name"], before["port"]); got != want {
			resp.Error = fmt.Errorf("the state has %s, want %s", got, want)
		}
		return
	}
	resp.Error = fmt.Errorf("%s is not in the plan", lbAddr)
}

// With ignore_changes on backend_group, a change in place of a load balancer whose block names no
// single backend is planned, and refused by the apply before the panel is asked to make it.
func TestLbASGLocalTerraformIgnoredBackendsRefuseAChange(t *testing.T) {
	t.Parallel()
	for _, tc := range lbUndescribed {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := func(port int) string {
				return lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{port}, lbIgnoreBackends))
			}
			changed := lbRenamed(config(443))
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(80)},
				{PreConfig: func() { p.do(func() { tc.add(p, p.balancer()) }) }, Config: changed,
					ConfigPlanChecks: lbUpdate(), ExpectError: lbUndescribedError()},
				// The state has none of what was not applied: the plan made from it as it is, which comes
				// first, still starts from the old name and port.
				{Config: changed, PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPreRefresh:  []plancheck.PlanCheck{lbRecorded{"web", 80}},
					PostApplyPostRefresh: sgActions(plancheck.ResourceActionUpdate, lbAddr),
				}},
				{Config: config(80), Destroy: true},
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 0 {
				t.Errorf("the panel was asked to change the load balancer: %v", sent)
			}
		})
	}
}

// ignore_changes on one attribute of backend_group leaves the planned block with that attribute from
// the state and the others from the configuration. When that names no single backend, the apply is
// refused with the same explanation.
func TestLbASGLocalTerraformIgnoredBackendAttributeRefusesAChange(t *testing.T) {
	t.Parallel()
	const vms, group = `vm_ids = ["guid-v"]`, `asg_id = 61`
	moved := func(_ *lbPanel, b *lbBalancer) { b.vms, b.asgs = nil, []int64{61} }
	for _, tc := range []struct {
		name, ignored string
		inPanel       func(p *lbPanel, b *lbBalancer) // nil: nothing changes in the panel
		backends      string                          // configured at the change
		rename        bool
	}{
		{"vm_ids ignored, moved to a group in the panel", "vm_ids", moved, vms, true},
		{"asg_id ignored, moved to a group in the panel", "asg_id", moved, vms, true},
		{"vm_ids ignored, switched to asg_id", "vm_ids", nil, group, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := func(backends string) string {
				return lbConfig(p, lbHCL(backends, []int{80},
					"lifecycle { ignore_changes = [backend_group."+tc.ignored+"] }"))
			}
			changed := config(tc.backends)
			if tc.rename {
				changed = lbRenamed(changed)
			}
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(vms)},
				{PreConfig: func() {
					if tc.inPanel != nil {
						p.do(func() { tc.inPanel(p, p.balancer()) })
					}
				}, Config: changed, ConfigPlanChecks: lbUpdate(), ExpectError: lbUndescribedError()},
				{Config: changed, PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: resource.ConfigPlanChecks{
					PostApplyPreRefresh:  []plancheck.PlanCheck{lbRecorded{"web", 80}},
					PostApplyPostRefresh: sgActions(plancheck.ResourceActionUpdate, lbAddr),
				}},
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 0 {
				t.Errorf("the panel was asked to change the load balancer: %v", sent)
			}
		})
	}
}

// A destroy sends no backends, so it is not refused, whatever else the configuration changes.
func TestLbASGLocalTerraformIgnoredBackendsDestroyWithAChange(t *testing.T) {
	t.Parallel()
	for _, tc := range lbUndescribed {
		for _, change := range []struct {
			name    string
			port    int
			changed func(config string) string
		}{
			{"a new name", 80, lbRenamed},
			{"a new port", 443, func(config string) string { return config }},
		} {
			t.Run(tc.name+", "+change.name, func(t *testing.T) {
				t.Parallel()
				p := newLbPanel(t)
				p.addASG(61, "guid-1")
				config := func(port int) string {
					return lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{port}, lbIgnoreBackends))
				}
				sgTest(t, resource.TestCase{Steps: []resource.TestStep{
					{Config: config(80)},
					{PreConfig: func() { p.do(func() { tc.add(p, p.balancer()) }) },
						Config: change.changed(config(change.port)), Destroy: true},
				}})
				p.do(func() {
					if len(p.alive()) != 0 {
						t.Errorf("%d load balancers were not destroyed", len(p.alive()))
					}
				})
				if sent := p.sent(lbConfigRoute); len(sent) != 0 {
					t.Errorf("the panel was asked to change the load balancer: %v", sent)
				}
			})
		}
	}
}

// A replacement is created with what the configuration says, so it is not refused either.
func TestLbASGLocalTerraformIgnoredBackendsReplaceTriggeredWithAChange(t *testing.T) {
	t.Parallel()
	const lifecycle = `lifecycle {
    ignore_changes       = [backend_group]
    replace_triggered_by = [terraform_data.version]
  }`
	for _, tc := range lbUndescribed {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := func(version int) string {
				return lbConfig(p, fmt.Sprintf("resource \"terraform_data\" \"version\" {\n  input = %d\n}\n", version),
					lbHCL(`vm_ids = ["guid-v"]`, []int{80}, lifecycle))
			}
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(1)},
				{PreConfig: func() { p.do(func() { tc.add(p, p.balancer()) }) }, Config: lbRenamed(config(2)),
					ConfigPlanChecks: resource.ConfigPlanChecks{
						PreApply: sgActions(plancheck.ResourceActionDestroyBeforeCreate, lbAddr),
					},
					Check: resource.ComposeTestCheckFunc(p.holds(nil, "guid-v"),
						resource.TestCheckResourceAttr(lbAddr, "name", "renamed"),
						resource.TestCheckResourceAttr(lbAddr, "backend_group.vm_ids.#", "1"),
						resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "false"))},
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 0 {
				t.Errorf("the panel was asked to change the load balancer: %v", sent)
			}
		})
	}
}

// lbDevProvider builds the provider of this code and returns the Terraform CLI configuration that
// makes it the one in use: for what the test framework has no step for, as apply -replace.
func lbDevProvider(t *testing.T) string {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	dir := t.TempDir()
	build := exec.Command("go", "build", "-o", filepath.Join(dir, "terraform-provider-prodata"), "../..")
	if output, err := build.CombinedOutput(); err != nil {
		t.Fatalf("build provider: %v\n%s", err, output)
	}
	cliConfig := filepath.Join(dir, "terraformrc")
	content := fmt.Sprintf("provider_installation {\n  dev_overrides {\n    \"prodata/prodata\" = %q\n  }\n  direct {}\n}\n", dir)
	if err := os.WriteFile(cliConfig, []byte(content), 0600); err != nil {
		t.Fatal(err)
	}
	return cliConfig
}

func TestLbASGLocalTerraformIgnoredBackendsReplaceOnRequestWithAChange(t *testing.T) {
	t.Parallel()
	cliConfig := lbDevProvider(t)
	for _, tc := range lbUndescribed {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := "terraform {\n  required_providers {\n    prodata = { source = \"prodata/prodata\" }\n  }\n}\n" +
				lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}, lbIgnoreBackends))
			dir := t.TempDir()
			run := func(config string, args ...string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(dir, "main.tf"), []byte(config), 0600); err != nil {
					t.Fatal(err)
				}
				cmd := exec.Command("terraform", append(args, "-input=false", "-no-color")...)
				cmd.Dir = dir
				cmd.Env = append(os.Environ(), "TF_CLI_CONFIG_FILE="+cliConfig, "TF_IN_AUTOMATION=1")
				if output, err := cmd.CombinedOutput(); err != nil {
					t.Fatalf("terraform %v: %v\n%s", args, err, output)
				}
			}
			run(config, "apply", "-auto-approve")
			p.do(func() { tc.add(p, p.balancer()) })
			run(lbRenamed(config), "apply", "-auto-approve", "-replace="+lbAddr)
			run(lbRenamed(config), "plan", "-detailed-exitcode")

			if err := p.holds(nil, "guid-v")(nil); err != nil {
				t.Error(err)
			}
			p.do(func() {
				if got := p.balancer().name; got != "renamed" {
					t.Errorf("the replacement is named %q", got)
				}
			})
			want := []string{lbCreateRoute, "POST /api/loadbalancer/deleteLoadbalancer/9", lbCreateRoute}
			if got := p.changes(); !slices.Equal(got, want) {
				t.Errorf("changes %v, want %v", got, want)
			}
		})
	}
}

// Without a change to send, such a plan is empty, and settings that are only recorded are recorded.
func TestLbASGLocalTerraformIgnoredBackendsPlanNothingByThemselves(t *testing.T) {
	t.Parallel()
	for _, tc := range lbUndescribed {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := func(arguments ...string) string {
				return lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}, append(arguments, lbIgnoreBackends)...))
			}
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config()},
				{PreConfig: func() { p.do(func() { tc.add(p, p.balancer()) }) }, Config: config(), PlanOnly: true},
				{Config: config("keep_public_ip_on_destroy = true"), ConfigPlanChecks: lbUpdate(),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttr(lbAddr, "keep_public_ip_on_destroy", "true"),
						resource.TestCheckResourceAttr(lbAddr, "backend_selector_drift", "true"))},
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 0 {
				t.Errorf("the panel was asked to change the load balancer: %v", sent)
			}
		})
	}
}

// A change with a value known only at apply is refused then too, and a replacement is planned as
// before.
func TestLbASGLocalTerraformIgnoredBackendsUnknownValuesAndReplacement(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	config := func(description string, pool int) string {
		return lbConfig(p, fmt.Sprintf("resource \"terraform_data\" \"description\" {\n  input = %q\n}\n", description),
			lbHCL(`vm_ids = ["guid-v"]`, []int{80}, "description = terraform_data.description.output",
				fmt.Sprintf("reserved_ip_pool_id = %d", pool), lbIgnoreBackends))
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config("before", 5)},
		// The description is not known at the first plan, only when the apply reaches the balancer.
		{PreConfig: func() { p.do(func() { p.balancer().asgs = []int64{61} }) }, Config: config("after", 5),
			ExpectError: lbUndescribedError()},
		{Config: config("later", 5), PlanOnly: true, ExpectNonEmptyPlan: true},
		// terraform_data already holds "after", so the description is known.
		{Config: config("after", 6), PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPostRefresh: sgActions(plancheck.ResourceActionDestroyBeforeCreate, lbAddr),
			}},
		{Config: config("before", 5), Destroy: true},
	}})
	if sent := p.sent(lbConfigRoute); len(sent) != 0 {
		t.Errorf("the panel was asked to change the load balancer: %v", sent)
	}
}

// A panel that does not confirm that it replaces the backends is not asked to change a load balancer
// with an auto scaling group.
func TestLbASGLocalTerraformNeedsAPanelThatReplaces(t *testing.T) {
	t.Parallel()
	const vms, group = `vm_ids = ["guid-v"]`, `asg_id = 61`
	for _, tc := range []struct {
		name, before, after string
		ports               []int
	}{
		{"VMs to a group", vms, group, []int{80}},
		{"a group to VMs", group, vms, []int{80}},
		{"one group to another", group, `asg_id = 62`, []int{80}},
		{"a port of a balancer of a group", group, group, []int{80, 443}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.noContract = true
			p.addASG(61, "guid-1")
			p.addASG(62, "guid-2")
			before := lbConfig(p, lbHCL(tc.before, []int{80}))
			after := lbConfig(p, lbHCL(tc.after, tc.ports))
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: before},
				{Config: after, ExpectError: sgError("The panel did not confirm backend replacement",
					"The load balancer was not changed. A load balancer with an auto scaling group is updated together",
					"with its complete set of backends, and this panel does not report that it can replace them.",
					"Upgrade the panel, then run terraform apply again.")},
				lbUnchanged(before),
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 0 {
				t.Errorf("the panel was asked to change the load balancer: %v", sent)
			}
		})
	}
}

// The same panel changes a balancer of VMs as before.
func TestLbASGLocalTerraformOlderPanelChangesVMs(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.noContract = true
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: lbConfig(p, lbHCL(`vm_ids = ["guid-1"]`, []int{80}))},
		{Config: lbConfig(p, lbHCL(`vm_ids = ["guid-2", "guid-3"]`, []int{80, 443})), ConfigPlanChecks: lbUpdate(),
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(lbAddr, "port.#", "2"),
				resource.TestCheckResourceAttr(lbAddr, "backend_group.vm_ids.#", "2"),
				p.holds(nil, "guid-2", "guid-3"),
				p.configured(1, "[map[userVmId:guid-2] map[userVmId:guid-3]]", false))},
	}})
}

// PROXY protocol and a reserved public IP work with a group, and a change keeps the group.
func TestLbASGLocalTerraformProxyProtocolAndReservedIP(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	config := func(proxy bool) string {
		return lbConfig(p, lbASGHCL(61, []int{80}, fmt.Sprintf("proxy_protocol = %t", proxy), "reserved_ip_pool_id = 5"))
	}
	kept := lbKept()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(true), Check: resource.ComposeTestCheckFunc(kept, lbGroupState("61"),
			resource.TestCheckResourceAttr(lbAddr, "proxy_protocol", "true"))},
		{Config: config(false), ConfigPlanChecks: lbUpdate(), Check: resource.ComposeTestCheckFunc(kept, lbGroupState("61"),
			resource.TestCheckResourceAttr(lbAddr, "proxy_protocol", "false"), p.holds([]int64{61}, "guid-1"))},
	}})
	sent := p.sent(lbCreateRoute)
	if len(sent) != 1 || sent[0]["proxyProtocol"] != true || sent[0]["reservedIpPoolId"] != float64(5) {
		t.Errorf("create requests %v, want proxyProtocol true and reservedIpPoolId 5", sent)
	}
}

// A balancer of a group that was last read as being configured, or as failed, is changed.
func TestLbASGLocalTerraformUpdatesFromAnUnsettledStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []string{client.LbStatusProcessing, client.LbStatusFail} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			config := func(ports ...int) string { return lbConfig(p, lbASGHCL(61, ports)) }
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(80)},
				{PreConfig: func() { p.do(func() { p.balancer().status = status }) }, Config: config(80, 443),
					ConfigPlanChecks: lbUpdate(),
					Check: resource.ComposeTestCheckFunc(lbGroupState("61"),
						resource.TestCheckResourceAttr(lbAddr, "status", "SUCCESS"),
						resource.TestCheckResourceAttr(lbAddr, "port.#", "2"))},
			}})
		})
	}
}

const lbGroupAddr = "prodata_auto_scaling_group.web"

func lbGroupHCL(image int64) string {
	return fmt.Sprintf(`resource "prodata_auto_scaling_group" "web" {
  name       = "web"
  image_id   = %d
  network_id = 10
  min_size   = 1
  max_size   = 2
  member_template = {
    cpu_cores = 1
    ram       = 1
    disk_size = 10
    disk_type = "SSD"
  }
}
`, image)
}

// lbOfTheGroup is the load balancer of the group that the configuration creates.
func lbOfTheGroup(p *lbPanel, image int64) string {
	return lbConfig(p, lbGroupHCL(image), lbHCL("asg_id = "+lbGroupAddr+".id", []int{80}))
}

func lbHasTheGroup() resource.TestCheckFunc {
	return resource.TestCheckResourceAttrPair(lbAddr, "backend_group.asg_id", lbGroupAddr, "id")
}

// The id of a group that is created by the same apply is not known at plan.
func TestLbASGLocalTerraformGroupOfTheSameApply(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: lbOfTheGroup(p, 1), Check: lbHasTheGroup()},
	}})
}

// A balancer of VMs takes a group that is being created, and then the group that replaces it, both in
// place.
func TestLbASGLocalTerraformNewGroupOnAnExistingBalancer(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	kept := lbKept()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80})), Check: kept},
		{Config: lbOfTheGroup(p, 1), ConfigPlanChecks: lbUpdate(),
			Check: resource.ComposeTestCheckFunc(kept, lbHasTheGroup(), p.holds([]int64{70}))},
		{Config: lbOfTheGroup(p, 2),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionUpdate, lbAddr),
				plancheck.ExpectResourceAction(lbGroupAddr, plancheck.ResourceActionDestroyBeforeCreate))},
			Check: resource.ComposeTestCheckFunc(kept, lbHasTheGroup(), p.holds([]int64{71}))},
	}})
}

// What the panel refuses a change for reaches the user, and nothing changes. Only an unavailable
// panel is asked again.
func TestLbASGLocalTerraformRefusedChange(t *testing.T) {
	t.Parallel()
	for _, tc := range []struct {
		name         string
		status, code int
		text         string
	}{
		{"no right to change", http.StatusForbidden, 714, "Access denied"},
		{"the group could not be attached", http.StatusInternalServerError, 806, "Could not attach the group."},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			p.addASG(61, "guid-1")
			vms := lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}))
			group := lbConfig(p, lbASGHCL(61, []int{80}))
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: vms},
				{PreConfig: func() {
					p.do(func() { p.refusals[lbConfigRoute] = []sgRefusal{{tc.status, tc.code, tc.text}} })
				}, Config: group, ExpectError: sgError("Unable to update load balancer",
					fmt.Sprintf("api error [%d]", tc.code), tc.text)},
				lbUnchanged(vms),
				lbStillPlanned(group, lbPlansGroup(61)),
			}})
			if sent := p.sent(lbConfigRoute); len(sent) != 1 {
				t.Errorf("%d configure requests, want one", len(sent))
			}
			p.do(func() {
				// The destroy at the end of the test has deleted the balancer and left its backends.
				b := p.balancers[9]
				if len(b.asgs) != 0 || !slices.Equal(b.vms, []string{"guid-v"}) {
					t.Errorf("groups %v, VMs %v", b.asgs, b.vms)
				}
			})
		})
	}
}

func TestLbASGLocalTerraformRetriesAnUnavailablePanel(t *testing.T) {
	t.Parallel()
	p := newLbPanel(t)
	p.addASG(61, "guid-1")
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: lbConfig(p, lbHCL(`vm_ids = ["guid-v"]`, []int{80}))},
		{PreConfig: func() {
			p.do(func() {
				p.refusals[lbConfigRoute] = []sgRefusal{{http.StatusServiceUnavailable, 806, "Busy, try again."}}
			})
		}, Config: lbConfig(p, lbASGHCL(61, []int{80})), Check: resource.ComposeTestCheckFunc(lbGroupState("61"),
			p.configured(2, "[map[asgId:61]]", true))},
	}})
}
