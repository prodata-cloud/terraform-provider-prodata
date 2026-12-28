package provider

import (
	"fmt"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
)

const sgDataAddr = "data.prodata_security_groups.all"

// The data source gives a group shown to the project like an own one, without rules, names the owner
// of each, and its id is what an attachment takes.
func TestSecurityGroupsDataSourceLocalTerraformAttachesShownGroup(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	var vm *sgVM
	var nic int64
	p.do(func() {
		p.addGroup(1, "shared", "alpha-101", sgSSH).shownTo = []string{"beta-102"}
		p.addGroup(5, "own", "beta-102", sgWeb)
		vm = p.addVM("beta-102")
		nic = vm.mainInterface()
	})
	config := sgConfig(p,
		"data \"prodata_security_groups\" \"all\" {\n  project_tag = \"beta-102\"\n}\n",
		fmt.Sprintf("resource \"prodata_security_group_attachment\" \"test\" {\n"+
			"  security_group_id = one([for g in %s.security_groups : g.id if g.name == \"shared\"])\n"+
			"  vm_id             = %d\n  interface_id      = %d\n  project_tag       = \"beta-102\"\n}\n",
			sgDataAddr, vm.id, nic))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: resource.ComposeAggregateTestCheckFunc(
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.#", "2"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.0.id", "1"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.0.name", "shared"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.0.owner_project_tag", "alpha-101"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.1.id", "5"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.1.name", "own"),
		resource.TestCheckResourceAttr(sgDataAddr, "security_groups.1.owner_project_tag", "beta-102"),
		resource.TestCheckNoResourceAttr(sgDataAddr, "security_groups.0.rules.#"),
		resource.TestCheckNoResourceAttr(sgDataAddr, "security_groups.1.rules.#"),
		resource.TestCheckResourceAttr("prodata_security_group_attachment.test", "id", fmt.Sprintf("1/%d/%d", vm.id, nic)),
		p.check(func() error {
			if p.links[nic] != 1 {
				return fmt.Errorf("interface %d has group %d, want 1", nic, p.links[nic])
			}
			return nil
		}),
	)}}})
}

// A group of another project is listed only while it is shown.
func TestSecurityGroupsDataSourceLocalTerraformFollowsShowing(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	p.do(func() {
		p.addGroup(1, "shown", "alpha-101", sgSSH).shownTo = []string{"chosen"}
		p.addGroup(5, "own", "chosen", sgWeb)
		p.addGroup(6, "hidden", "alpha-101", sgPing)
	})
	config := sgConfig(p, "data \"prodata_security_groups\" \"all\" {}\n")
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(sgDataAddr, "security_groups.#", "2"),
			resource.TestCheckResourceAttr(sgDataAddr, "security_groups.0.id", "1"),
			resource.TestCheckResourceAttr(sgDataAddr, "security_groups.1.id", "5"),
		)},
		{PreConfig: func() { p.do(func() { p.groups[1].shownTo = nil }) }, Config: config,
			Check: resource.ComposeAggregateTestCheckFunc(
				resource.TestCheckResourceAttr(sgDataAddr, "security_groups.#", "1"),
				resource.TestCheckResourceAttr(sgDataAddr, "security_groups.0.id", "5"),
			)},
	}})
}
