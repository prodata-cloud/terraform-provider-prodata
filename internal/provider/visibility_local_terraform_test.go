package provider

import (
	"context"
	"fmt"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The Terraform tests of visibility run the real CLI against visPanel, on the loopback, without
// TF_ACC.

const (
	visNetwork = "prodata_local_network_visibility.test"
	visGroup   = "prodata_security_group_visibility.test"
	visImage   = "prodata_custom_image_visibility.test"
)

// visProvider is the provider block for the panel, with the project alpha-101, and the blocks.
func visProvider(p *visPanel, blocks ...string) string {
	return fmt.Sprintf(`
provider "prodata" {
  api_base_url   = %q
  api_key_id     = "fake-key"
  api_secret_key = "fake-secret"
  region         = "TEST"
  project_tag    = "alpha-101"
}
`, p.url) + strings.Join(blocks, "\n")
}

// visConfig is visProvider with a network and a group of the provider project, the custom image
// "golden", and the blocks.
func visConfig(p *visPanel, blocks ...string) string {
	return visProvider(p, append([]string{`
resource "prodata_local_network" "test" {
  name    = "net"
  cidr    = "10.1.0.0/24"
  gateway = "10.1.0.1"
}

resource "prodata_security_group" "test" {
  name  = "web"
  rules = []
}

data "prodata_image" "test" {
  name = "golden"
}
`}, blocks...)...)
}

// visHCL is a visibility resource; idRef is the HCL expression of the object.
func visHCL(kind, label, idName, idRef string, body ...string) string {
	return fmt.Sprintf("resource \"prodata_%s_visibility\" %q {\n  %s = %s\n  %s\n}\n",
		kind, label, idName, idRef, strings.Join(body, "\n  "))
}

// visThree are the visibility resources of the network, the group and the image of visConfig.
func visThree(network, group, image string) string {
	return visHCL("local_network", "test", "local_network_id", "prodata_local_network.test.id", network) +
		visHCL("security_group", "test", "security_group_id", "prodata_security_group.test.id", group) +
		visHCL("custom_image", "test", "image_id", "data.prodata_image.test.id", image)
}

func visTags(tags ...string) string {
	quoted := make([]string, len(tags))
	for i, tag := range tags {
		quoted[i] = fmt.Sprintf("%q", tag)
	}
	return "project_tags = [" + strings.Join(quoted, ", ") + "]"
}

const visAll = "all_projects = true"

// visShown checks the mode of the object in the panel and the projects that see it.
func visShown(p *visPanel, collection, name string, allProjects bool, projects ...int64) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		gotAll, got := p.visibility(collection, name)
		if gotAll != allProjects || !slices.Equal(got, projects) {
			return fmt.Errorf("%s %q: all projects %v, seen by %v; want %v, %v", collection, name, gotAll, got, allProjects, projects)
		}
		return nil
	}
}

// visWrites checks how many replacements of a visibility the panel has got so far.
func visWrites(p *visPanel, want int) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		if got := p.sent("PUT "); got != want {
			return fmt.Errorf("the panel got %d replacements, want %d", got, want)
		}
		return nil
	}
}

// visWritesTo checks how many replacements the objects of the collection have got so far.
func visWritesTo(p *visPanel, collection string, want int) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		if got := p.sent("PUT " + collection + "/"); got != want {
			return fmt.Errorf("the panel got %d replacements of %s, want %d", got, collection, want)
		}
		return nil
	}
}

// visChange checks what the plan shows for the mode and the list of a resource, before and after,
// each written as "<all_projects> <project_tags>".
type visChange struct{ address, before, after string }

func (c visChange) CheckPlan(_ context.Context, req plancheck.CheckPlanRequest, resp *plancheck.CheckPlanResponse) {
	shown := func(value any) string {
		attributes, _ := value.(map[string]any)
		return fmt.Sprintf("%v %v", attributes["all_projects"], attributes["project_tags"])
	}
	for _, change := range req.Plan.ResourceChanges {
		if change.Address != c.address {
			continue
		}
		if before, after := shown(change.Change.Before), shown(change.Change.After); before != c.before || after != c.after {
			resp.Error = fmt.Errorf("%s: the plan changes %q to %q, want %q to %q", c.address, before, after, c.before, c.after)
		}
		return
	}
	resp.Error = fmt.Errorf("%s is not in the plan", c.address)
}

// Lists of projects: applied, kept through a rename and another way of writing them, restored after
// a change in the panel, and reduced to the owner by a destroy.
func TestVisibilityLocalTerraformLists(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	p.do(func() {
		p.add(visImages, "golden", 101)
		p.add(visImages, "silver", 101)
	})

	const silver = "prodata_custom_image_visibility.silver"
	const late = "prodata_security_group_visibility.late"
	const silverData = "data \"prodata_image\" \"silver\" {\n  name = \"silver\"\n}\n"
	silverHCL := func(body ...string) string {
		return silverData + visHCL("custom_image", "silver", "image_id", "data.prodata_image.silver.id", body...)
	}
	lateHCL := "resource \"prodata_security_group\" \"late\" {\n  name  = \"late\"\n  rules = []\n}\n" +
		visHCL("security_group", "late", "security_group_id", "prodata_security_group.late.id", visTags("beta-102"))
	two := visTags("alpha-101", "beta-102")
	three := visTags("alpha-101", "beta-102", "gamma-103")

	applied := visConfig(p, visThree(two, two, two), silverHCL(visTags("beta-102")))
	renamed := visConfig(p, visThree(two, two, two), silverHCL(visTags("beta-102")), lateHCL)

	attributes := func(address string, tags ...string) resource.TestCheckFunc {
		checks := []resource.TestCheckFunc{
			resource.TestCheckResourceAttr(address, "all_projects", "false"),
			resource.TestCheckResourceAttr(address, "project_tag", "alpha-101"),
			resource.TestCheckResourceAttr(address, "project_tags.#", fmt.Sprint(len(tags))),
		}
		for _, tag := range tags {
			checks = append(checks, resource.TestCheckTypeSetElemAttr(address, "project_tags.*", tag))
		}
		return resource.ComposeTestCheckFunc(checks...)
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		// The IDs of the network and of the group are not known before the apply. The owner is in the
		// link of an image whose list does not name it.
		{Config: applied, Check: resource.ComposeAggregateTestCheckFunc(
			visShown(p, visNetworks, "net", false, 101, 102),
			visShown(p, visGroups, "web", false, 101, 102),
			visShown(p, visImages, "golden", false, 101, 102),
			visShown(p, visImages, "silver", false, 101, 102),
			attributes(visNetwork, "alpha-101", "beta-102"),
			attributes(visGroup, "alpha-101", "beta-102"),
			attributes(visImage, "alpha-101", "beta-102"),
			attributes(silver, "beta-102"),
			visWrites(p, 4),
		)},
		// A renamed project changes nothing.
		{
			PreConfig:        func() { p.do(func() { p.projects[102].name = "Delta" }) },
			Config:           applied,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check:            attributes(visGroup, "alpha-101", "beta-102"),
		},
		// Neither does another way of writing the same projects, the owner listed or not.
		{
			Config: visConfig(p, visThree(two, two, two),
				silverHCL(`project_tag = "old-101"`, visTags("alpha-101", "delta-102"))),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check:            resource.ComposeAggregateTestCheckFunc(attributes(silver, "beta-102"), visWrites(p, 4)),
		},
		// A tag with the former name of a project still names it.
		{Config: renamed, Check: resource.ComposeAggregateTestCheckFunc(
			visShown(p, visGroups, "late", false, 101, 102),
			attributes(late, "beta-102"),
		)},
		// The projects chosen in the panel are a change of the list in place.
		{
			PreConfig: func() { p.do(func() { p.choose(p.named(visGroups, "web"), 101, 103) }) },
			Config:    renamed,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionUpdate, visGroup),
				visChange{visGroup, "false [alpha-101 gamma-103]", "false [alpha-101 beta-102]"})},
			Check: visShown(p, visGroups, "web", false, 101, 102),
		},
		{
			Config: visConfig(p, visThree(three, three, three), silverHCL(visTags("beta-102")), lateHCL),
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visNetworks, "net", false, 101, 102, 103),
				visShown(p, visGroups, "web", false, 101, 102, 103),
				visShown(p, visImages, "golden", false, 101, 102, 103),
			),
		},
		// Without the resources the objects stay, seen by their owner alone.
		{
			Config: visConfig(p, silverData,
				"resource \"prodata_security_group\" \"late\" {\n  name  = \"late\"\n  rules = []\n}\n"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionDestroy,
				visNetwork, visGroup, visImage, silver, late)},
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visNetworks, "net", false, 101),
				visShown(p, visGroups, "web", false, 101),
				visShown(p, visGroups, "late", false, 101),
				visShown(p, visImages, "golden", false, 101),
				visShown(p, visImages, "silver", false, 101),
			),
		},
	}})
}

// The mode of all projects: applied, left alone when the company gets a project, restored or removed
// after a change in the panel, and switched off by a destroy.
func TestVisibilityLocalTerraformAllProjects(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	p.do(func() { p.add(visImages, "golden", 101) })

	all := visConfig(p, visThree(visAll, visAll, visAll))
	listed := visConfig(p, visThree(visAll, visAll, visTags("alpha-101", "beta-102")))
	shownToAll := func(address string) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(address, "all_projects", "true"),
			resource.TestCheckResourceAttr(address, "project_tag", "alpha-101"),
			resource.TestCheckNoResourceAttr(address, "project_tags.#"),
		)
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: all, Check: resource.ComposeAggregateTestCheckFunc(
			visShown(p, visNetworks, "net", true, 101, 102, 103),
			visShown(p, visGroups, "web", true, 101, 102, 103),
			visShown(p, visImages, "golden", true, 101, 102, 103),
			shownToAll(visNetwork), shownToAll(visGroup), shownToAll(visImage),
		)},
		{
			PreConfig:        func() { p.do(func() { p.addProject(106, "Six") }) },
			Config:           all,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visNetworks, "net", true, 101, 102, 103, 106),
				visShown(p, visGroups, "web", true, 101, 102, 103, 106),
				visShown(p, visImages, "golden", true, 101, 102, 103, 106),
			),
		},
		{
			PreConfig: func() { p.do(func() { p.projects[106].deleted = true }) },
			Config:    listed,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(visImage, plancheck.ResourceActionUpdate),
				visChange{visImage, "true <nil>", "false [alpha-101 beta-102]"},
			}},
			Check: visShown(p, visImages, "golden", false, 101, 102),
		},
		// In the panel the box is checked for the image and cleared for the network.
		{
			PreConfig: func() {
				p.do(func() {
					p.showToAll(p.named(visImages, "golden"))
					p.choose(p.named(visNetworks, "net"), 101)
				})
			},
			Config: listed,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionUpdate, visNetwork, visImage),
				visChange{visImage, "true <nil>", "false [alpha-101 beta-102]"},
				visChange{visNetwork, "false []", "true <nil>"})},
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visImages, "golden", false, 101, 102),
				visShown(p, visNetworks, "net", true, 101, 102, 103),
			),
		},
		{
			Config: visConfig(p),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionDestroy,
				visNetwork, visGroup, visImage)},
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visNetworks, "net", false, 101),
				visShown(p, visGroups, "web", false, 101),
				visShown(p, visImages, "golden", false, 101),
			),
		},
	}})
}

// Replacements: the instance that replaces another sets the visibility of the object, and the destroy
// of the former one, before or after that, does not leave the object to its owner.
func TestVisibilityLocalTerraformReplacement(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	net := visAdd(p, visNetworks, "net")
	p.do(func() { p.add(visImages, "golden", 101) })

	// The image is looked up again whenever source changes. The dependent with create_before_destroy
	// passes it on to the visibility of the image; that of the network has no dependent.
	config := func(source, network string) string {
		return visProvider(p, fmt.Sprintf(`
resource "terraform_data" "source" {
  input = %q
}

data "prodata_image" "test" {
  name       = "golden"
  depends_on = [terraform_data.source]
}

resource "terraform_data" "dependent" {
  depends_on = [prodata_custom_image_visibility.test]

  lifecycle {
    create_before_destroy = true
  }
}
`, source),
			visHCL("custom_image", "test", "image_id", "data.prodata_image.test.id", visTags("beta-102")),
			visHCL("local_network", network, "local_network_id", net, visTags("beta-102")))
	}
	shown := resource.ComposeAggregateTestCheckFunc(
		visShown(p, visImages, "golden", false, 101, 102),
		visShown(p, visNetworks, "net", false, 101, 102),
	)
	wrote := func(image, network int) resource.TestCheckFunc {
		return resource.ComposeAggregateTestCheckFunc(shown,
			visWritesTo(p, visImages, image), visWritesTo(p, visNetworks, network))
	}
	const renamed = "prodata_local_network_visibility.renamed"

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config("a", "test"), Check: wrote(1, 1)},
		// The ID of the image is unknown at plan and turns out to be the same one.
		{
			Config: config("b", "test"),
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PreApply: sgActions(plancheck.ResourceActionCreateBeforeDestroy, visImage)},
			Check: wrote(2, 1),
		},
		// As with -replace: the image is replaced create first, the network destroy first.
		{
			Taint:  []string{visImage, visNetwork},
			Config: config("b", "test"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionCreateBeforeDestroy, visImage),
				sgActions(plancheck.ResourceActionDestroyBeforeCreate, visNetwork)...)},
			Check: wrote(3, 3),
		},
		// A new address without moved: Terraform creates one instance and destroys the other at once.
		// The panel is slow to take the replacement that reaches it first.
		{
			PreConfig: func() { p.do(func() { p.putDelay = 300 * time.Millisecond }) },
			Config:    config("b", "renamed"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionCreate, renamed),
				sgActions(plancheck.ResourceActionDestroy, visNetwork)...)},
			Check: shown,
		},
	}})
}

// visAdd puts an object of the project alpha-101 into the panel, seen by the projects or, without
// them, by its owner, and returns its ID.
func visAdd(p *visPanel, collection, name string, projects ...int64) string {
	var id int64
	p.do(func() {
		o := p.add(collection, name, 101)
		if len(projects) > 0 {
			p.choose(o, projects...)
		}
		id = o.id
	})
	return fmt.Sprint(id)
}

// visRefused is a refused apply and, after it, the plan made without a refresh from the state it
// left: a refresh would hide a wrong value written there.
func visRefused(config string, refusal *regexp.Regexp, left ...plancheck.PlanCheck) []resource.TestStep {
	return []resource.TestStep{
		{Config: config, ExpectError: refusal},
		{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: left}},
	}
}

// Refusals: a list together with all projects, an owner tag of no project of the user, and such a
// tag in the list. Nothing is replaced, and the state keeps what it had.
func TestVisibilityLocalTerraformRefusals(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	net := visAdd(p, visNetworks, "net", 101, 102)
	network := func(body ...string) string {
		return visProvider(p, visHCL("local_network", "test", "local_network_id", net, body...))
	}
	unchanged := func(p *visPanel, collection, name string, projects ...int64) {
		t.Helper()
		if err := visShown(p, collection, name, false, projects...)(nil); err != nil {
			t.Error(err)
		}
	}

	// The plan refuses all_projects = true with a list, an empty one too, before any request.
	for _, list := range []string{visTags("beta-102"), visTags()} {
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{{
			Config: network(visAll, list), PlanOnly: true,
			ExpectError: sgError("all_projects = true shows the object to every project: remove project_tags, or remove all_projects"),
		}}})
	}
	if got := p.sent(""); got != 0 {
		t.Errorf("the panel got %d requests from refused plans, want none", got)
	}

	sgTest(t, resource.TestCase{Steps: visRefused(network(`project_tag = "nope-999999"`, visTags("beta-102")),
		sgError("api error [645] (http 400)", `project_tag "nope-999999"`),
		sgActions(plancheck.ResourceActionCreate, visNetwork)...)})
	unchanged(p, visNetworks, "net", 101, 102)

	listed := network(visTags("alpha-101", "beta-102"))
	steps := []resource.TestStep{{Config: listed, Check: visWrites(p, 1)}}
	steps = append(steps, visRefused(network(visTags("alpha-101", "beta-102", "nope-999999")),
		sgError(`No project of the API key user was found for "nope-999999"; nothing was changed`),
		visChange{visNetwork, "false [alpha-101 beta-102]", "false [alpha-101 beta-102 nope-999999]"})...)
	sgTest(t, resource.TestCase{Steps: append(steps, resource.TestStep{
		Config:           listed,
		ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
		Check: resource.ComposeAggregateTestCheckFunc(
			visShown(p, visNetworks, "net", false, 101, 102), visWrites(p, 1)),
	})})

	// The key of a user who is not a member of beta-102.
	other := newVisPanel(t)
	other.do(func() { other.projects[102].member = false })
	visAdd(other, visNetworks, "net", 101, 102)
	web := visAdd(other, visGroups, "web")
	sgTest(t, resource.TestCase{Steps: visRefused(
		visProvider(other, visHCL("security_group", "test", "security_group_id", web, visTags("beta-102"))),
		sgError(`No project of the API key user was found for "beta-102"; nothing was changed`),
		sgActions(plancheck.ResourceActionCreate, visGroup)...)})
	unchanged(other, visNetworks, "net", 101, 102)
	unchanged(other, visGroups, "web", 101)
	if got := other.sent("PUT "); got != 0 {
		t.Errorf("the panel got %d replacements, want none", got)
	}
}

// The visibility set in the panel is imported and planned without a change, however the configuration
// writes the same projects.
func TestVisibilityLocalTerraformImport(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	net := visAdd(p, visNetworks, "net", 101, 102)
	web := visAdd(p, visGroups, "web")
	golden := visAdd(p, visImages, "golden")
	p.do(func() {
		p.showToAll(p.named(visGroups, "web"))
		p.projects[102].name = "Delta" // the configuration keeps the former name
	})
	config := visProvider(p,
		visHCL("local_network", "test", "local_network_id", net, visTags("alpha-101", "beta-102")),
		visHCL("security_group", "test", "security_group_id", web, visAll),
		visHCL("custom_image", "test", "image_id", golden, visTags()))
	imported := func(address, id string) resource.TestStep {
		return resource.TestStep{Config: config, ResourceName: address, ImportState: true,
			ImportStateId: id, ImportStatePersist: true}
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		imported(visNetwork, net),
		imported(visGroup, web),
		imported(visImage, golden),
		{Config: config, PlanOnly: true},
		{
			Config:           config,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check: resource.ComposeAggregateTestCheckFunc(
				// The owner is not added to an imported list.
				resource.TestCheckResourceAttr(visNetwork, "project_tags.#", "1"),
				resource.TestCheckTypeSetElemAttr(visNetwork, "project_tags.*", "delta-102"),
				resource.TestCheckResourceAttr(visNetwork, "project_tag", "alpha-101"),
				resource.TestCheckResourceAttr(visGroup, "all_projects", "true"),
				resource.TestCheckNoResourceAttr(visGroup, "project_tags.#"),
				resource.TestCheckResourceAttr(visImage, "all_projects", "false"),
				resource.TestCheckResourceAttr(visImage, "project_tags.#", "0"),
				visShown(p, visNetworks, "net", false, 101, 102),
				visShown(p, visGroups, "web", true, 101, 102, 103),
				visShown(p, visImages, "golden", false, 101),
				visWrites(p, 0),
			),
		},
	}})
}

// An object removed in the panel: a refresh forgets its visibility, and a destroy made without one
// succeeds.
func TestVisibilityLocalTerraformDeletedObjects(t *testing.T) {
	t.Parallel()
	// objects is a panel with a network and a group, the configuration of their visibility and their
	// removal in the panel.
	objects := func() (*visPanel, string, func()) {
		p := newVisPanel(t)
		net, web := visAdd(p, visNetworks, "net"), visAdd(p, visGroups, "web")
		config := visProvider(p,
			visHCL("local_network", "test", "local_network_id", net, visTags("beta-102")),
			visHCL("security_group", "test", "security_group_id", web, visAll))
		return p, config, func() {
			p.do(func() {
				delete(p.objects, visNetworks+"/"+net)
				delete(p.objects, visGroups+"/"+web)
			})
		}
	}
	created := sgActions(plancheck.ResourceActionCreate, visNetwork, visGroup)

	p, config, remove := objects()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: remove, Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: created}},
		{RefreshState: true, ExpectNonEmptyPlan: true,
			RefreshPlanChecks: resource.RefreshPlanChecks{PostRefresh: created},
			Check: func(s *terraform.State) error {
				for _, address := range []string{visNetwork, visGroup} {
					if _, ok := s.RootModule().Resources[address]; ok {
						return fmt.Errorf("%s is still in the state", address)
					}
				}
				return nil
			}},
	}})
	if got := p.sent("PUT "); got != 2 {
		t.Errorf("the panel got %d replacements, want those of the apply only", got)
	}

	p, config, remove = objects()
	sgTest(t, resource.TestCase{
		// The destroy is to go by the state as it was before the objects were removed.
		AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: config},
			{PreConfig: remove, Config: config, Destroy: true},
			{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: created}},
		},
	})
	if got := p.sent("PUT "); got != 4 {
		t.Errorf("the panel got %d replacements, want two of the apply and two of the destroy", got)
	}
}

// A panel without the visibility methods: plan and apply fail with an explanation, and the resource
// stays in the state.
func TestVisibilityLocalTerraformOldPanel(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	net := visAdd(p, visNetworks, "net")
	web := visAdd(p, visGroups, "web")
	network := visHCL("local_network", "test", "local_network_id", net, visTags("beta-102"))
	group := visHCL("security_group", "test", "security_group_id", web, visTags("beta-102"))
	both := visProvider(p, network, group)
	answer := func(status int) func() {
		return func() { p.do(func() { p.noVisibility = status }) }
	}
	unsupported := func(status int) *regexp.Regexp {
		return sgError("The panel does not support managing visibility through API v2",
			fmt.Sprintf("api error [%d] (http %d): No static resource", status, status))
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: visProvider(p, network)},
		// The plan fails, and so does the apply. A plan made without a refresh creates the group and
		// asks the panel nothing, so the error comes from the plan with a refresh.
		{PreConfig: answer(http.StatusNotFound), Config: both, PlanOnly: true, ExpectNonEmptyPlan: true,
			ExpectError: unsupported(http.StatusNotFound)},
		{Config: both, ExpectError: unsupported(http.StatusNotFound)},
		{PreConfig: answer(http.StatusMethodNotAllowed), Config: both, PlanOnly: true, ExpectNonEmptyPlan: true,
			ExpectError: unsupported(http.StatusMethodNotAllowed)},
		// The network is still in the state once the methods are there again.
		{PreConfig: answer(0), Config: both, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: append(
				sgActions(plancheck.ResourceActionNoop, visNetwork),
				sgActions(plancheck.ResourceActionCreate, visGroup)...)}},
	}})

	// With the network in the state the plan fails first: the apply of a new resource is tried alone.
	answer(http.StatusNotFound)()
	sgTest(t, resource.TestCase{Steps: visRefused(visProvider(p, group), unsupported(http.StatusNotFound),
		sgActions(plancheck.ResourceActionCreate, visGroup)...)})

	for _, o := range []struct{ collection, name string }{{visNetworks, "net"}, {visGroups, "web"}} {
		if err := visShown(p, o.collection, o.name, false, 101)(nil); err != nil {
			t.Error(err)
		}
	}
	if got := p.sent("PUT "); got != 2 {
		t.Errorf("the panel got %d replacements, want those of the network's create and destroy", got)
	}
}
