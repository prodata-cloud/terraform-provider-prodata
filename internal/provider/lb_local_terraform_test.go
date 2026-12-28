package provider

import (
	"fmt"
	"strings"
	"testing"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
)

// The Terraform tests of load balancers run the real CLI against lbPanel, on the loopback, without
// TF_ACC.

const lbAddr = "prodata_lb.test"

// lbConfig is the provider block for the panel and the resources.
func lbConfig(p *lbPanel, resources ...string) string {
	return fmt.Sprintf(`
provider "prodata" {
  api_base_url   = %q
  api_key_id     = "fake-key"
  api_secret_key = "fake-secret"
  region         = "TEST"
  project_tag    = "chosen"
}
`, p.url) + strings.Join(resources, "\n")
}

// lbHCL is the load balancer "test" on network 10. backends is the body of backend_group and ports
// are the ports of the balancer, each forwarded to 8080; arguments are further lines.
func lbHCL(backends string, ports []int, arguments ...string) string {
	blocks := make([]string, len(ports))
	for i, port := range ports {
		blocks[i] = fmt.Sprintf("{ port = %d, target_port = 8080 }", port)
	}
	return fmt.Sprintf(`resource "prodata_lb" "test" {
  name          = "web"
  type          = "external"
  protocol      = "TCP"
  network_id    = 10
  port          = [%s]
  backend_group = { %s }
  %s
}
`, strings.Join(blocks, ", "), backends, strings.Join(arguments, "\n  "))
}

// lbUpdate expects the plan to change the load balancer in place.
func lbUpdate() resource.ConfigPlanChecks {
	return resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, lbAddr)}
}

// A load balancer that was last read as being configured, or as failed, is changed all the same: the
// status after the change is not the one before it.
func TestLbLocalTerraformUpdatesFromAnUnsettledStatus(t *testing.T) {
	t.Parallel()
	for _, status := range []string{client.LbStatusProcessing, client.LbStatusFail} {
		t.Run(status, func(t *testing.T) {
			t.Parallel()
			p := newLbPanel(t)
			config := func(ports ...int) string {
				return lbConfig(p, lbHCL(`vm_ids = ["guid-1"]`, ports))
			}
			sgTest(t, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(80)},
				{PreConfig: func() { p.do(func() { p.balancer().status = status }) }, Config: config(80, 443),
					ConfigPlanChecks: lbUpdate(),
					Check: resource.ComposeTestCheckFunc(
						resource.TestCheckResourceAttr(lbAddr, "status", "SUCCESS"),
						resource.TestCheckResourceAttr(lbAddr, "port.#", "2"),
					)},
			}})
		})
	}
}
