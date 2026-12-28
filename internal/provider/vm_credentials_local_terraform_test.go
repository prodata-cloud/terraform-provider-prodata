package provider

import (
	"context"
	"fmt"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The Terraform tests of a new password and SSH key of an existing VM run the real CLI against
// sgPanel, on the loopback, without TF_ACC.

// planWarnings keeps the summaries of the warnings of the plans, which the testing library does not
// hand to a test.
type planWarnings struct {
	mu        sync.Mutex
	summaries []string
}

// take returns the summaries kept so far and forgets them.
func (w *planWarnings) take() []string {
	w.mu.Lock()
	defer w.mu.Unlock()
	out := w.summaries
	w.summaries = nil
	return out
}

type warningServer struct {
	tfprotov6.ProviderServer
	warnings *planWarnings
}

func (s warningServer) PlanResourceChange(ctx context.Context, req *tfprotov6.PlanResourceChangeRequest) (*tfprotov6.PlanResourceChangeResponse, error) {
	resp, err := s.ProviderServer.PlanResourceChange(ctx, req)
	if err == nil {
		s.warnings.mu.Lock()
		defer s.warnings.mu.Unlock()
		for _, d := range resp.Diagnostics {
			if d.Severity == tfprotov6.DiagnosticSeverityWarning {
				s.warnings.summaries = append(s.warnings.summaries, d.Summary)
			}
		}
	}
	return resp, err
}

// vmCredentialsTest is sgTest with the warnings of the plans kept.
func vmCredentialsTest(t *testing.T, warnings *planWarnings, test resource.TestCase) {
	t.Helper()
	if _, err := exec.LookPath("terraform"); err != nil {
		t.Skip("Terraform CLI is not installed")
	}
	factory := testAccProtoV6ProviderFactories["prodata"]
	test.ProtoV6ProviderFactories = map[string]func() (tfprotov6.ProviderServer, error){
		"prodata": func() (tfprotov6.ProviderServer, error) {
			server, err := factory()
			return warningServer{server, warnings}, err
		},
	}
	resource.UnitTest(t, test)
}

const (
	credVMAddr = "prodata_vm.test"

	credWillReboot   = "Changing password reboots the virtual machine"
	credMayReboot    = "Changing password may reboot the virtual machine"
	credKeyLater     = "The new SSH key takes effect after the next restart of the virtual machine"
	credRecordedOnly = "Recorded in state only, not sent to the virtual machine"
)

// credVMHCL is a VM named name; arguments are the lines about the password and the SSH key.
func credVMHCL(name string, arguments ...string) string {
	return credImageVMHCL(name, 1, arguments...)
}

// credImageVMHCL is credVMHCL of the image.
func credImageVMHCL(name string, image int, arguments ...string) string {
	return fmt.Sprintf(`resource "prodata_vm" "test" {
  name             = %q
  image_id         = %d
  cpu_cores        = 2
  ram              = 4
  disk_size        = 20
  disk_type        = "SSD"
  local_network_id = %d
  %s
}
`, name, image, sgMainNetwork, strings.Join(arguments, "\n  "))
}

func credPassword(value string) string { return fmt.Sprintf("password = %q", value) }

func credKey(value string) string { return fmt.Sprintf("ssh_public_key = %q", value) }

// credSteps builds the steps of one test: what each step's apply asked the panel for and what its
// plans warned of.
type credSteps struct {
	p        *sgPanel
	warnings *planWarnings
	mark     int
}

func (s *credSteps) start() {
	s.p.do(func() { s.mark = len(s.p.requests) })
	s.warnings.take()
}

// asked fails unless, since start, the panel was asked to change exactly want, the checks
// (dryRun) left out.
func (s *credSteps) asked(want ...string) error {
	var got []string
	s.p.do(func() {
		for _, request := range s.p.requests[s.mark:] {
			if !strings.HasPrefix(request, "GET ") && !strings.HasSuffix(request, "?dryRun=true") {
				got = append(got, request)
			}
		}
	})
	if !slices.Equal(got, want) {
		return fmt.Errorf("the panel was asked for %q, want %q", got, want)
	}
	return nil
}

// warned fails unless the plans since start warned of exactly the summaries of want.
func (s *credSteps) warned(want ...string) error {
	got := s.warnings.take()
	slices.Sort(got)
	got = slices.Compact(got)
	slices.Sort(want)
	if !slices.Equal(got, want) {
		return fmt.Errorf("the plans warned of %q, want %q", got, want)
	}
	return nil
}

// holds fails unless the VM of the panel was last given the password and the key, "" for never.
func (s *credSteps) holds(password, key string) (err error) {
	s.p.do(func() {
		var vm *sgVM
		if vm, err = s.p.theVM(); err == nil && (vm.password != password || vm.sshKey != key || vm.status != "RUNNING") {
			err = fmt.Errorf("the VM of the panel is %s with password %q and key %q, want RUNNING with %q and %q",
				vm.status, vm.password, vm.sshKey, password, key)
		}
	})
	return err
}

// step is an apply that updates the VM in place.
func (s *credSteps) step(config string, checks ...resource.TestCheckFunc) resource.TestStep {
	return resource.TestStep{
		PreConfig:        s.start,
		Config:           config,
		ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: sgActions(plancheck.ResourceActionUpdate, credVMAddr)},
		Check: resource.ComposeAggregateTestCheckFunc(append(checks,
			resource.TestCheckResourceAttr(credVMAddr, "id", "7"),
			resource.TestCheckResourceAttr(credVMAddr, "status", "RUNNING"))...),
	}
}

func credCheck(f func() error) resource.TestCheckFunc {
	return func(*terraform.State) error { return f() }
}

const (
	credSendPassword = "PUT vms/7/password"
	credSendKey      = "PUT vms/7/ssh-key"
)

// One VM goes through every change of its password and SSH key.
func TestVmCredentialsLocalTerraformChanges(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	warnings := &planWarnings{}
	s := &credSteps{p: p, warnings: warnings}
	config := func(arguments ...string) string { return sgConfig(p, credVMHCL("web-1", arguments...)) }
	// The password comes from another resource, so it is not known until that one is applied.
	referred := func(password, version string) string {
		return sgConfig(p,
			fmt.Sprintf("resource \"terraform_data\" \"password\" {\n  input            = %q\n  triggers_replace = %q\n}\n", password, version),
			credVMHCL("web-1", "password = terraform_data.password.output", credKey("ssh-ed25519 AAAATESTKEY3 user@example")))
	}
	const (
		key1 = "ssh-ed25519 AAAATESTKEY1 user@example"
		key2 = "ssh-ed25519 AAAATESTKEY2 user@example"
		key3 = "ssh-ed25519 AAAATESTKEY3 user@example"
	)
	unchangedAfterError := s.step(config(credPassword("test-password-4"), credKey(key3)))
	unchangedAfterError.PreConfig = func() {
		// The apply that failed sent the password once and touched nothing else.
		if err := s.asked(credSendPassword); err != nil {
			t.Errorf("after the reboot that did not start: %v", err)
		}
		p.do(func() { p.reboot = "" })
	}
	unchangedAfterError.ConfigPlanChecks = resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}}

	vmCredentialsTest(t, warnings, resource.TestCase{Steps: []resource.TestStep{
		{Config: config(credPassword("test-password-1"))},
		// The first key of a VM created without one is only recorded.
		s.step(config(credPassword("test-password-1"), credKey(key1)),
			credCheck(func() error { return s.asked() }),
			credCheck(func() error { return s.warned(credRecordedOnly) }),
			resource.TestCheckResourceAttr(credVMAddr, "ssh_public_key", key1)),
		// Its next change is sent, alone and without a stop.
		s.step(config(credPassword("test-password-1"), credKey(key2)),
			credCheck(func() error { return s.asked(credSendKey) }),
			credCheck(func() error { return s.warned(credKeyLater) }),
			credCheck(func() error { return s.holds("", key2) })),
		// A new password reboots the running VM.
		s.step(config(credPassword("test-password-2"), credKey(key2)),
			credCheck(func() error { return s.asked(credSendPassword) }),
			credCheck(func() error { return s.warned(credWillReboot) }),
			credCheck(func() error { return s.holds("test-password-2", key2) })),
		// The key is taken before the password reboots the VM.
		s.step(config(credPassword("test-password-3"), credKey(key3)),
			credCheck(func() error { return s.asked(credSendKey, credSendPassword) }),
			credCheck(func() error { return s.warned(credWillReboot) }),
			credCheck(func() error { return s.holds("test-password-3", key3) }),
			resource.TestCheckResourceAttr(credVMAddr, "password", "test-password-3"),
			resource.TestCheckResourceAttr(credVMAddr, "ssh_public_key", key3)),
		// The password is saved, the reboot did not start.
		{
			PreConfig: func() {
				s.start()
				p.do(func() { p.reboot = "NOT_STARTED" })
			},
			Config:      config(credPassword("test-password-4"), credKey(key3)),
			ExpectError: sgError("VM 7", "password is saved", "not rebooted", "Stop and start it yourself"),
		},
		unchangedAfterError,
		// The value turns out to be the current one.
		s.step(referred("test-password-4", "1"),
			credCheck(func() error { return s.asked() }),
			credCheck(func() error { return s.warned(credMayReboot) })),
		// It turns out to be a new one.
		s.step(referred("test-password-5", "2"),
			credCheck(func() error { return s.asked(credSendPassword) }),
			credCheck(func() error { return s.holds("test-password-5", key3) })),
		// Removing both changes nothing on the VM and does not recreate it.
		s.step(config(),
			credCheck(func() error { return s.asked() }),
			credCheck(func() error { return s.warned() }),
			resource.TestCheckNoResourceAttr(credVMAddr, "password"),
			resource.TestCheckNoResourceAttr(credVMAddr, "ssh_public_key")),
	}})
}

// After an import the first values are only recorded, the next change is sent.
func TestVmCredentialsLocalTerraformImport(t *testing.T) {
	t.Parallel()
	p := newSGPanel(t)
	warnings := &planWarnings{}
	s := &credSteps{p: p, warnings: warnings}
	var vm *sgVM
	p.do(func() { vm = p.addVM("chosen") })
	const key = "ssh-ed25519 AAAATESTKEY1 user@example"
	config := func(password string) string {
		return sgConfig(p, credVMHCL(vm.name, credPassword(password), credKey(key)))
	}
	vmCredentialsTest(t, warnings, resource.TestCase{Steps: []resource.TestStep{
		{Config: config("test-password-1"), ResourceName: credVMAddr, ImportState: true,
			ImportStateId: fmt.Sprint(vm.id), ImportStatePersist: true},
		s.step(config("test-password-1"),
			credCheck(func() error { return s.asked() }),
			credCheck(func() error { return s.warned(credRecordedOnly) }),
			resource.TestCheckResourceAttr(credVMAddr, "password", "test-password-1"),
			resource.TestCheckResourceAttr(credVMAddr, "ssh_public_key", key)),
		s.step(config("test-password-2"),
			credCheck(func() error { return s.asked(credSendPassword) }),
			credCheck(func() error { return s.holds("test-password-2", "") })),
	}})
}

// A VM cannot be created without a password, so the plan of its replacement fails, and the old VM
// stays as it was. The next step with a password shows that it is still the same VM.
func TestVmCredentialsLocalTerraformReplacementWithoutAPassword(t *testing.T) {
	t.Parallel()
	const password = "test-password-1"
	for name, tc := range map[string]struct {
		image int      // of the configuration without the password
		taint []string // what is marked for replacement before that plan
	}{
		"another image": {image: 2},
		"tainted":       {image: 1, taint: []string{credVMAddr}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			p := newSGPanel(t)
			warnings := &planWarnings{}
			s := &credSteps{p: p, warnings: warnings}
			config := func(image int, arguments ...string) string {
				return sgConfig(p, credImageVMHCL("web-1", image, arguments...))
			}
			// The two plans that failed asked the panel for nothing.
			nothingAsked := func() {
				if err := s.asked(); err != nil {
					t.Errorf("after the plans without a password: %v", err)
				}
				s.start()
			}
			after := resource.TestStep{
				PreConfig:        nothingAsked,
				Config:           config(1, credPassword(password)),
				ConfigPlanChecks: resource.ConfigPlanChecks{PreApply: []plancheck.PlanCheck{plancheck.ExpectEmptyPlan()}},
				Check:            resource.TestCheckResourceAttr(credVMAddr, "id", "7"),
			}
			if len(tc.taint) > 0 {
				// The mark stays: with a password the VM is replaced, the old one deleted by its id.
				after.ConfigPlanChecks.PreApply = sgActions(plancheck.ResourceActionDestroyBeforeCreate, credVMAddr)
				after.Check = resource.ComposeAggregateTestCheckFunc(
					credCheck(func() error { return s.asked("DELETE vms/7", "POST vms") }),
					resource.TestCheckResourceAttr(credVMAddr, "id", "8"))
			}
			vmCredentialsTest(t, warnings, resource.TestCase{Steps: []resource.TestStep{
				{Config: config(1, credPassword(password))},
				// terraform plan
				{PreConfig: s.start, Taint: tc.taint, Config: config(tc.image), PlanOnly: true,
					ExpectError: sgError("Password Required")},
				// terraform apply
				{Config: config(tc.image), ExpectError: sgError("Password Required")},
				after,
			}})
		})
	}
}
