package provider

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"os/exec"
	"regexp"
	"slices"
	"strings"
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

// The Terraform tests of security groups run the real CLI against sgPanel, on the loopback, without
// TF_ACC.

// sgTest runs the steps with the Terraform CLI. It skips the test when there is no CLI: the testing
// library would download one. It sets no environment variable, which would keep tests from running
// in parallel: the library takes the CLI from PATH by itself.
func sgTest(t *testing.T, test resource.TestCase) {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	test.ProtoV6ProviderFactories = testAccProtoV6ProviderFactories
	resource.UnitTest(t, test)
}

// sgConfig is the provider block for the panel, with the project "chosen", and the resources.
func sgConfig(p *sgPanel, resources ...string) string {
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

// sgGroupHCL is a group; each rule is the body of one object of rules.
func sgGroupHCL(label, name string, rules ...string) string {
	body := ""
	for _, rule := range rules {
		body += "    {\n      " + strings.ReplaceAll(rule, ", ", "\n      ") + "\n    },\n"
	}
	return fmt.Sprintf("resource \"prodata_security_group\" %q {\n  name = %q\n  rules = [\n%s  ]\n}\n", label, name, body)
}

// sgBindingHCL is an attachment; the arguments are HCL expressions.
func sgBindingHCL(label, group, vm, nic string) string {
	return fmt.Sprintf("resource \"prodata_security_group_attachment\" %q {\n  security_group_id = %s\n  vm_id             = %s\n  interface_id      = %s\n}\n",
		label, group, vm, nic)
}

const (
	sgRuleSSH  = `direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "22"`
	sgRuleWeb  = `direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = "443"`
	sgRulePing = `direction = "in", action = "ACCEPT", protocol = "icmp"`
)

var (
	sgSSH  = client.SecurityGroupRule{Direction: "in", Action: "ACCEPT", Protocol: "tcp", DestinationPort: "22"}
	sgWeb  = client.SecurityGroupRule{Direction: "in", Action: "ACCEPT", Protocol: "tcp", DestinationPort: "443"}
	sgPing = client.SecurityGroupRule{Direction: "in", Action: "ACCEPT", Protocol: "icmp"}
)

// sgError matches the texts, in this order, in the output of Terraform, which wraps its lines.
func sgError(texts ...string) *regexp.Regexp {
	parts := make([]string, len(texts))
	for i, text := range texts {
		parts[i] = strings.Join(strings.Fields(regexp.QuoteMeta(text)), `\s+`)
	}
	return regexp.MustCompile(`(?s)` + strings.Join(parts, `.*`))
}

// sgActions are plan checks of one action for each of the addresses.
func sgActions(action plancheck.ResourceActionType, addresses ...string) []plancheck.PlanCheck {
	var out []plancheck.PlanCheck
	for _, address := range addresses {
		out = append(out, plancheck.ExpectResourceAction(address, action))
	}
	return out
}

func TestSecurityGroupsLocalTerraformLifecycle(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	var vm *sgVM
	var nic int64
	p.do(func() {
		vm = p.addVM("chosen")
		nic = vm.mainInterface()
	})
	config := func(name, port string) string {
		return sgConfig(p,
			sgGroupHCL("test", name, fmt.Sprintf(`direction = "in", action = "ACCEPT", protocol = "tcp", destination_port = %q`, port)),
			sgBindingHCL("test", "prodata_security_group.test.id", fmt.Sprint(vm.id), fmt.Sprint(nic)))
	}
	binding := fmt.Sprintf("7/%d/%d", vm.id, nic)
	sgTest(t, resource.TestCase{
		CheckDestroy: func(_ *terraform.State) error {
			p.mu.Lock()
			defer p.mu.Unlock()
			if len(p.groups) != 0 || len(p.links) != 0 {
				return fmt.Errorf("group or binding survived destroy")
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: config("web", "443"), Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr("prodata_security_group.test", "id", "7"),
				resource.TestCheckResourceAttr("prodata_security_group.test", "rules.#", "1"),
				resource.TestCheckResourceAttr("prodata_security_group.test", "rules.0.destination_port", "443"),
				resource.TestCheckResourceAttr("prodata_security_group_attachment.test", "id", binding))},
			{Config: config("renamed", "8443")},
			{ResourceName: "prodata_security_group.test", ImportState: true, ImportStateId: "7", ImportStateVerify: true},
			{ResourceName: "prodata_security_group_attachment.test", ImportState: true, ImportStateId: binding, ImportStateVerify: true},
			{PreConfig: func() { p.do(func() { p.groups[7].rules[0].DestinationPort = "9999" }) }, Config: config("renamed", "8443")},
		},
	})
	for prefix, want := range map[string]int{"POST security-groups": 1, "PUT security-groups/7/attachments/": 1, "DELETE security-groups/7/attachments/": 1} {
		if got := p.sent(prefix); got != want {
			t.Errorf("%s was sent %d times, want %d", prefix, got, want)
		}
	}
}

// A bad name, too many rules and a bad rule are refused before anything is created.
func TestSecurityGroupLocalTerraformRefusesInvalidConfig(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	rule := func(attributes string) string {
		return sgConfig(p, sgGroupHCL("test", "web", `direction = "in", action = "ACCEPT", `+attributes))
	}
	named := func(name string) string { return sgConfig(p, sgGroupHCL("test", name, sgRuleSSH)) }
	tooMany := make([]string, 201)
	for i := range tooMany {
		tooMany[i] = sgRuleSSH
	}
	refused := func(config, text string) resource.TestStep {
		return resource.TestStep{Config: config, ExpectError: sgError(text)}
	}
	// Terraform does not print the path of an attribute inside the rules list, so the text of the
	// error of a bad rule has to name it: the headline and then the path with the number of the rule.
	badRule := func(attributes, summary, attribute string) resource.TestStep {
		return resource.TestStep{Config: rule(attributes), ExpectError: sgError(summary, "Attribute rules[0]."+attribute+":")}
	}
	const (
		badPort    = "Invalid Firewall Port"
		badAddress = "Invalid Firewall Address"
		noProtocol = "Firewall Port Requires TCP or UDP"
	)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		refused(named(""), "Attribute name string length must be between 1 and 100"),
		refused(named("   "), "Attribute name Name must not be blank"),
		refused(named(strings.Repeat("a", 101)), "Attribute name string length must be between 1 and 100"),
		refused(sgConfig(p, sgGroupHCL("test", "web", tooMany...)), "Attribute rules list must contain at most 200"),
		badRule(`destination_port = "443"`, noProtocol, "destination_port"),
		badRule(`protocol = "icmp", destination_port = "443"`, noProtocol, "destination_port"),
		badRule(`protocol = "tcp", destination_port = "0"`, badPort, "destination_port"),
		badRule(`protocol = "tcp", destination_port = "65536"`, badPort, "destination_port"),
		badRule(`protocol = "tcp", source_port = "443:80"`, badPort, "source_port"),
		badRule(`source = "example.com"`, badAddress, "source"),
		badRule(`destination = "192.0.2.1-192.0.2.9"`, badAddress, "destination"),
	}})
	if changes := p.changes(); len(changes) != 0 {
		t.Errorf("a refused configuration changed the panel: %v", changes)
	}
}

// The error of a bad rule carries the path of the attribute that is wrong.
func TestSecurityGroupRefusedRuleNamesItsAttribute(t *testing.T) {
	ctx := context.Background()
	server, err := testAccProtoV6ProviderFactories["prodata"]()
	if err != nil {
		t.Fatal(err)
	}
	schemas, err := server.GetProviderSchema(ctx, &tfprotov6.GetProviderSchemaRequest{})
	if err != nil {
		t.Fatal(err)
	}
	group, ok := schemas.ResourceSchemas["prodata_security_group"].ValueType().(tftypes.Object)
	if !ok {
		t.Fatal("the schema of the group is not an object")
	}
	rules, ok := group.AttributeTypes["rules"].(tftypes.List)
	if !ok {
		t.Fatal("rules is not a list")
	}
	ruleType, ok := rules.ElementType.(tftypes.Object)
	if !ok {
		t.Fatal("a rule is not an object")
	}
	for _, tc := range []struct {
		attribute string
		values    map[string]string
	}{
		{"destination_port", map[string]string{"destination_port": "443"}},
		{"destination_port", map[string]string{"protocol": "icmp", "destination_port": "443"}},
		{"destination_port", map[string]string{"protocol": "tcp", "destination_port": "0"}},
		{"destination_port", map[string]string{"protocol": "tcp", "destination_port": "65536"}},
		{"source_port", map[string]string{"protocol": "tcp", "source_port": "443:80"}},
		{"source", map[string]string{"source": "example.com"}},
		{"destination", map[string]string{"destination": "192.0.2.1-192.0.2.9"}},
	} {
		rule := map[string]tftypes.Value{}
		for name, typ := range ruleType.AttributeTypes {
			rule[name] = tftypes.NewValue(typ, nil)
		}
		rule["direction"] = tftypes.NewValue(tftypes.String, "in")
		rule["action"] = tftypes.NewValue(tftypes.String, "ACCEPT")
		for name, value := range tc.values {
			rule[name] = tftypes.NewValue(tftypes.String, value)
		}
		values := map[string]tftypes.Value{}
		for name, typ := range group.AttributeTypes {
			values[name] = tftypes.NewValue(typ, nil)
		}
		values["name"] = tftypes.NewValue(tftypes.String, "web")
		values["rules"] = tftypes.NewValue(rules, []tftypes.Value{tftypes.NewValue(ruleType, rule)})
		config, err := tfprotov6.NewDynamicValue(group, tftypes.NewValue(group, values))
		if err != nil {
			t.Fatal(err)
		}
		resp, err := server.ValidateResourceConfig(ctx, &tfprotov6.ValidateResourceConfigRequest{TypeName: "prodata_security_group", Config: &config})
		if err != nil {
			t.Fatal(err)
		}
		want := tftypes.NewAttributePath().WithAttributeName("rules").WithElementKeyInt(0).WithAttributeName(tc.attribute)
		if len(resp.Diagnostics) != 1 || resp.Diagnostics[0].Severity != tfprotov6.DiagnosticSeverityError || !want.Equal(resp.Diagnostics[0].Attribute) {
			for _, d := range resp.Diagnostics {
				t.Logf("diagnostic: %s at %s", d.Summary, d.Attribute)
			}
			t.Errorf("%v: want one error at %s", tc.values, want)
		}
	}
}

// An import id of a wrong form is refused without asking the panel, and a group that does not
// exist is not imported.
func TestSecurityGroupLocalTerraformRefusesBadImports(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), sgBindingHCL("test", "42", "123", "456"))
	group := func(id, want string) resource.TestStep {
		return resource.TestStep{Config: config, ResourceName: "prodata_security_group.test", ImportState: true, ImportStateId: id, ExpectError: sgError(want)}
	}
	binding := func(id string) resource.TestStep {
		return resource.TestStep{Config: config, ResourceName: "prodata_security_group_attachment.test", ImportState: true, ImportStateId: id,
			ExpectError: regexp.MustCompile(`(?s)Invalid Import ID.*` + sgError("Expected group_id/vm_id/interface_id").String())}
	}
	malformed := func(id string) resource.TestStep {
		s := group(id, "")
		s.ExpectError = regexp.MustCompile(`(?s)Invalid Import ID.*` + sgError("Expected a positive security group ID").String())
		return s
	}
	asked := func(want int) func() {
		return func() {
			if got := p.sent(""); got != want {
				t.Errorf("the panel was asked %d times, want %d: %v", got, want, p.requests)
			}
		}
	}
	missing := group("999", "Cannot import non-existent remote object")
	missing.PreConfig = asked(0)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		malformed("abc"),
		malformed("0"),
		binding("42/123"),
		binding("42/123/0"),
		binding("a/b/c"),
		missing,
	}})
	asked(1)()
	if got := p.sent("GET security-groups/999"); got != 1 {
		t.Errorf("the missing group was read %d times", got)
	}
}

// A panel without the routes is an error, not a deletion: both resources stay in the state.
func TestSecurityGroupLocalTerraformKeepsStateWithoutTheRoutes(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	var vm *sgVM
	var nic int64
	p.do(func() {
		vm = p.addVM("chosen")
		nic = vm.mainInterface()
	})
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH),
		sgBindingHCL("test", "prodata_security_group.test.id", fmt.Sprint(vm.id), fmt.Sprint(nic)))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: func() { p.do(func() { p.noSecurityRoutes = true }) }, Config: config, PlanOnly: true,
			ExpectError: sgError("http 404")},
		// Were either resource gone from the state, this plan would create it.
		{PreConfig: func() { p.do(func() { p.noSecurityRoutes = false }) }, Config: config, PlanOnly: true},
	}})
	if p.sent("POST security-groups") != 1 {
		t.Errorf("the group was created again: %v", p.changes())
	}
}

// check is a step check of what the panel holds.
func (p *sgPanel) check(f func() error) resource.TestCheckFunc {
	return func(_ *terraform.State) error {
		p.mu.Lock()
		defer p.mu.Unlock()
		return f()
	}
}

func sgSameRules(where string, got []client.SecurityGroupRule, want ...client.SecurityGroupRule) error {
	if !slices.Equal(got, want) {
		return fmt.Errorf("%s has the rules %+v, want %+v", where, got, want)
	}
	return nil
}

// linked checks that the interface has the group and no other, 0 for no group. Lock held.
func (p *sgPanel) linked(interfaceID, groupID int64) error {
	if got := p.links[interfaceID]; got != groupID {
		return fmt.Errorf("interface %d has the group %d, want %d", interfaceID, got, groupID)
	}
	return nil
}

// client is a client of the panel in the project "chosen", to ask it what the provider would.
func (p *sgPanel) client() *client.Client {
	p.t.Helper()
	c, err := client.New(client.Config{APIBaseURL: p.url, APIKeyID: "fake-key", APISecretKey: "fake-secret", Region: "TEST", ProjectTag: "chosen"})
	if err != nil {
		p.t.Fatal(err)
	}
	return c
}

// sgVMs puts VMs in the project "chosen" and returns them.
func sgVMs(p *sgPanel, n int) []*sgVM {
	var vms []*sgVM
	p.do(func() {
		for range n {
			vms = append(vms, p.addVM("chosen"))
		}
	})
	return vms
}

const (
	sgGroupAddr   = "prodata_security_group.test"
	sgBindingAddr = "prodata_security_group_attachment.test"
	sgGroupID     = "prodata_security_group.test.id"
)

// The rules are stored as written, in their order, and the second plan is empty.
func TestSecurityGroupLocalTerraformKeepsRuleOrder(t *testing.T) {
	p := newSGPanel(t)
	config := sgConfig(p, sgGroupHCL("test", "web-tf",
		`direction = "in", action = "ACCEPT", protocol = "tcp", source = "192.0.2.0/24", destination_port = "443"`,
		`direction = "in", action = "DROP", protocol = "udp", destination_port = "53"`,
		`direction = "out", action = "REJECT", destination = "198.51.100.7"`))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: resource.ComposeTestCheckFunc(
		resource.TestCheckResourceAttr(sgGroupAddr, "id", "7"),
		p.check(func() error {
			if len(p.groups) != 1 {
				return fmt.Errorf("%d groups", len(p.groups))
			}
			return sgSameRules("the group", p.groups[7].rules,
				client.SecurityGroupRule{Direction: "in", Action: "ACCEPT", Protocol: "tcp", Source: "192.0.2.0/24", DestinationPort: "443"},
				client.SecurityGroupRule{Direction: "in", Action: "DROP", Protocol: "udp", DestinationPort: "53"},
				client.SecurityGroupRule{Direction: "out", Action: "REJECT", Destination: "198.51.100.7"})
		}),
	)}}})
}

// The bounds of the name and of the number of rules.
func TestSecurityGroupLocalTerraformAcceptsTheBounds(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	long := strings.Repeat("b", 100)
	many := make([]string, 200)
	for i := range many {
		many[i] = sgRuleSSH
	}
	config := sgConfig(p, sgGroupHCL("short", "a", sgRuleSSH), sgGroupHCL("long", long, sgRuleSSH),
		sgGroupHCL("empty", "empty"), sgGroupHCL("many", "many", many...))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: p.check(func() error {
		for name, rules := range map[string]int{"a": 1, long: 1, "empty": 0, "many": 200} {
			id, g := p.groupNamed(name)
			if id == 0 || len(g.rules) != rules {
				return fmt.Errorf("group %q: id %d, group %+v, want %d rules", name, id, g, rules)
			}
		}
		return nil
	})}}})
}

// A name that the company has already is refused, and nothing goes to the state.
func TestSecurityGroupLocalTerraformRefusesATakenName(t *testing.T) {
	p := newSGPanel(t)
	p.do(func() { p.addGroup(42, "web-tf", "another", sgSSH) })
	config := sgConfig(p, sgGroupHCL("test", "web-tf", sgRuleSSH))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ExpectError: sgError("api error [614] (http 400)")},
		{Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, sgGroupAddr)}},
	}})
}

// A rename and new rules change the group in place, on every interface it is attached to.
func TestSecurityGroupLocalTerraformChangesAttachedGroupInPlace(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vms := sgVMs(p, 2)
	nics := []int64{vms[0].mainInterface(), vms[1].mainInterface()}
	config := func(name string, rules ...string) string {
		return sgConfig(p, sgGroupHCL("test", name, rules...),
			sgBindingHCL("test", sgGroupID, fmt.Sprint(vms[0].id), fmt.Sprint(nics[0])),
			sgBindingHCL("second", sgGroupID, fmt.Sprint(vms[1].id), fmt.Sprint(nics[1])))
	}
	want := func(rules ...client.SecurityGroupRule) resource.TestCheckFunc {
		return p.check(func() error {
			return errors.Join(sgSameRules("the group", p.groups[7].rules, rules...),
				sgSameRules("the first interface", p.applied[nics[0]], rules...),
				sgSameRules("the second interface", p.applied[nics[1]], rules...))
		})
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config("web", sgRuleSSH, sgRuleWeb), Check: want(sgSSH, sgWeb)},
		{Config: config("web-2", sgRulePing, sgRuleSSH),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(sgActions(plancheck.ResourceActionUpdate, sgGroupAddr),
				sgActions(plancheck.ResourceActionNoop, sgBindingAddr, "prodata_security_group_attachment.second")...)},
			Check: resource.ComposeTestCheckFunc(resource.TestCheckResourceAttr(sgGroupAddr, "id", "7"), want(sgPing, sgSSH))},
	}})
}

// A rule removed in the panel comes back.
func TestSecurityGroupLocalTerraformRestoresRemovedRule(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH, sgRuleWeb))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: func() { p.do(func() { p.groups[7].rules = p.groups[7].rules[:1] }) }, Config: config,
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, sgGroupAddr)},
			Check:            p.check(func() error { return sgSameRules("the group", p.groups[7].rules, sgSSH, sgWeb) })},
	}})
}

// An attached group cannot be emptied.
func TestSecurityGroupLocalTerraformRefusesToEmptyAnAttachedGroup(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	config := func(rules ...string) string {
		return sgConfig(p, sgGroupHCL("test", "web", rules...), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(sgRuleSSH)},
		{Config: config(), ExpectError: sgError("api error [609] (http 400)")},
		// The first plan of a PlanOnly step does not refresh: the state has the rule still.
		{PreConfig: func() {
			p.do(func() {
				if err := errors.Join(sgSameRules("the group", p.groups[7].rules, sgSSH),
					sgSameRules("the interface", p.applied[nic], sgSSH), p.linked(nic, 7)); err != nil {
					t.Error(err)
				}
			})
		}, Config: config(sgRuleSSH), PlanOnly: true},
	}})
}

// A group is attached to a running VM that had none.
func TestSecurityGroupLocalTerraformAttachesToARunningVM(t *testing.T) {
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: func(*terraform.State) error {
		got, err := p.client().GetSecurityGroupAttachment(context.Background(), 7, vm.id, nic, nil)
		if err != nil {
			return err
		}
		if want := (client.SecurityGroupAttachment{GroupID: 7, VmID: vm.id, InterfaceID: nic}); *got != want {
			return fmt.Errorf("attachment %+v, want %+v", *got, want)
		}
		return p.check(func() error {
			if len(p.links) != 1 || p.vms[vm.id].status != "RUNNING" {
				return fmt.Errorf("links %v, VM %s", p.links, p.vms[vm.id].status)
			}
			return p.linked(nic, 7)
		})(nil)
	}}}})
}

// One group, two VMs with two interfaces each, four attachments in one apply.
func TestSecurityGroupLocalTerraformAttachesInParallel(t *testing.T) {
	p := newSGPanel(t)
	vms := sgVMs(p, 2)
	var nics []int64
	resources := []string{sgGroupHCL("test", "web", sgRuleSSH)}
	p.do(func() {
		for i, vm := range vms {
			second := p.addNIC(vm, sgOtherNetwork, fmt.Sprintf("192.168.%d.%d", sgOtherNetwork, vm.id), "")
			for j, nic := range []int64{vm.mainInterface(), second} {
				nics = append(nics, nic)
				resources = append(resources, sgBindingHCL(fmt.Sprintf("b%d%d", i, j), sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
			}
		}
	})
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: sgConfig(p, resources...), Check: p.check(func() error {
		slices.Sort(nics)
		if got := p.linksOf(7); !slices.Equal(got, nics) {
			return fmt.Errorf("the group is on %v, want %v", got, nics)
		}
		return nil
	})}}})
}

// A group without rules cannot be attached.
func TestSecurityGroupLocalTerraformRefusesToAttachAnEmptyGroup(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	config := sgConfig(p, sgGroupHCL("test", "web"), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(vm.mainInterface())))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ExpectError: sgError("api error [609] (http 400)")},
		{PreConfig: func() {
			p.do(func() {
				if len(p.links) != 0 {
					t.Errorf("links %v", p.links)
				}
			})
		}, Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, sgBindingAddr)}},
	}})
}

// An interface with another group is not taken over.
func TestSecurityGroupLocalTerraformLeavesAnotherGroup(t *testing.T) {
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	p.do(func() {
		p.addGroup(3, "a", "chosen", sgSSH)
		p.link(3, nic)
	})
	config := sgConfig(p, sgGroupHCL("test", "b", sgRuleWeb), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ExpectError: sgError("api error [631] (http 400)")},
		{PreConfig: func() {
			p.do(func() {
				if err := p.linked(nic, 3); err != nil {
					t.Error(err)
				}
			})
		}, Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, sgBindingAddr)}},
	}})
}

// The groups of the local and of the public interface of one VM are independent.
func TestSecurityGroupLocalTerraformDetachesOneInterface(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	p.do(func() { p.attachPublicIP(vm, sgPublicIPID) })
	nic, public := vm.mainInterface(), vm.publicInterface
	groups := []string{sgGroupHCL("test", "local", sgRuleSSH), sgGroupHCL("public", "public", sgRuleWeb),
		sgBindingHCL("public", "prodata_security_group.public.id", fmt.Sprint(vm.id), fmt.Sprint(public))}
	local := sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic))
	linked := func(wantLocal string) resource.TestCheckFunc {
		return p.check(func() error {
			localGroup, _ := p.groupNamed(wantLocal)
			publicGroup, _ := p.groupNamed("public")
			return errors.Join(p.linked(nic, localGroup), p.linked(public, publicGroup))
		})
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: sgConfig(p, append(slices.Clone(groups), local)...), Check: linked("local")},
		{Config: sgConfig(p, groups...), Check: linked("")},
	}})
}

// Destroy of an attachment whose interface got another group in the panel leaves that group.
func TestSecurityGroupLocalTerraformDoesNotClearAReplacedBinding(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	p.do(func() { p.addGroup(3, "b", "chosen", sgWeb) })
	config := sgConfig(p, sgGroupHCL("test", "a", sgRuleSSH), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	sgTest(t, resource.TestCase{
		// The destroy is to go by the state as it was read before the panel changed.
		AdditionalCLIOptions: &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}},
		Steps: []resource.TestStep{
			{Config: config},
			{PreConfig: func() { p.do(func() { p.link(3, nic) }) }, Config: config, Destroy: true,
				ExpectError: sgError("api error [631] (http 400)")},
			{PreConfig: func() {
				p.do(func() {
					if err := p.linked(nic, 3); err != nil {
						t.Error(err)
					}
					p.link(p.lastGroup, nic) // give the binding back, so that the test can clean up
				})
			}, Config: config, PlanOnly: true},
		},
	})
}

// Destroy deletes a group that is attached nowhere.
func TestSecurityGroupLocalTerraformDeletesAGroup(t *testing.T) {
	p := newSGPanel(t)
	sgTest(t, resource.TestCase{
		CheckDestroy: func(*terraform.State) error {
			if _, err := p.client().GetSecurityGroup(context.Background(), 7, nil); !client.IsSecurityGroupNotFound(err) {
				return fmt.Errorf("the group is read with %v, want 703", err)
			}
			return nil
		},
		Steps: []resource.TestStep{{Config: sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH))}},
	})
}

// A group that somebody attached in the panel is not deleted, and the error of the
// panel reaches the user whole.
func TestSecurityGroupLocalTerraformKeepsAGroupAttachedInThePanel(t *testing.T) {
	t.Parallel()
	const text = "The security group is attached to a virtual machine and cannot be deleted"
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	p.do(func() { p.inUseText = text })
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: func() { p.do(func() { p.link(7, nic) }) }, Config: config, Destroy: true,
			ExpectError: sgError("api error [610] (http 400): " + text)},
		{PreConfig: func() {
			p.do(func() {
				if p.groups[7] == nil {
					t.Fatal("the group is gone")
				}
				if err := errors.Join(sgSameRules("the group", p.groups[7].rules, sgSSH), p.linked(nic, 7)); err != nil {
					t.Error(err)
				}
				p.unlink(nic) // so that the test can clean up
			})
		}, Config: config, PlanOnly: true},
	}})
}

// A group that another project shows is attached, read and detached from the VM's project,
// with no access to the group itself.
func TestSecurityGroupLocalTerraformAttachesAShownGroup(t *testing.T) {
	p := newSGPanel(t)
	var vm *sgVM
	p.do(func() {
		p.addGroup(42, "shared", "p1", sgSSH).shownTo = []string{"p2"}
		vm = p.addVM("p2")
	})
	nic := vm.mainInterface()
	binding := fmt.Sprintf("resource \"prodata_security_group_attachment\" \"test\" {\n  security_group_id = 42\n  vm_id = %d\n  interface_id = %d\n  project_tag = \"p2\"\n}\n", vm.id, nic)
	sgTest(t, resource.TestCase{
		CheckDestroy: p.check(func() error {
			return errors.Join(p.linked(nic, 0), sgSameRules("the group", p.groups[42].rules, sgSSH))
		}),
		Steps: []resource.TestStep{{Config: sgConfig(p, binding), Check: p.check(func() error { return p.linked(nic, 42) })}},
	})
	path := fmt.Sprintf("security-groups/42/attachments/%d/%d", vm.id, nic)
	if got := p.changes(); !slices.Equal(got, []string{"PUT " + path, "DELETE " + path}) {
		t.Errorf("changes %v", got)
	}
}

// A group of the panel is imported without a change.
func TestSecurityGroupLocalTerraformImportsAGroup(t *testing.T) {
	p := newSGPanel(t)
	p.do(func() { p.addGroup(42, "web", "chosen", sgSSH, sgWeb) })
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH, sgRuleWeb))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ResourceName: sgGroupAddr, ImportState: true, ImportStateId: "42", ImportStatePersist: true},
		{Config: config, PlanOnly: true},
	}})
	// The only change is the destroy at the end of the test.
	if got := p.changes(); !slices.Equal(got, []string{"DELETE security-groups/42"}) {
		t.Errorf("changes %v", got)
	}
}

// An attachment made in the panel is imported without a change.
func TestSecurityGroupLocalTerraformImportsAnAttachment(t *testing.T) {
	p := newSGPanel(t)
	p.do(func() {
		p.addGroup(42, "web", "chosen", sgSSH)
		p.lastVM, p.lastInterface = 122, 455
		p.addVM("chosen")
		p.link(42, 456)
	})
	config := sgConfig(p, sgBindingHCL("test", "42", "123", "456"))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config, ResourceName: sgBindingAddr, ImportState: true, ImportStateId: "42/123/456", ImportStatePersist: true},
		{Config: config, PlanOnly: true},
	}})
	if got := p.changes(); !slices.Equal(got, []string{"DELETE security-groups/42/attachments/123/456"}) {
		t.Errorf("changes %v", got)
	}
}

// A rule change that one of the hypervisors refuses leaves the old rules stored, and the next
// apply sends the new ones to every interface.
func TestSecurityGroupLocalTerraformRepeatsAPartlyFailedChange(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vms := sgVMs(p, 2)
	nics := []int64{vms[0].mainInterface(), vms[1].mainInterface()}
	config := func(rule string) string {
		return sgConfig(p, sgGroupHCL("test", "web", rule),
			sgBindingHCL("test", sgGroupID, fmt.Sprint(vms[0].id), fmt.Sprint(nics[0])),
			sgBindingHCL("second", sgGroupID, fmt.Sprint(vms[1].id), fmt.Sprint(nics[1])))
	}
	holds := func(stored, first, second client.SecurityGroupRule) error {
		return errors.Join(sgSameRules("the group", p.groups[7].rules, stored),
			sgSameRules("the first interface", p.applied[nics[0]], first),
			sgSameRules("the second interface", p.applied[nics[1]], second))
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(sgRuleSSH)},
		{PreConfig: func() { p.do(func() { p.refusing[nics[1]] = true }) }, Config: config(sgRuleWeb),
			ExpectError: sgError("api error [632] (http 400)")},
		// The first plan of a PlanOnly step does not refresh: the state has the old rules.
		{PreConfig: func() {
			p.do(func() {
				if err := holds(sgSSH, sgWeb, sgSSH); err != nil {
					t.Error(err)
				}
				delete(p.refusing, nics[1])
			})
		}, Config: config(sgRuleSSH), PlanOnly: true},
		{Config: config(sgRuleWeb),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, sgGroupAddr)},
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(sgGroupAddr, "rules.0.destination_port", "443"),
				p.check(func() error { return holds(sgWeb, sgWeb, sgWeb) }))},
	}})
}

// An attach and a detach that the hypervisor refuses change nothing and can be repeated.
func TestSecurityGroupLocalTerraformRepeatsARefusedAttachAndDetach(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	group := sgGroupHCL("test", "web", sgRuleSSH)
	with := sgConfig(p, group, sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	without := sgConfig(p, group)
	refuse := func(refusing bool, want int64) func() {
		return func() {
			p.do(func() {
				if err := p.linked(nic, want); err != nil {
					t.Error(err)
				}
				p.refusing[nic] = refusing
			})
		}
	}
	refused := sgError("api error [632] (http 400)")
	planned := func(action plancheck.ResourceActionType) resource.ConfigPlanChecks {
		return resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(action, sgBindingAddr)}
	}
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{PreConfig: refuse(true, 0), Config: with, ExpectError: refused},
		{PreConfig: refuse(false, 0), Config: with, PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: planned(plancheck.ResourceActionCreate)},
		{Config: with},
		{PreConfig: refuse(true, 7), Config: without, ExpectError: refused},
		// The binding is in the state still: the plan destroys it.
		{PreConfig: refuse(false, 7), Config: without, PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: planned(plancheck.ResourceActionDestroy)},
		{Config: without, Check: p.check(func() error { return p.linked(nic, 0) })},
	}})
}

// A group and an attachment deleted in the panel are planned to be created anew.
func TestSecurityGroupLocalTerraformRecreatesWhatThePanelDeleted(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm := sgVMs(p, 1)[0]
	nic := vm.mainInterface()
	config := sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config},
		{PreConfig: func() {
			p.do(func() {
				p.unlink(nic)
				delete(p.groups, 7)
			})
		}, Config: config, PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, sgGroupAddr, sgBindingAddr)}},
		{Config: config, Check: p.check(func() error { return p.linked(nic, 8) })},
	}})
}

func sgVMHCL(networkID int64, extra string) string {
	return sgNamedVMHCL("test", "web-1", networkID, extra)
}

func sgNamedVMHCL(label, name string, networkID int64, extra string) string {
	return fmt.Sprintf(`resource "prodata_vm" %q {
  name             = %q
  image_id         = 1
  cpu_cores        = 2
  ram              = 4
  disk_size        = 20
  disk_type        = "SSD"
  local_network_id = %d
  password         = "fake-password"
  %s
}
`, label, name, networkID, extra)
}

const (
	sgVMAddr = "prodata_vm.test"
	sgVMID   = "prodata_vm.test.id"
)

// theVM is the only VM of the panel. Lock held.
func (p *sgPanel) theVM() (*sgVM, error) {
	if len(p.vms) != 1 {
		return nil, fmt.Errorf("%d VMs, want one", len(p.vms))
	}
	for _, vm := range p.vms {
		return vm, nil
	}
	return nil, nil
}

// sgAttr checks an attribute of a resource against a value the panel holds.
func (p *sgPanel) sgAttr(address, attribute string, want func(vm *sgVM) int64) resource.TestCheckFunc {
	return func(state *terraform.State) error {
		var value string
		if err := p.check(func() error {
			vm, err := p.theVM()
			if err == nil {
				value = fmt.Sprint(want(vm))
			}
			return err
		})(state); err != nil {
			return err
		}
		return resource.TestCheckResourceAttr(address, attribute, value)(state)
	}
}

// The resource and the data source give the id of the interface in the VM's network, not of
// the one that has the gateway, and the id of the public interface; groups go to these interfaces.
func TestSecurityGroupLocalTerraformVMInterfaceIDs(t *testing.T) {
	p := newSGPanel(t)
	var extra int64
	p.do(func() {
		p.onCreateVM = func(vm *sgVM) {
			extra = p.addNIC(vm, 30, "192.168.30.5", "192.168.30.1")
			slices.Reverse(vm.nics) // the panel lists the one with the gateway first
		}
	})
	config := sgConfig(p, sgVMHCL(sgMainNetwork, fmt.Sprintf("public_ip_id = %d", sgPublicIPID)),
		"data \"prodata_vm\" \"test\" {\n  id = "+sgVMID+"\n}\n",
		sgGroupHCL("test", "web", sgRuleSSH),
		sgBindingHCL("test", sgGroupID, sgVMID, "prodata_vm.test.primary_interface_id"),
		sgBindingHCL("public", sgGroupID, sgVMID, "data.prodata_vm.test.public_interface_id"))
	main := func(vm *sgVM) int64 { return vm.mainInterface() }
	public := func(vm *sgVM) int64 { return vm.publicInterface }
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: resource.ComposeTestCheckFunc(
		p.sgAttr(sgVMAddr, "primary_interface_id", main),
		p.sgAttr("data.prodata_vm.test", "primary_interface_id", main),
		p.sgAttr(sgVMAddr, "public_interface_id", public),
		p.sgAttr("data.prodata_vm.test", "public_interface_id", public),
		p.check(func() error {
			vm, err := p.theVM()
			if err != nil {
				return err
			}
			if vm.publicInterface == 0 || vm.mainInterface() == extra || len(p.links) != 2 {
				return fmt.Errorf("public %d, main %d, extra %d, links %v", vm.publicInterface, vm.mainInterface(), extra, p.links)
			}
			return errors.Join(p.linked(vm.mainInterface(), 7), p.linked(vm.publicInterface, 7), p.linked(extra, 0))
		}),
	)}}})
}

// A VM without a public IP has no public interface id, and the second plan is empty.
func TestSecurityGroupLocalTerraformVMWithoutPublicIP(t *testing.T) {
	p := newSGPanel(t)
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: sgConfig(p, sgVMHCL(sgMainNetwork, "")), Check: resource.ComposeTestCheckFunc(
		resource.TestCheckNoResourceAttr(sgVMAddr, "public_interface_id"),
		p.sgAttr(sgVMAddr, "primary_interface_id", func(vm *sgVM) int64 { return vm.mainInterface() }),
	)}}})
}

// A VM, its public IP, a group and the attachment to the public interface in one apply.
func TestSecurityGroupLocalTerraformPublicInterfaceInOneApply(t *testing.T) {
	p := newSGPanel(t)
	config := sgConfig(p, sgVMHCL(sgMainNetwork, ""),
		fmt.Sprintf("resource \"prodata_public_ip_attachment\" \"test\" {\n  vm_id        = %s\n  public_ip_id = %d\n}\n", sgVMID, sgPublicIPID),
		sgGroupHCL("test", "web", sgRuleSSH),
		sgBindingHCL("test", sgGroupID, sgVMID, "prodata_public_ip_attachment.test.interface_id"))
	public := func(vm *sgVM) int64 { return vm.publicInterface }
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{Config: config, Check: resource.ComposeTestCheckFunc(
		p.sgAttr("prodata_public_ip_attachment.test", "interface_id", public),
		p.sgAttr(sgBindingAddr, "interface_id", public),
		func(*terraform.State) error {
			var vmID, group, linkedTo int64
			p.do(func() {
				if vm, err := p.theVM(); err == nil {
					vmID, group, linkedTo = vm.id, p.links[vm.publicInterface], vm.publicInterface
				}
			})
			vm, err := p.client().GetVm(context.Background(), vmID, nil)
			if err != nil {
				return err
			}
			if group != 7 || vm.PublicIP != sgPublicIP || vm.PublicInterfaceID == nil || *vm.PublicInterfaceID != linkedTo {
				return fmt.Errorf("group %d on the public interface %d; the VM answers %+v", group, linkedTo, vm)
			}
			return nil
		},
	)}}})
}

// moveOrder is what the panel was asked to do to move vm and the group of its main interface, which
// was old before: "move", then "detach" from old, and "attach" to the interface it has now. Any
// other change of an attachment of vm comes as the request itself. Lock held.
func (p *sgPanel) moveOrder(requests []string, vm *sgVM, group, old int64) []string {
	now := vm.mainInterface()
	var order []string
	for _, request := range requests {
		switch {
		case request == fmt.Sprintf("PUT vms/%d/primary-local-network", vm.id):
			order = append(order, "move")
		case request == fmt.Sprintf("PUT security-groups/%d/attachments/%d/%d", group, vm.id, now):
			order = append(order, "attach")
		case request == fmt.Sprintf("DELETE security-groups/%d/attachments/%d/%d", group, vm.id, old):
			order = append(order, "detach")
		case !strings.HasPrefix(request, "GET ") && strings.Contains(request, fmt.Sprintf("/attachments/%d/", vm.id)):
			order = append(order, request)
		}
	}
	return order
}

// movedWithGroup checks a VM after its move to sgOtherNetwork: one interface there, with the group
// and its rules, and the old one without; the panel was asked in the order move, detach, attach.
// Lock held.
func (p *sgPanel) movedWithGroup(requests []string, vm *sgVM, group, old int64) error {
	now := vm.mainInterface()
	order := p.moveOrder(requests, vm, group, old)
	p.t.Logf("%s, order: %v", vm.name, order)
	if now == old || vm.networkID != sgOtherNetwork || !slices.Equal(order, []string{"move", "detach", "attach"}) {
		return fmt.Errorf("%s: interface %d -> %d in network %d, order %v", vm.name, old, now, vm.networkID, order)
	}
	return errors.Join(p.linked(now, group), p.linked(old, 0),
		sgSameRules("the new interface of "+vm.name, p.applied[now], p.groups[group].rules...))
}

// filteredAtStart makes every start of a VM check that its main interface has the group and its
// rules then, and counts the starts per VM. group says which group that is. Lock held.
func (p *sgPanel) filteredAtStart(group func(vm *sgVM) int64, starts map[string]int) {
	p.onStartVM = func(vm *sgVM) {
		starts[vm.name]++
		nic, want := vm.mainInterface(), group(vm)
		if p.links[nic] != want {
			p.t.Errorf("%s was started with the group %d on its main interface, want %d", vm.name, p.links[nic], want)
			return
		}
		if err := sgSameRules("the main interface of "+vm.name+" at its start", p.applied[nic], p.groups[want].rules...); err != nil {
			p.t.Error(err)
		}
	}
}

// A VM moves to another network, and the binding to its main interface follows in place: the
// group is on the new interface before the VM is started, and nothing detaches it before the move.
func TestSecurityGroupLocalTerraformGroupFollowsAMove(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	config := func(networkID int64) string {
		return sgConfig(p, sgVMHCL(networkID, ""), sgGroupHCL("test", "web", sgRuleSSH),
			sgBindingHCL("test", sgGroupID, sgVMID, "prodata_vm.test.primary_interface_id"))
	}
	var old int64
	var before int
	starts := map[string]int{}
	main := func(vm *sgVM) int64 { return vm.mainInterface() }
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(sgMainNetwork), Check: p.check(func() error {
			vm, err := p.theVM()
			if err != nil {
				return err
			}
			old, before = vm.mainInterface(), len(p.requests)
			return p.linked(old, 7)
		})},
		{PreConfig: func() { p.do(func() { p.filteredAtStart(func(*sgVM) int64 { return 7 }, starts) }) },
			Config: config(sgOtherNetwork),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(sgActions(plancheck.ResourceActionUpdate, sgVMAddr),
				sgActions(plancheck.ResourceActionUpdate, sgBindingAddr)...)},
			Check: resource.ComposeTestCheckFunc(
				p.sgAttr(sgVMAddr, "primary_interface_id", main),
				p.sgAttr(sgBindingAddr, "interface_id", main),
				p.check(func() error {
					vm, err := p.theVM()
					if err != nil {
						return err
					}
					if starts[vm.name] != 1 {
						return fmt.Errorf("the VM was started %d times", starts[vm.name])
					}
					return p.movedWithGroup(p.requests[before:], vm, 7, old)
				}),
			)},
	}})
}

// vmNamed is the VM of that name. Lock held.
func (p *sgPanel) vmNamed(name string) *sgVM {
	for _, vm := range p.vms {
		if vm.name == name {
			return vm
		}
	}
	p.t.Errorf("the panel has no VM %s", name)
	return &sgVM{}
}

// A move that the panel refuses, at its check or while it moves, leaves the group on the
// interface the VM had, and the next apply moves both.
func TestSecurityGroupLocalTerraformKeepsTheGroupWhenAMoveFails(t *testing.T) {
	t.Parallel()
	const (
		backend = "The virtual machine is a backend of a load balancer"
		refused = "Unable to move the virtual machine to another network"
		shared  = int64(42)
	)
	p := newSGPanel(t)
	p.do(func() { p.addGroup(shared, "shared", "p1", sgSSH).shownTo = []string{"chosen"} })
	names := []string{"web-a", "web-b", "web-c"}
	config := func(networkID int64) string {
		own := func(label string) string {
			return sgBindingHCL(label, sgGroupID, "prodata_vm."+label+".id", "prodata_vm."+label+".primary_interface_id")
		}
		return sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH),
			sgNamedVMHCL("a", names[0], networkID, ""), own("a"),
			sgNamedVMHCL("b", names[1], networkID, ""), own("b"),
			sgNamedVMHCL("c", names[2], networkID, ""),
			sgBindingHCL("c", fmt.Sprint(shared), "prodata_vm.c.id", "prodata_vm.c.primary_interface_id"))
	}
	var addresses []string
	for _, label := range []string{"a", "b", "c"} {
		addresses = append(addresses, "prodata_vm."+label, "prodata_security_group_attachment."+label)
	}

	old := map[string]int64{}
	groups := map[string]int64{}
	starts := map[string]int{}
	var before int
	var errorsSeen int
	// untouched holds the panel to what it was before the refused apply.
	untouched := func() {
		for _, request := range p.requests[before:] {
			if !strings.HasPrefix(request, "GET ") && strings.Contains(request, "/attachments/") {
				t.Errorf("an attachment was changed by a refused apply: %s", request)
			}
		}
		for _, name := range names {
			vm := p.vmNamed(name)
			if vm.networkID != sgMainNetwork || len(vm.nics) != 1 || vm.mainInterface() != old[name] || vm.status != "RUNNING" {
				t.Errorf("%s is %s in network %d with the interfaces %v, want RUNNING with %d", name, vm.status, vm.networkID, vm.nics, old[name])
			}
			if err := errors.Join(p.linked(old[name], groups[name]),
				sgSameRules("the interface of "+name, p.applied[old[name]], sgSSH)); err != nil {
				t.Error(err)
			}
			var cycle []string
			for _, request := range p.requests[before:] {
				if request == fmt.Sprintf("POST vms/%d/stop", vm.id) || request == fmt.Sprintf("POST vms/%d/start", vm.id) {
					cycle = append(cycle, request[strings.LastIndex(request, "/")+1:])
				}
			}
			want := []string{"stop", "start"}
			if name == names[0] {
				want = nil
			}
			if !slices.Equal(cycle, want) {
				t.Errorf("%s: power calls %v, want %v", name, cycle, want)
			}
		}
	}

	sgTest(t, resource.TestCase{
		// The one error of the test is the refused apply: it says each refusal of the three VMs.
		ErrorCheck: func(err error) error {
			errorsSeen++
			count := func(text string) int { return len(sgError(text).FindAllString(err.Error(), -1)) }
			if count(backend) != 1 || count(refused) != 2 {
				return fmt.Errorf("want %q once and %q twice: %w", backend, refused, err)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: config(sgMainNetwork), Check: p.check(func() error {
				before = len(p.requests)
				for _, name := range names {
					old[name] = p.vmNamed(name).mainInterface()
					groups[name] = p.links[old[name]]
				}
				own, _ := p.groupNamed("web")
				if groups[names[0]] != own || groups[names[1]] != own || groups[names[2]] != shared {
					return fmt.Errorf("groups of the VMs %v", groups)
				}
				return nil
			})},
			{PreConfig: func() {
				p.do(func() {
					p.refusals[fmt.Sprintf("PUT vms/%d/primary-local-network", p.vmNamed(names[0]).id)] =
						sgRefusal{status: http.StatusConflict, code: 964}
					p.refusingMove[p.vmNamed(names[1]).id] = true
					p.groups[shared].shownTo = nil
				})
			}, Config: config(sgOtherNetwork)},
			// The first plan of a PlanOnly step does not refresh: the state has the old network and
			// the old interfaces.
			{PreConfig: func() {
				p.do(func() {
					if errorsSeen != 1 {
						t.Errorf("%d refused applies, want one", errorsSeen)
					}
					untouched()
				})
			}, Config: config(sgMainNetwork), PlanOnly: true},
			{PreConfig: func() {
				p.do(func() {
					before = len(p.requests)
					clear(p.refusals)
					clear(p.refusingMove)
					p.groups[shared].shownTo = []string{"chosen"}
					p.filteredAtStart(func(vm *sgVM) int64 { return groups[vm.name] }, starts)
				})
			}, Config: config(sgOtherNetwork),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, addresses...)},
				Check: p.check(func() error {
					var failed []error
					for _, name := range names {
						vm := p.vmNamed(name)
						if starts[name] != 1 {
							failed = append(failed, fmt.Errorf("%s was started %d times", name, starts[name]))
						}
						failed = append(failed, p.movedWithGroup(p.requests[before:], vm, groups[name], old[name]))
					}
					return errors.Join(failed...)
				})},
		},
	})
}

// A move that went through while the VM did not start, or while the panel failed to confirm
// the attachment, leaves the group on the new interface; the next apply records it.
func TestSecurityGroupLocalTerraformConfirmsTheGroupAfterAMove(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	config := func(networkID int64) string {
		return sgConfig(p, sgVMHCL(networkID, ""), sgGroupHCL("test", "web", sgRuleSSH),
			sgBindingHCL("test", sgGroupID, sgVMID, "prodata_vm.test.primary_interface_id"))
	}
	var vm *sgVM
	var old, now int64
	var before int
	main := func(vm *sgVM) int64 { return vm.mainInterface() }
	// filtered checks that the VM is in the network, and that its main interface, the only one with
	// a group, has the group and its rules. Lock held.
	filtered := func(status string, networkID int64) error {
		nic := vm.mainInterface()
		if vm.status != status || vm.networkID != networkID || !slices.Equal(p.linksOf(7), []int64{nic}) {
			return fmt.Errorf("the VM is %s in network %d, the group is on %v, want %s in %d and %d",
				vm.status, vm.networkID, p.linksOf(7), status, networkID, nic)
		}
		return sgSameRules("the main interface", p.applied[nic], sgSSH)
	}
	// notDetached checks that nothing detached the group from the interface the VM has now.
	notDetached := func() error {
		if request := fmt.Sprintf("DELETE security-groups/7/attachments/%d/%d", vm.id, vm.mainInterface()); slices.Contains(p.requests[before:], request) {
			return fmt.Errorf("the group was detached from the new interface: %s", request)
		}
		return nil
	}
	planned := func(action plancheck.ResourceActionType) []plancheck.PlanCheck {
		return sgActions(action, sgBindingAddr)
	}
	var changes int
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(sgMainNetwork), Check: p.check(func() error {
			var err error
			if vm, err = p.theVM(); err != nil {
				return err
			}
			old = vm.mainInterface()
			return filtered("RUNNING", sgMainNetwork)
		})},
		// Case 1: the start after the move is refused for good.
		{PreConfig: func() {
			p.do(func() {
				p.refusals[fmt.Sprintf("POST vms/%d/start", vm.id)] = sgRefusal{status: http.StatusForbidden, code: 714}
			})
		}, Config: config(sgOtherNetwork), Check: resource.ComposeTestCheckFunc(
			p.sgAttr(sgBindingAddr, "interface_id", main),
			p.check(func() error {
				now = vm.mainInterface()
				if now == old {
					return fmt.Errorf("the VM was not moved")
				}
				return filtered("STOPPED", sgOtherNetwork)
			}),
		)},
		{PreConfig: func() {
			p.do(func() { clear(p.refusals) })
			changes = len(p.changes())
		}, Config: config(sgOtherNetwork), Check: p.check(func() error {
			return filtered("STOPPED", sgOtherNetwork)
		})},
		// Case 2: the panel fails to confirm the attachment to the interface of the next move.
		{PreConfig: func() {
			if got := p.changes(); len(got) != changes {
				t.Errorf("an apply of the same configuration changed %v", got[changes:])
			}
			p.do(func() {
				vm.status = "RUNNING"
				old, before = vm.mainInterface(), len(p.requests)
				p.refusals[fmt.Sprintf("PUT security-groups/7/attachments/%d/%d", vm.id, p.lastInterface+1)] =
					sgRefusal{status: http.StatusInternalServerError, code: 627}
			})
		}, Config: config(sgMainNetwork), ExpectError: sgError("Unable to Attach Security Group")},
		// The state has the old interface still: before a refresh the plan moves the attachment,
		// after it the old interface is gone and the plan creates the attachment.
		{PreConfig: func() {
			p.do(func() {
				now = vm.mainInterface()
				if now == old {
					t.Error("the VM was not moved")
				}
				if err := errors.Join(filtered("RUNNING", sgMainNetwork), notDetached()); err != nil {
					t.Error(err)
				}
			})
		}, Config: config(sgMainNetwork), PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPreRefresh:  planned(plancheck.ResourceActionUpdate),
				PostApplyPostRefresh: planned(plancheck.ResourceActionCreate),
			}},
		{PreConfig: func() { p.do(func() { clear(p.refusals) }) }, Config: config(sgMainNetwork),
			Check: resource.ComposeTestCheckFunc(
				p.sgAttr(sgBindingAddr, "interface_id", main),
				p.check(func() error { return errors.Join(filtered("RUNNING", sgMainNetwork), notDetached()) }),
			)},
	}})
}

// sgBinding is the path of the binding of a group to an interface of a VM.
func sgBinding(group, vm, nic int64) string {
	return fmt.Sprintf("security-groups/%d/attachments/%d/%d", group, vm, nic)
}

// twoInterfaces puts a running VM with the local interfaces x and y in the project "chosen".
func (p *sgPanel) twoInterfaces() (vm *sgVM, x, y int64) {
	p.do(func() {
		vm = p.addVM("chosen")
		x = vm.mainInterface()
		y = p.addNIC(vm, sgOtherNetwork, fmt.Sprintf("192.168.%d.%d", sgOtherNetwork, vm.id), "")
	})
	return vm, x, y
}

// hasGroup checks that the interface has the group of that name and its rules, or for "" neither.
// Lock held.
func (p *sgPanel) hasGroup(nic int64, name string) error {
	var id int64
	var rules []client.SecurityGroupRule
	if name != "" {
		var g *sgGroup
		if id, g = p.groupNamed(name); g == nil {
			return fmt.Errorf("the panel has no group %s", name)
		}
		rules = g.rules
	}
	return errors.Join(p.linked(nic, id), sgSameRules(fmt.Sprintf("interface %d", nic), p.applied[nic], rules...))
}

// detachedFirst checks that both requests were sent since before, the detach ahead of the attach.
// Lock held.
func (p *sgPanel) detachedFirst(before int, detach, attach string) error {
	sent := p.requests[before:]
	d, a := slices.Index(sent, "DELETE "+detach), slices.Index(sent, "PUT "+attach)
	if d < 0 || a < 0 || d > a {
		return fmt.Errorf("want DELETE %s and then PUT %s, the panel was asked %v", detach, attach, sent)
	}
	return nil
}

// attachmentChanges is the requests since before that changed an attachment. Lock held.
func (p *sgPanel) attachmentChanges(before int) []string {
	var out []string
	for _, request := range p.requests[before:] {
		if !strings.HasPrefix(request, "GET ") && strings.Contains(request, "/attachments/") {
			out = append(out, request)
		}
	}
	return out
}

// Two attachments that exchange their interfaces in one apply: each interface ends with its group
// when the panel takes the removal from it before the installation on it. In the other order one
// interface is left without a group, the next plan shows that, and the next apply puts it back.
func TestSecurityGroupLocalTerraformSwapsInterfaces(t *testing.T) {
	t.Parallel()
	const a, b = "prodata_security_group_attachment.a", "prodata_security_group_attachment.b"
	for _, tc := range []struct {
		name           string
		groupA, groupB string   // the groups of the two attachments, by label and name alike
		groups         []string // their HCL
	}{
		{"one group", "one", "one", []string{sgGroupHCL("one", "one", sgRuleSSH)}},
		{"different groups", "one", "two", []string{sgGroupHCL("one", "one", sgRuleSSH), sgGroupHCL("two", "two", sgRuleWeb)}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			p := newSGPanel(t)
			vm, x, y := p.twoInterfaces()
			config := func(nicA, nicB int64) string {
				return sgConfig(p, append(slices.Clone(tc.groups),
					sgBindingHCL("a", "prodata_security_group."+tc.groupA+".id", fmt.Sprint(vm.id), fmt.Sprint(nicA)),
					sgBindingHCL("b", "prodata_security_group."+tc.groupB+".id", fmt.Sprint(vm.id), fmt.Sprint(nicB)))...)
			}
			holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
			state := func(nicA, nicB int64) resource.TestCheckFunc {
				return resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(a, "interface_id", fmt.Sprint(nicA)),
					resource.TestCheckResourceAttr(b, "interface_id", fmt.Sprint(nicB)))
			}
			groupIDs := func() (int64, int64) {
				idA, _ := p.groupNamed(tc.groupA)
				idB, _ := p.groupNamed(tc.groupB)
				return idA, idB
			}
			// Only the attachment b is missing: the plan creates it and does nothing else.
			untouched := []string{a}
			for _, group := range slices.Compact([]string{tc.groupA, tc.groupB}) {
				untouched = append(untouched, "prodata_security_group."+group)
			}
			onlyBIsMissing := resource.ConfigPlanChecks{PostApplyPostRefresh: append(sgActions(plancheck.ResourceActionCreate, b),
				sgActions(plancheck.ResourceActionNoop, untouched...)...)}
			var before int

			// The exchange back, with the removal of a from y held until b has tried to attach there.
			exchangeBack := resource.TestStep{
				PreConfig: func() {
					p.do(func() {
						if err := holds(tc.groupB, tc.groupA); err != nil {
							t.Error(err)
						}
						p.anyOrder()
						idA, idB := groupIDs()
						p.handleAfter("DELETE "+sgBinding(idA, vm.id, y), "PUT "+sgBinding(idB, vm.id, y))
					})
				},
				Config: config(x, y),
			}
			steps := []resource.TestStep{
				{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
					p.check(func() error { return holds(tc.groupA, tc.groupB) }))},
				// Each installation waits for the removal from the same interface.
				{PreConfig: func() {
					p.do(func() {
						before = len(p.requests)
						idA, idB := groupIDs()
						p.handleAfter("PUT "+sgBinding(idB, vm.id, x), "DELETE "+sgBinding(idA, vm.id, x))
						p.handleAfter("PUT "+sgBinding(idA, vm.id, y), "DELETE "+sgBinding(idB, vm.id, y))
					})
				}, Config: config(y, x),
					ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, a, b)},
					Check: resource.ComposeTestCheckFunc(state(y, x), p.check(func() error {
						idA, idB := groupIDs()
						var count error
						if got := p.attachmentChanges(before); len(got) != 4 {
							count = fmt.Errorf("want two removals and two installations, the panel was asked %v", got)
						}
						return errors.Join(count,
							p.detachedFirst(before, sgBinding(idA, vm.id, x), sgBinding(idA, vm.id, y)),
							p.detachedFirst(before, sgBinding(idB, vm.id, y), sgBinding(idB, vm.id, x)),
							holds(tc.groupB, tc.groupA))
					}))},
			}
			if tc.groupA == tc.groupB {
				// The installation of b finds its group there still, and the removal of a takes it.
				exchangeBack.Check = resource.ComposeTestCheckFunc(state(x, y),
					p.check(func() error { return holds(tc.groupA, "") }))
				// The plan without a refresh is empty: the state has both attachments.
				exchangeBack.ExpectNonEmptyPlan = true
				exchangeBack.ConfigPlanChecks = onlyBIsMissing
				steps = append(steps, exchangeBack)
			} else {
				// The installation of b is refused: the group of a is there still.
				exchangeBack.ExpectError = sgError("Unable to Attach Security Group", "api error [631] (http 400)")
				steps = append(steps, exchangeBack, resource.TestStep{
					PreConfig: func() {
						p.do(func() {
							if err := holds(tc.groupA, ""); err != nil {
								t.Error(err)
							}
						})
					},
					Config: config(x, y), PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: onlyBIsMissing,
				})
			}
			steps = append(steps, resource.TestStep{
				PreConfig: func() { p.do(p.anyOrder) },
				Config:    config(x, y),
				Check: resource.ComposeTestCheckFunc(state(x, y),
					p.check(func() error { return holds(tc.groupA, tc.groupB) })),
			})
			sgTest(t, resource.TestCase{Steps: steps})
		})
	}
}

// A change of interface_id that the hypervisor refuses at one of its two calls: a refused removal
// leaves the group where it was, a refused installation leaves it on neither interface.
func TestSecurityGroupLocalTerraformRefusedChangeOfTheInterface(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm, x, y := p.twoInterfaces()
	config := func(nic int64) string {
		return sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	}
	holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
	state := func(nic int64) resource.TestCheckFunc {
		return resource.TestCheckResourceAttr(sgBindingAddr, "interface_id", fmt.Sprint(nic))
	}
	refused := func(summary string) *regexp.Regexp {
		return sgError(summary, "api error [632] (http 400)")
	}
	var before int
	// prepare says whether the hypervisor refuses to change x in the step, and checks what the
	// interfaces have before it.
	prepare := func(refusing bool, onX, onY string) func() {
		return func() {
			p.do(func() {
				if err := holds(onX, onY); err != nil {
					t.Error(err)
				}
				p.refusing[x] = refusing
				before = len(p.requests)
			})
		}
	}
	// asked checks the changes of attachments that the step before made the panel do.
	asked := func(want ...string) {
		p.do(func() {
			if got := p.attachmentChanges(before); !slices.Equal(got, want) {
				t.Errorf("the panel was asked %v, want %v", got, want)
			}
		})
	}
	onX, onY := sgBinding(7, vm.id, x), sgBinding(7, vm.id, y)

	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(x), Check: p.check(func() error { return holds("web", "") })},
		// The removal from x is refused: nothing goes to y.
		{PreConfig: prepare(true, "web", ""), Config: config(y), ExpectError: refused("Unable to Detach Security Group")},
		// The first plan of a PlanOnly step does not refresh: the state has x.
		{PreConfig: func() {
			asked("DELETE " + onX)
			prepare(false, "web", "")()
		}, Config: config(x), PlanOnly: true},
		// The same refusal, and a repeated apply once it is over.
		{PreConfig: prepare(true, "web", ""), Config: config(y), ExpectError: refused("Unable to Detach Security Group")},
		{PreConfig: prepare(false, "web", ""), Config: config(y),
			Check: resource.ComposeTestCheckFunc(state(y), p.check(func() error { return holds("", "web") }))},
		// The installation on x is refused, after the group has left y.
		{PreConfig: prepare(true, "", "web"), Config: config(x), ExpectError: refused("Unable to Attach Security Group")},
		// Before a refresh the plan moves the attachment, after it the plan creates it.
		{PreConfig: func() {
			asked("DELETE "+onY, "PUT "+onX)
			prepare(true, "", "")()
		}, Config: config(x), PlanOnly: true, ExpectNonEmptyPlan: true,
			ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: sgActions(plancheck.ResourceActionCreate, sgBindingAddr)}},
		{PreConfig: prepare(false, "", ""), Config: config(x),
			Check: resource.ComposeTestCheckFunc(state(x), p.check(func() error { return holds("web", "") }))},
		// A destroy after a refused removal takes the group off and deletes it.
		{PreConfig: prepare(true, "web", ""), Config: config(y), ExpectError: refused("Unable to Detach Security Group")},
		{PreConfig: prepare(false, "web", ""), Config: config(y), Destroy: true, Check: p.check(func() error {
			if len(p.links) != 0 || len(p.groups) != 0 {
				return fmt.Errorf("after destroy the panel has the links %v and %d groups", p.links, len(p.groups))
			}
			return nil
		})},
	}})
}

// An exchange of interfaces that the hypervisor refuses at one call of one attachment, and then the
// same configuration applied again. The panel keeps a binding by group and interface, so two
// attachments of one group on one interface are one binding to it.
func TestSecurityGroupLocalTerraformRepeatsARefusedExchange(t *testing.T) {
	t.Parallel()
	const a, b = "prodata_security_group_attachment.a", "prodata_security_group_attachment.b"
	state := func(nicA, nicB int64) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(a, "interface_id", fmt.Sprint(nicA)),
			resource.TestCheckResourceAttr(b, "interface_id", fmt.Sprint(nicB)))
	}
	refusal := func(summary, code string) string {
		return sgError(summary, "api error ["+code+"] (http 400)").String()
	}
	hypervisor := sgRefusal{status: http.StatusBadRequest, code: 632}

	t.Run("one group", func(t *testing.T) {
		t.Parallel()
		p := newSGPanel(t)
		vm, x, y := p.twoInterfaces()
		config := func(nicA, nicB int64) string {
			return sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH),
				sgBindingHCL("a", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nicA)),
				sgBindingHCL("b", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nicB)))
		}
		holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
		onX, onY := sgBinding(7, vm.id, x), sgBinding(7, vm.id, y)
		var before int
		// prepare checks what the interfaces have after the step before and sets the refusals of
		// the next one.
		prepare := func(haveX, haveY string, refused ...string) func() {
			return func() {
				p.do(func() {
					if err := holds(haveX, haveY); err != nil {
						t.Error(err)
					}
					p.anyOrder()
					clear(p.refusals)
					for _, request := range refused {
						p.refusals[request] = hypervisor
					}
					before = len(p.requests)
				})
			}
		}
		asked := func(want ...string) error {
			if got := p.attachmentChanges(before); !slices.Equal(got, want) {
				return fmt.Errorf("the panel was asked %v, want %v", got, want)
			}
			return nil
		}
		// Only one attachment is missing: the plan creates it and does nothing else.
		onlyMissing := func(missing, other string) resource.ConfigPlanChecks {
			return resource.ConfigPlanChecks{PostApplyPostRefresh: append(sgActions(plancheck.ResourceActionCreate, missing),
				sgActions(plancheck.ResourceActionNoop, other, sgGroupAddr)...)}
		}

		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
				p.check(func() error { return holds("web", "web") }))},
			// The installation of a on y is refused, after its group has left x, where b has put
			// the group again.
			{PreConfig: func() {
				prepare("web", "web", "PUT "+onY)()
				p.do(func() {
					p.handleAfter("PUT "+onX, "DELETE "+onX)
					p.handleAfter("PUT "+onY, "DELETE "+onY)
				})
			}, Config: config(y, x), ExpectError: regexp.MustCompile(refusal("Unable to Attach Security Group", "632"))},
			// The interface that a has in the state belongs to b now, so a is to be created.
			{PreConfig: prepare("web", "", "PUT "+onY), Config: config(y, x), PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: onlyMissing(a, b)},
			// The repeated apply detaches nothing.
			{PreConfig: prepare("web", ""), Config: config(y, x), Check: resource.ComposeTestCheckFunc(state(y, x),
				p.check(func() error { return errors.Join(asked("PUT "+onY), holds("web", "web")) }))},
			// The removal of a from y is refused during the exchange back: b has already recorded y.
			{PreConfig: prepare("web", "web", "DELETE "+onY), Config: config(x, y),
				ExpectError: regexp.MustCompile(refusal("Unable to Detach Security Group", "632"))},
			// The known remainder: the repeated apply succeeds, takes the group off y for a and
			// leaves b without it. The next plan shows that.
			{PreConfig: func() {
				p.do(func() {
					if slices.Contains(p.requests[before:], "PUT "+onX) {
						t.Errorf("a was attached after a refused removal: %v", p.attachmentChanges(before))
					}
				})
				prepare("", "web")()
			}, Config: config(x, y), ExpectNonEmptyPlan: true, ConfigPlanChecks: onlyMissing(b, a),
				Check: resource.ComposeTestCheckFunc(state(x, y),
					p.check(func() error { return errors.Join(asked("DELETE "+onY, "PUT "+onX), holds("web", "")) }))},
			{PreConfig: prepare("web", ""), Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
				p.check(func() error { return errors.Join(asked("PUT "+onY), holds("web", "web")) }))},
		}})
	})

	// With two groups the other attachment is refused with 631, so nothing is lost silently.
	t.Run("different groups", func(t *testing.T) {
		t.Parallel()
		p := newSGPanel(t)
		vm, x, y := p.twoInterfaces()
		config := func(nicA, nicB int64) string {
			return sgConfig(p, sgGroupHCL("one", "one", sgRuleSSH), sgGroupHCL("two", "two", sgRuleWeb),
				sgBindingHCL("a", "prodata_security_group.one.id", fmt.Sprint(vm.id), fmt.Sprint(nicA)),
				sgBindingHCL("b", "prodata_security_group.two.id", fmt.Sprint(vm.id), fmt.Sprint(nicB)))
		}
		holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
		var before int
		var oneOnY string
		detach := refusal("Unable to Detach Security Group", "632")
		attach := refusal("Unable to Attach Security Group", "631")

		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
				p.check(func() error { return holds("one", "two") }))},
			// The removal of a from x is refused: b leaves y and finds the group of a on x.
			{PreConfig: func() {
				p.do(func() {
					idA, _ := p.groupNamed("one")
					p.refusals["DELETE "+sgBinding(idA, vm.id, x)] = hypervisor
					oneOnY = "PUT " + sgBinding(idA, vm.id, y)
					before = len(p.requests)
				})
			}, Config: config(y, x), ExpectError: regexp.MustCompile(
				`(?s)` + detach + `.*` + attach + `|` + attach + `.*` + detach)},
			{PreConfig: func() {
				p.do(func() {
					if slices.Contains(p.requests[before:], oneOnY) {
						t.Errorf("a was attached after a refused removal: %v", p.attachmentChanges(before))
					}
					if err := holds("one", ""); err != nil {
						t.Error(err)
					}
					clear(p.refusals)
					idA, _ := p.groupNamed("one")
					idB, _ := p.groupNamed("two")
					p.handleAfter("PUT "+sgBinding(idB, vm.id, x), "DELETE "+sgBinding(idA, vm.id, x))
				})
			}, Config: config(y, x), Check: resource.ComposeTestCheckFunc(state(y, x),
				p.check(func() error { return holds("two", "one") }))},
		}})
	})
}

// Attachments made with count over a list of interfaces: the removal of the first element of the
// list shifts the others, and the group that is to stay on an interface is there after one apply.
func TestSecurityGroupLocalTerraformShiftsAListOfInterfaces(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm, x, y := p.twoInterfaces()
	config := func(nics ...int64) string {
		list := make([]string, len(nics))
		for i, nic := range nics {
			list[i] = fmt.Sprint(nic)
		}
		return sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), fmt.Sprintf(`resource "prodata_security_group_attachment" "test" {
  count             = %d
  security_group_id = %s
  vm_id             = %d
  interface_id      = [%s][count.index]
}
`, len(nics), sgGroupID, vm.id, strings.Join(list, ", ")))
	}
	holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
	var before int
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(x, y), Check: p.check(func() error { return holds("web", "web") })},
		// The installation on y waits for the removal from y.
		{PreConfig: func() {
			p.do(func() {
				before = len(p.requests)
				p.handleAfter("PUT "+sgBinding(7, vm.id, y), "DELETE "+sgBinding(7, vm.id, y))
			})
		}, Config: config(y),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: append(
				sgActions(plancheck.ResourceActionUpdate, sgBindingAddr+"[0]"),
				sgActions(plancheck.ResourceActionDestroy, sgBindingAddr+"[1]")...)},
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(sgBindingAddr+".0", "interface_id", fmt.Sprint(y)),
				func(state *terraform.State) error {
					if _, ok := state.RootModule().Resources[sgBindingAddr+".1"]; ok {
						return errors.New("the second attachment is in the state still")
					}
					return nil
				},
				p.check(func() error {
					return errors.Join(p.detachedFirst(before, sgBinding(7, vm.id, x), sgBinding(7, vm.id, y)), holds("", "web"))
				}),
			)},
	}})
}

// A change of interface_id of a group that the project of the VM is no longer shown is refused
// before anything is detached: the group could not be attached again.
func TestSecurityGroupLocalTerraformKeepsAGroupNoLongerShown(t *testing.T) {
	t.Parallel()
	const a, b = "prodata_security_group_attachment.a", "prodata_security_group_attachment.b"
	// The group 42 of another project, shown to the project of the VM, which names it by number.
	shared := func(t *testing.T) (p *sgPanel, vm *sgVM, x, y int64) {
		p = newSGPanel(t)
		p.do(func() { p.addGroup(42, "shared", "p1", sgSSH).shownTo = []string{"chosen"} })
		vm, x, y = p.twoInterfaces()
		return p, vm, x, y
	}
	show := func(p *sgPanel, projects ...string) { p.groups[42].shownTo = projects }
	state := func(nicA, nicB int64) resource.TestCheckFunc {
		return resource.ComposeTestCheckFunc(
			resource.TestCheckResourceAttr(a, "interface_id", fmt.Sprint(nicA)),
			resource.TestCheckResourceAttr(b, "interface_id", fmt.Sprint(nicB)))
	}
	// notShown is the refusal of the change of an attachment that was to leave the interface.
	notShown := func(left int64) string {
		return sgError("Unable to Attach Security Group", "api error [714] (http 403)",
			fmt.Sprintf("did not detach the group from interface %d.", left)).String()
	}
	either := func(first, second string) *regexp.Regexp {
		return regexp.MustCompile(`(?s)` + first + `.*` + second + `|` + second + `.*` + first)
	}
	// untouched checks that the panel was not asked to change a binding of the group 42.
	untouched := func(t *testing.T, p *sgPanel, before int) {
		t.Helper()
		for _, request := range p.attachmentChanges(before) {
			if strings.Contains(request, " security-groups/42/") {
				t.Errorf("the panel was asked %s", request)
			}
		}
	}

	t.Run("one attachment", func(t *testing.T) {
		t.Parallel()
		p, vm, x, y := shared(t)
		config := func(nic int64) string {
			return sgConfig(p, sgBindingHCL("test", "42", fmt.Sprint(vm.id), fmt.Sprint(nic)))
		}
		holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
		at := func(nic int64) resource.TestCheckFunc {
			return resource.TestCheckResourceAttr(sgBindingAddr, "interface_id", fmt.Sprint(nic))
		}
		var before int
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config(x), Check: p.check(func() error { return holds("shared", "") })},
			{PreConfig: func() {
				p.do(func() {
					show(p)
					before = len(p.requests)
				})
			}, Config: config(y), ExpectError: regexp.MustCompile(notShown(x)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, sgBindingAddr)}},
			// The first plan of a PlanOnly step does not refresh: the state has x.
			{PreConfig: func() {
				p.do(func() {
					untouched(t, p, before)
					if err := holds("shared", ""); err != nil {
						t.Error(err)
					}
				})
			}, Config: config(x), PlanOnly: true},
			{PreConfig: func() { p.do(func() { show(p, "chosen") }) }, Config: config(y),
				Check: resource.ComposeTestCheckFunc(at(y), p.check(func() error { return holds("", "shared") }))},
		}})
	})

	// The interface that each attachment moves to has the group already, by the other one.
	t.Run("exchange", func(t *testing.T) {
		t.Parallel()
		p, vm, x, y := shared(t)
		config := func(nicA, nicB int64) string {
			return sgConfig(p, sgBindingHCL("a", "42", fmt.Sprint(vm.id), fmt.Sprint(nicA)),
				sgBindingHCL("b", "42", fmt.Sprint(vm.id), fmt.Sprint(nicB)))
		}
		holds := func() error { return errors.Join(p.hasGroup(x, "shared"), p.hasGroup(y, "shared")) }
		var before int
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y), p.check(holds))},
			{PreConfig: func() {
				p.do(func() {
					show(p)
					before = len(p.requests)
				})
			}, Config: config(y, x), ExpectError: either(notShown(x), notShown(y))},
			{PreConfig: func() {
				p.do(func() {
					untouched(t, p, before)
					if err := holds(); err != nil {
						t.Error(err)
					}
				})
			}, Config: config(x, y), PlanOnly: true},
			// Each installation waits for the removal from the same interface.
			{PreConfig: func() {
				p.do(func() {
					show(p, "chosen")
					p.handleAfter("PUT "+sgBinding(42, vm.id, x), "DELETE "+sgBinding(42, vm.id, x))
					p.handleAfter("PUT "+sgBinding(42, vm.id, y), "DELETE "+sgBinding(42, vm.id, y))
				})
			}, Config: config(y, x), Check: resource.ComposeTestCheckFunc(state(y, x), p.check(holds))},
		}})
	})

	// The other attachment is of a group of the VM's own project: it leaves its interface and finds
	// the new one taken.
	t.Run("different groups", func(t *testing.T) {
		t.Parallel()
		p, vm, x, y := shared(t)
		config := func(nicA, nicB int64) string {
			return sgConfig(p, sgGroupHCL("two", "two", sgRuleWeb),
				sgBindingHCL("a", "42", fmt.Sprint(vm.id), fmt.Sprint(nicA)),
				sgBindingHCL("b", "prodata_security_group.two.id", fmt.Sprint(vm.id), fmt.Sprint(nicB)))
		}
		holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
		taken := sgError("Unable to Attach Security Group", "api error [631] (http 400)").String()
		var before int
		sgTest(t, resource.TestCase{Steps: []resource.TestStep{
			{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
				p.check(func() error { return holds("shared", "two") }))},
			{PreConfig: func() {
				p.do(func() {
					show(p)
					before = len(p.requests)
				})
			}, Config: config(y, x), ExpectError: either(notShown(x), taken)},
			// The group of b has left y, so b is to be created.
			{PreConfig: func() {
				p.do(func() {
					untouched(t, p, before)
					if err := holds("shared", ""); err != nil {
						t.Error(err)
					}
				})
			}, Config: config(y, x), PlanOnly: true, ExpectNonEmptyPlan: true,
				ConfigPlanChecks: resource.ConfigPlanChecks{PostApplyPostRefresh: append(
					sgActions(plancheck.ResourceActionUpdate, a), sgActions(plancheck.ResourceActionCreate, b)...)}},
			{Config: config(x, y), Check: resource.ComposeTestCheckFunc(state(x, y),
				p.check(func() error { return holds("shared", "two") }))},
		}})
	})
}

// After a refused installation the configuration goes back to the interface that the group has left:
// the attachment is created there, and nothing is detached.
func TestSecurityGroupLocalTerraformReturnsToTheInterfaceTheGroupLeft(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	vm, x, y := p.twoInterfaces()
	config := func(nic int64) string {
		return sgConfig(p, sgGroupHCL("test", "web", sgRuleSSH), sgBindingHCL("test", sgGroupID, fmt.Sprint(vm.id), fmt.Sprint(nic)))
	}
	holds := func(onX, onY string) error { return errors.Join(p.hasGroup(x, onX), p.hasGroup(y, onY)) }
	var before int
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(x), Check: p.check(func() error { return holds("web", "") })},
		{PreConfig: func() { p.do(func() { p.refusing[y] = true }) }, Config: config(y),
			ExpectError: sgError("Unable to Attach Security Group", "api error [632] (http 400)")},
		{PreConfig: func() {
			p.do(func() {
				if err := holds("", ""); err != nil {
					t.Error(err)
				}
				p.refusing[y] = false
				before = len(p.requests)
			})
		}, Config: config(x),
			ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionCreate, sgBindingAddr)},
			Check: resource.ComposeTestCheckFunc(
				resource.TestCheckResourceAttr(sgBindingAddr, "interface_id", fmt.Sprint(x)),
				p.check(func() error {
					var removed error
					if got, want := p.attachmentChanges(before), []string{"PUT " + sgBinding(7, vm.id, x)}; !slices.Equal(got, want) {
						removed = fmt.Errorf("the panel was asked %v, want %v", got, want)
					}
					return errors.Join(removed, holds("web", ""))
				}),
			)},
	}})
}

// sgWatch follows the applies of one attachment of the group "web", on the interface x or y.
type sgWatch struct {
	t      *testing.T
	p      *sgPanel
	vm     *sgVM
	x, y   int64
	before int // the number of requests the panel had got before the apply in hand
}

func newSGWatch(t *testing.T) *sgWatch {
	p := newSGPanel(t)
	vm, x, y := p.twoInterfaces()
	return &sgWatch{t: t, p: p, vm: vm, x: x, y: y}
}

// config is the group and its attachment to the interface that the HCL expression nic names.
func (w *sgWatch) config(nic string, more ...string) string {
	return sgConfig(w.p, append(more, sgGroupHCL("test", "web", sgRuleSSH),
		sgBindingHCL("test", sgGroupID, fmt.Sprint(w.vm.id), nic))...)
}

// put is the request that installs the group on the interface.
func (w *sgWatch) put(nic int64) string { return "PUT " + sgBinding(7, w.vm.id, nic) }

// refusedMove are the requests of a move from x to y that y refuses.
func (w *sgWatch) refusedMove() []string {
	return []string{"DELETE " + sgBinding(7, w.vm.id, w.x), w.put(w.y)}
}

// left checks which changes of attachments the apply in hand asked for, and on which interface it
// left the group. Lock held.
func (w *sgWatch) left(onX, onY string, changes ...string) func() error {
	return func() error {
		var asked error
		if got := w.p.attachmentChanges(w.before); !slices.Equal(got, changes) {
			asked = fmt.Errorf("the panel was asked %v, want %v", got, changes)
		}
		return errors.Join(asked, w.p.hasGroup(w.x, onX), w.p.hasGroup(w.y, onY))
	}
}

// next runs the check of the apply that failed, if one is given, and sets which interfaces the panel
// refuses in the apply to come.
func (w *sgWatch) next(failed func() error, refused ...int64) func() {
	return func() {
		w.p.do(func() {
			if failed != nil {
				if err := failed(); err != nil {
					w.t.Error(err)
				}
			}
			clear(w.p.refusing)
			for _, nic := range refused {
				w.p.refusing[nic] = true
			}
			w.before = len(w.p.requests)
		})
	}
}

// Without a refresh, the attachment whose new interface refused the group stays in the state with the
// interface the group has left. When the configuration names that interface again, the apply puts
// the group back or fails, whether or not the plan knows the value.
func TestSecurityGroupLocalTerraformAppliesAgainWithoutARefresh(t *testing.T) {
	t.Parallel()
	refused := sgError("Unable to Attach Security Group", "api error [632] (http 400)")
	withoutRefresh := &resource.AdditionalCLIOptions{Plan: resource.PlanOptions{NoRefresh: true}}
	// ordinary is a plan with a refresh, and what it has for the attachment.
	ordinary := func(action plancheck.ResourceActionType) resource.TestStep {
		return resource.TestStep{RefreshState: true, ExpectNonEmptyPlan: action != plancheck.ResourceActionNoop,
			RefreshPlanChecks: resource.RefreshPlanChecks{PostRefresh: sgActions(action, sgBindingAddr)}}
	}
	unknown := func(attribute string) plancheck.PlanCheck {
		return plancheck.ExpectUnknownValue(sgBindingAddr, tfjsonpath.New(attribute))
	}
	update := plancheck.ExpectResourceAction(sgBindingAddr, plancheck.ResourceActionUpdate)

	t.Run("unknown at plan", func(t *testing.T) {
		t.Parallel()
		w := newSGWatch(t)
		config := func(nic int64) string {
			return w.config("terraform_data.nic.output",
				fmt.Sprintf("resource \"terraform_data\" \"nic\" {\n  input = %d\n}\n", nic))
		}
		inPlace := resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{update, unknown("interface_id")}}
		sgTest(t, resource.TestCase{AdditionalCLIOptions: withoutRefresh, Steps: []resource.TestStep{
			{Config: config(w.x), Check: w.p.check(w.left("web", "", w.put(w.x)))},
			{PreConfig: w.next(nil, w.y), Config: config(w.y), ExpectError: refused},
			{PreConfig: w.next(w.left("", "", w.refusedMove()...)), Config: config(w.x), ConfigPlanChecks: inPlace,
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(sgBindingAddr, "interface_id", fmt.Sprint(w.x)),
					w.p.check(w.left("web", "", w.put(w.x))),
				)},
			ordinary(plancheck.ResourceActionNoop),
			{PreConfig: w.next(nil, w.y), Config: config(w.y), ExpectError: refused},
			{PreConfig: w.next(w.left("", "", w.refusedMove()...), w.x), Config: config(w.x),
				ConfigPlanChecks: inPlace, ExpectError: refused},
			func() resource.TestStep {
				step := ordinary(plancheck.ResourceActionCreate)
				step.PreConfig = w.next(w.left("", "", w.put(w.x)))
				return step
			}(),
		}})
	})

	t.Run("known at plan", func(t *testing.T) {
		t.Parallel()
		w := newSGWatch(t)
		config := func(nic int64) string { return w.config(fmt.Sprint(nic)) }
		inPlace := func(nic int64) resource.ConfigPlanChecks {
			return resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{update, unknown("id"),
				plancheck.ExpectKnownValue(sgBindingAddr, tfjsonpath.New("interface_id"), knownvalue.Int64Exact(nic))}}
		}
		sgTest(t, resource.TestCase{AdditionalCLIOptions: withoutRefresh, Steps: []resource.TestStep{
			{Config: config(w.x), Check: w.p.check(w.left("web", "", w.put(w.x)))},
			ordinary(plancheck.ResourceActionNoop),
			{PreConfig: w.next(nil, w.y), Config: config(w.y), ExpectError: refused},
			{PreConfig: w.next(w.left("", "", w.refusedMove()...), w.x), Config: config(w.x),
				ConfigPlanChecks: inPlace(w.x), ExpectError: refused},
			{PreConfig: w.next(w.left("", "", w.put(w.x))), Config: config(w.x), ConfigPlanChecks: inPlace(w.x),
				Check: w.p.check(w.left("web", "", w.put(w.x)))},
			ordinary(plancheck.ResourceActionNoop),
			{PreConfig: w.next(nil, w.y), Config: config(w.y), ExpectError: refused},
			{PreConfig: w.next(w.left("", "", w.refusedMove()...)), Config: config(w.y), ConfigPlanChecks: inPlace(w.y),
				Check: resource.ComposeTestCheckFunc(
					resource.TestCheckResourceAttr(sgBindingAddr, "interface_id", fmt.Sprint(w.y)),
					w.p.check(w.left("", "web", w.put(w.y))),
				)},
			ordinary(plancheck.ResourceActionNoop),
		}})
	})
}
