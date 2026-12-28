package provider

import (
	"fmt"
	"net/http"
	"os/exec"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/providerserver"
	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The Terraform tests of the visibility of a template made from a VM run the real CLI against
// visPanel, as those of the other kinds of objects.

const visTemplate = "prodata_vm_template_visibility.test"

// visTemplateConfig is visProvider with the visibility of the template.
func visTemplateConfig(p *visPanel, id string, body ...string) string {
	return visProvider(p, visHCL("vm_template", "test", "vm_template_id", id, body...))
}

// The life of the resource: a list, the mode of all projects and a project created later, a list
// again, restored after each change in the panel, and a destroy that leaves the template to its owner.
// Every step that applies is followed by a plan that has to be empty.
func TestVmTemplateVisibilityLocalTerraformLifecycle(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	id := visAdd(p, visTemplates, "golden-web")

	all := visTemplateConfig(p, id, visAll)
	two := visTemplateConfig(p, id, visTags("alpha-101", "beta-102"))
	seenBy := func(allProjects bool, projects ...int64) resource.TestCheckFunc {
		return visShown(p, visTemplates, "golden-web", allProjects, projects...)
	}
	// The plan puts the list of two back over what the panel shows now.
	restored := func(before string) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PreApply: append(
			sgActions(plancheck.ResourceActionUpdate, visTemplate),
			visChange{visTemplate, before, "false [alpha-101 beta-102]"})}
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		// A list that does not name the owner.
		{Config: visTemplateConfig(p, id, visTags("beta-102")), Check: resource.ComposeAggregateTestCheckFunc(
			seenBy(false, 101, 102),
			resource.TestCheckResourceAttr(visTemplate, "all_projects", "false"),
			resource.TestCheckResourceAttr(visTemplate, "project_tag", "alpha-101"),
			resource.TestCheckResourceAttr(visTemplate, "project_tags.#", "1"),
			resource.TestCheckTypeSetElemAttr(visTemplate, "project_tags.*", "beta-102"),
			visWrites(p, 1),
		)},
		{
			Config:           all,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, visTemplate)},
			Check: resource.ComposeAggregateTestCheckFunc(
				seenBy(true, 101, 102, 103),
				resource.TestCheckResourceAttr(visTemplate, "all_projects", "true"),
				resource.TestCheckNoResourceAttr(visTemplate, "project_tags.#"),
			),
		},
		{
			PreConfig:        func() { p.do(func() { p.addProject(106, "Six") }) },
			Config:           all,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check:            seenBy(true, 101, 102, 103, 106),
		},
		{Config: two, Check: seenBy(false, 101, 102)},
		// The projects chosen in the panel.
		{
			PreConfig:        func() { p.do(func() { p.choose(p.named(visTemplates, "golden-web"), 101, 103) }) },
			Config:           two,
			ConfigPlanChecks: restored("false [alpha-101 gamma-103]"),
			Check:            seenBy(false, 101, 102),
		},
		// The box of all projects checked in the panel.
		{
			PreConfig:        func() { p.do(func() { p.showToAll(p.named(visTemplates, "golden-web")) }) },
			Config:           two,
			ConfigPlanChecks: restored("true <nil>"),
			Check:            seenBy(false, 101, 102),
		},
		// Without the resource the template stays, seen by its owner alone.
		{
			Config:           visProvider(p),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionDestroy, visTemplate)},
			Check:            resource.ComposeAggregateTestCheckFunc(seenBy(false, 101), visWrites(p, 6)),
		},
	}})
}

// A template shown to all projects in the panel and one shown to a list are imported and planned
// without a change.
func TestVmTemplateVisibilityLocalTerraformImport(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	golden := visAdd(p, visTemplates, "golden-web")
	spare := visAdd(p, visTemplates, "spare", 101, 102)
	p.do(func() { p.showToAll(p.named(visTemplates, "golden-web")) })

	const listed = "prodata_vm_template_visibility.listed"
	config := visProvider(p,
		visHCL("vm_template", "test", "vm_template_id", golden, visAll),
		visHCL("vm_template", "listed", "vm_template_id", spare, visTags("beta-102")))
	imported := func(address, id string) resource.TestStep {
		return resource.TestStep{Config: config, ResourceName: address, ImportState: true,
			ImportStateId: id, ImportStatePersist: true}
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		imported(visTemplate, golden),
		imported(listed, spare),
		{Config: config, PlanOnly: true},
		{
			Config:           config,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(visTemplate, "vm_template_id", golden),
				resource.TestCheckResourceAttr(visTemplate, "all_projects", "true"),
				resource.TestCheckNoResourceAttr(visTemplate, "project_tags.#"),
				resource.TestCheckResourceAttr(listed, "all_projects", "false"),
				resource.TestCheckResourceAttr(listed, "project_tags.#", "1"),
				visShown(p, visTemplates, "golden-web", true, 101, 102, 103),
				visShown(p, visTemplates, "spare", false, 101, 102),
				visWrites(p, 0),
			),
		},
	}})
}

// Refusals: a list together with all projects, a tag of no project of the user in the list, and an
// owner tag of a project that does not own the template. Nothing is replaced, and nothing gets into
// the state.
func TestVmTemplateVisibilityLocalTerraformRefusals(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	id := visAdd(p, visTemplates, "golden-web")

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{
		Config: visTemplateConfig(p, id, visAll, visTags("beta-102")), PlanOnly: true,
		ExpectError: sgError("all_projects = true shows the object to every project: remove project_tags, or remove all_projects"),
	}}})
	if got := p.sent(""); got != 0 {
		t.Errorf("the panel got %d requests from a refused plan, want none", got)
	}

	for _, refused := range []struct {
		config string
		texts  []string
	}{
		{visTemplateConfig(p, id, visTags("beta-102", "nope-999999")),
			[]string{`No project of the API key user was found for "nope-999999"; nothing was changed`}},
		{visTemplateConfig(p, id, `project_tag = "beta-102"`, visTags("beta-102")),
			[]string{"api error [714] (http 403)", `project_tag "beta-102"`}},
	} {
		sgTest(t, resource.TestCase{Steps: visRefused(refused.config, sgError(refused.texts...),
			sgActions(plancheck.ResourceActionCreate, visTemplate)...)})
	}

	if err := visShown(p, visTemplates, "golden-web", false, 101)(nil); err != nil {
		t.Error(err)
	}
	if got := p.sent("PUT "); got != 0 {
		t.Errorf("the panel got %d replacements, want none", got)
	}
}

// A template removed in the panel: a refresh forgets its visibility, and a destroy made without one
// succeeds.
func TestVmTemplateVisibilityLocalTerraformDeletedTemplate(t *testing.T) {
	t.Parallel()
	// template is a panel with a template, the configuration of its visibility and its removal in the
	// panel.
	template := func() (*visPanel, string, func()) {
		p := newVisPanel(t)
		id := visAdd(p, visTemplates, "golden-web")
		return p, visTemplateConfig(p, id, visTags("beta-102")), func() {
			p.do(func() { delete(p.objects, visTemplates+"/"+id) })
		}
	}
	created := sgActions(plancheck.ResourceActionCreate, visTemplate)

	p, config, remove := template()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: remove, Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: created}},
		{RefreshState: true, ExpectNonEmptyPlan: true,
			RefreshPlanChecks: resource.RefreshPlanChecks{PostRefresh: created},
			Check: func(s *terraform.State) error {
				if _, ok := s.RootModule().Resources[visTemplate]; ok {
					return fmt.Errorf("%s is still in the state", visTemplate)
				}
				return nil
			}},
	}})
	if got := p.sent("PUT "); got != 1 {
		t.Errorf("the panel got %d replacements, want that of the apply only", got)
	}

	p, config, remove = template()
	sgTest(t, resource.TestCase{
		// The destroy is to go by the state as it was before the template was removed.
		AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: config},
			{PreConfig: remove, Config: config, Destroy: true},
			{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: created}},
		},
	})
	if got := p.sent("PUT "); got != 2 {
		t.Errorf("the panel got %d replacements, want one of the apply and one of the destroy", got)
	}
}

// A panel that manages the visibility of networks and not that of templates: the plan fails with an
// explanation that names the template, both resources stay in the state, and a configuration without
// the template goes on as before.
func TestVmTemplateVisibilityLocalTerraformOldPanel(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	net := visAdd(p, visNetworks, "net")
	id := visAdd(p, visTemplates, "golden-web")
	network := visHCL("local_network", "test", "local_network_id", net, visTags("beta-102"))
	both := visProvider(p, network, visHCL("vm_template", "test", "vm_template_id", id, visTags("beta-102")))
	templates := func(status int) func() {
		return func() { p.do(func() { p.noVisibility, p.noVisibilityOf = status, visTemplates }) }
	}

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: both},
		{PreConfig: templates(http.StatusNotFound), Config: both, PlanOnly: true, ExpectNonEmptyPlan: true,
			ExpectError: sgError("with "+visTemplate, "The panel does not support managing visibility through API v2",
				"api error [404] (http 404): No static resource")},
		// Neither resource has left the state.
		{PreConfig: templates(0), Config: both, PlanOnly: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPreRefresh: sgActions(plancheck.ResourceActionNoop,
				visNetwork, visTemplate)}},
	}})

	// The network alone, with the panel still without the methods of templates.
	templates(http.StatusNotFound)()
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: visProvider(p, network), Check: visShown(p, visNetworks, "net", false, 101, 102)},
		{Config: visProvider(p, network), PlanOnly: true},
	}})

	if got := p.sent("PUT " + visTemplates + "/"); got != 2 {
		t.Errorf("the panel got %d replacements of templates, want those of the create and the destroy", got)
	}
}

// A template is found by its name in the list of images: the project that owns it shows it to another
// by its ID for visibility, and that project makes a VM from its image. In one configuration the ID of
// the image comes from the list of the owner and the VM depends on the visibility resource, so a later
// change of the visibility leaves the VM as it is. A panel without the fields of templates leaves the
// three attributes null and the other four as they were.
func TestVmTemplateImagesLocalTerraform(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	p.vms = newSGPanel(t)
	golden := visAdd(p, visImages, "golden")
	template := visAdd(p, visTemplates, "golden-web")
	visAdd(p, visTemplates, "spare") // not the template looked up
	// imageOf is the ID of the image of the template.
	imageOf := func(name string) (id string) {
		p.do(func() { id = fmt.Sprint(visTemplateImages + p.named(visTemplates, name).id) })
		return id
	}
	imageID, spare := imageOf("golden-web"), imageOf("spare")

	// found is the list of images of a provider and, in it, the template of the name.
	found := func(label, provider string) string {
		return fmt.Sprintf(`
data "prodata_images" %[1]q {
  %[2]s
}

locals {
  %[1]s = one([for i in data.prodata_images.%[1]s.images : i if i.vm_template_name == "golden-web"])
}
`, label, provider)
	}
	recipient := fmt.Sprintf(`
provider "recipient" {
  api_base_url   = %q
  api_key_id     = "fake-key"
  api_secret_key = "fake-secret"
  region         = "TEST"
  project_tag    = "beta-102"
}
`, p.url) + found("recipient", "provider = recipient") + fmt.Sprintf(`
resource "prodata_vm" "test" {
  provider         = recipient
  name             = "from-template"
  image_id         = local.owner.id
  cpu_cores        = 2
  ram              = 4
  disk_size        = 20
  disk_type        = "SSD"
  local_network_id = %d
  password         = "fake-password"
  depends_on       = [%s]
}
`, sgMainNetwork, visTemplate)
	// config has both projects, with the template shown to the projects of the tags.
	config := func(tags ...string) string {
		return visProvider(p, found("owner", ""),
			visHCL("vm_template", "test", "vm_template_id", "local.owner.vm_template_id", visTags(tags...)), recipient)
	}

	const listed, seen = "data.prodata_images.owner", "data.prodata_images.recipient"
	// attributes are those of the element at index of a list of images, "null" for a null one.
	attributes := func(address string, index int, want map[string]string) resource.TestCheckFunc {
		var checks []resource.TestCheckFunc
		for name, value := range want {
			key := fmt.Sprintf("images.%d.%s", index, name)
			if value == "null" {
				checks = append(checks, resource.TestCheckNoResourceAttr(address, key))
			} else {
				checks = append(checks, resource.TestCheckResourceAttr(address, key, value))
			}
		}
		return resource.ComposeTestCheckFunc(checks...)
	}
	element := func(id string, isCustom bool, name, slug, vmTemplateID, vmTemplateName, ownerTag string) map[string]string {
		return map[string]string{"id": id, "is_custom": fmt.Sprint(isCustom), "name": name, "slug": slug,
			"vm_template_id": vmTemplateID, "vm_template_name": vmTemplateName, "owner_project_tag": ownerTag}
	}

	// created checks that the panel has got one creation of a VM.
	created := func(_ *terraform.State) error {
		if got := p.vms.sent("POST vms"); got != 1 {
			return fmt.Errorf("the panel got %d creations of a VM, want one", got)
		}
		return nil
	}

	// The tests serve every configuration of one provider from one instance, so an alias would get the
	// project of the configuration made last: the second project has this provider under another name.
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
		"prodata":   providerserver.NewProtocol6WithError(New("test")()),
		"recipient": providerserver.NewProtocol6WithError(New("test")()),
	}, Steps: []resource.TestStep{
		{
			Config: config("beta-102"),
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(listed, "images.#", "4"),
				attributes(listed, 0, element(golden, true, "golden", "", "null", "null", "null")),
				attributes(listed, 1, element("2", false, "", "ubuntu-22.04", "null", "null", "null")),
				attributes(listed, 2, element(imageID, false, "", "ubuntu-22.04", template, "golden-web", "alpha-101")),
				resource.TestCheckResourceAttr(visTemplate, "vm_template_id", template),
				visShown(p, visTemplates, "golden-web", false, 101, 102),
				visShown(p, visTemplates, "spare", false, 101),
				resource.TestCheckResourceAttr("prodata_vm.test", "status", "RUNNING"),
				resource.TestCheckResourceAttr("prodata_vm.test", "project_tag", "beta-102"),
				resource.TestCheckResourceAttr("prodata_vm.test", "image_id", imageID),
				created,
			),
		},
		{
			// The list of the recipient is read now that the template is shown to it.
			Config:           config("beta-102"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
			Check: resource.ComposeAggregateTestCheckFunc(
				// The custom image and the other template are not shown to the project.
				resource.TestCheckResourceAttr(seen, "images.#", "2"),
				attributes(seen, 1, element(imageID, false, "", "ubuntu-22.04", template, "golden-web", "alpha-101")),
				resource.TestCheckResourceAttrPair("prodata_vm.test", "image_id", seen, "images.1.id"),
			),
		},
		{
			Config: config("beta-102", "gamma-103"),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{
				plancheck.ExpectResourceAction(visTemplate, plancheck.ResourceActionUpdate),
				plancheck.ExpectResourceAction("prodata_vm.test", plancheck.ResourceActionNoop),
			}},
			Check: resource.ComposeAggregateTestCheckFunc(
				visShown(p, visTemplates, "golden-web", false, 101, 102, 103),
				created,
			),
		},
	}})

	// The older panel, with the custom image, a public template and the two templates.
	p.do(func() { p.oldImages = true })
	old := func(id string, isCustom bool, name, slug string) map[string]string {
		return element(id, isCustom, name, slug, "null", "null", "null")
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{
		Config: visProvider(p, `data "prodata_images" "owner" {}`),
		Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(listed, "images.#", "4"),
			attributes(listed, 0, old(golden, true, "golden", "")),
			attributes(listed, 1, old("2", false, "", "ubuntu-22.04")),
			attributes(listed, 2, old(imageID, false, "", "ubuntu-22.04")),
			attributes(listed, 3, old(spare, false, "", "ubuntu-22.04")),
		),
	}}})
}

// The project a template is shown to makes a VM from the ID of the image in its own list: the owner
// applies the visibility first, then the recipient reads the list and creates the VM, and the plan of
// both projects that follows is empty.
func TestVmTemplateImagesRecipientLocalTerraform(t *testing.T) {
	t.Parallel()
	p := newVisPanel(t)
	p.vms = newSGPanel(t)
	visAdd(p, visTemplates, "golden-web")

	// found is the list of images of a provider and, in it, the template of the name.
	found := func(label, provider string) string {
		return fmt.Sprintf(`
data "prodata_images" %[1]q {
  %[2]s
}

locals {
  %[1]s = one([for i in data.prodata_images.%[1]s.images : i if i.vm_template_name == "golden-web"])
}
`, label, provider)
	}
	owner := []string{found("owner", ""),
		visHCL("vm_template", "test", "vm_template_id", "local.owner.vm_template_id", visTags("beta-102"))}
	recipient := fmt.Sprintf(`
provider "recipient" {
  api_base_url   = %q
  api_key_id     = "fake-key"
  api_secret_key = "fake-secret"
  region         = "TEST"
  project_tag    = "beta-102"
}
`, p.url) + found("recipient", "provider = recipient") + fmt.Sprintf(`
resource "prodata_vm" "test" {
  provider         = recipient
  name             = "from-template"
  image_id         = local.recipient.id
  cpu_cores        = 2
  ram              = 4
  disk_size        = 20
  disk_type        = "SSD"
  local_network_id = %d
  password         = "fake-password"
}
`, sgMainNetwork)

	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	resource.UnitTest(t, resource.TestCase{ProtoV6ProviderFactories: map[string]func() (tfprotov6.ProviderServer, error){
		"prodata":   providerserver.NewProtocol6WithError(New("test")()),
		"recipient": providerserver.NewProtocol6WithError(New("test")()),
	}, Steps: []resource.TestStep{
		{Config: visProvider(p, owner...)},
		{
			Config: visProvider(p, append(owner, recipient)...),
			Check: resource.TestCheckResourceAttrPair("prodata_vm.test", "image_id",
				"data.prodata_images.recipient", "images.1.id"),
		},
	}})
}
