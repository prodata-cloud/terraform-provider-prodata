package resources

import (
	"context"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-go/tfprotov6"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

const (
	oldPassword = "test-old-password"
	newPassword = "test-new-password"
	oldSSHKey   = "ssh-ed25519 AAAAOLDTESTKEY user@example"
	newSSHKey   = "ssh-ed25519 AAAANEWTESTKEY user@example"
)

// The warnings of a plan about password and ssh_public_key, by what they have to say.
const (
	willReboot   = "Changing password reboots the virtual machine"
	mayReboot    = "Changing password may reboot the virtual machine"
	keyLater     = "The new SSH key takes effect after the next restart"
	withTheStop  = "takes effect with the stop and start of this apply"
	recordedOnly = "Recorded in state only, not sent to the virtual machine"
)

// stateWithCredentials is the state of a VM that Terraform created with a password and a key.
func stateWithCredentials() vmValues {
	return vmState().with("password", vmStr(oldPassword)).with("ssh_public_key", vmStr(oldSSHKey))
}

func configWithCredentials() vmValues {
	return vmConfig().with("password", vmStr(oldPassword)).with("ssh_public_key", vmStr(oldSSHKey))
}

// credentialPlanCase is one row of the table of what a plan says of a change of password and ssh_public_key.
type credentialPlanCase struct {
	name          string
	status        string // of the VM in the panel; "" for a VM that cannot be read
	state, config vmValues
	// warnings has one entry per warning the plan has to give, each a list of parts of its text.
	warnings [][]string
	// absent is a part that no warning may have, "" for none.
	absent string
	// unknownStatus says whether status is left for apply to say.
	unknownStatus bool
}

func TestVmPlan_Credentials(t *testing.T) {
	password := func(v vmValues) vmValues { return v.with("password", vmStr(newPassword)) }
	key := func(v vmValues) vmValues { return v.with("ssh_public_key", vmStr(newSSHKey)) }
	config, state := configWithCredentials, stateWithCredentials
	withDNS := func(v vmValues, dns string) vmValues { return v.with("dns", vmStr(dns)) }
	move := func(v vmValues) vmValues { return v.with("local_network_id", vmNum(vmNetNew)) }
	// A move is not made for a VM that is in the network already, and the VM is not stopped then.
	const inThatNetwork = "If the virtual machine is already in that network"

	for _, tc := range []credentialPlanCase{
		{name: "nothing changes", status: "RUNNING", state: state(), config: config()},
		{name: "password of a running VM", status: "RUNNING", state: state(), config: password(config()),
			warnings: [][]string{{willReboot, "it is rebooted to apply the new password"}}, unknownStatus: true},
		{name: "password of a VM that cannot be read", state: state(), config: password(config()),
			warnings: [][]string{{mayReboot, "If the virtual machine is running, it is rebooted"}}, unknownStatus: true},
		{name: "password of a stopped VM", status: "STOPPED", state: state().with("status", vmStr("STOPPED")),
			config: password(config()), unknownStatus: true},
		{name: "key only", status: "RUNNING", state: state(), config: key(config()),
			warnings: [][]string{{keyLater, "next restart"}}},
		{name: "key only of a VM that cannot be read", state: state(), config: key(config()),
			warnings: [][]string{{keyLater}}},
		{name: "key and password", status: "RUNNING", state: state(), config: key(password(config())),
			warnings: [][]string{{willReboot, "rebooted once", "password and the new SSH key both take effect"}}, unknownStatus: true},
		{name: "key and password of a stopped VM", status: "STOPPED", state: state(), config: key(password(config())),
			warnings: [][]string{{keyLater}}, unknownStatus: true},
		{name: "password with a disk change", status: "RUNNING", state: state(),
			config:   password(config()).with("disk_size", vmNum(30)),
			warnings: [][]string{{withTheStop, "once for all changes", "new password"}}, unknownStatus: true},
		{name: "key with a disk change", status: "RUNNING", state: state(),
			config:   key(config()).with("disk_type", vmStr("NVME")),
			warnings: [][]string{{withTheStop, "new SSH key"}}, unknownStatus: true},
		{name: "password with a dns change", status: "RUNNING", state: withDNS(state(), "192.0.2.53"),
			config:        withDNS(password(config()), "192.0.2.54"),
			warnings:      [][]string{{"DNS change powers off"}, {withTheStop, "new password"}},
			unknownStatus: true},
		{name: "password and key with a move", status: "RUNNING", state: state(),
			config: move(key(password(config()))),
			warnings: [][]string{{moveSummary}, {withTheStop, "new password and SSH key", inThatNetwork,
				"a new password then reboots it", "a new SSH key without a new password takes effect after the next restart"}},
			unknownStatus: true},
		{name: "key with a move", status: "RUNNING", state: state(), config: move(key(config())),
			warnings:      [][]string{{moveSummary}, {withTheStop, "new SSH key", inThatNetwork}},
			unknownStatus: true},
		{name: "password with a move and a disk change", status: "RUNNING", state: state(),
			config:        move(password(config())).with("disk_size", vmNum(30)),
			warnings:      [][]string{{moveSummary}, {withTheStop, "new password"}},
			absent:        inThatNetwork,
			unknownStatus: true},
		{name: "password with a resize that needs a stop", status: "RUNNING", state: state(),
			config:        password(config()).with("cpu_cores", vmNum(4)),
			warnings:      [][]string{{resizeStopSummary}, {withTheStop}},
			unknownStatus: true},
		{name: "password with a disk change of a stopped VM", status: "STOPPED", state: state(),
			config: password(config()).with("disk_size", vmNum(30)), unknownStatus: true},
		{name: "password with a disk change of a VM that cannot be read", state: state(),
			config:        password(config()).with("disk_size", vmNum(30)),
			warnings:      [][]string{{withTheStop, "If the virtual machine is running"}},
			unknownStatus: true},
		{name: "password known only at apply", status: "RUNNING", state: state(),
			config:        config().with("password", vmUnkS),
			warnings:      [][]string{{mayReboot, "If it differs from the current one"}},
			unknownStatus: true},
		{name: "password known only at apply of a stopped VM", status: "STOPPED", state: state(),
			config: config().with("password", vmUnkS), unknownStatus: true},
		{name: "key known only at apply", status: "RUNNING", state: state(),
			config:   config().with("ssh_public_key", vmUnkS),
			warnings: [][]string{{keyLater}}},
		{name: "first values after an import", status: "RUNNING", state: vmState(), config: config(),
			warnings: [][]string{{recordedOnly, "password and ssh_public_key", "change the value once more"}}},
		{name: "a key added to a VM created without one", status: "RUNNING",
			state: vmState().with("password", vmStr(oldPassword)), config: config(),
			warnings: [][]string{{recordedOnly, "ssh_public_key", "nothing is sent to the virtual machine"}}},
		{name: "a first value known only at apply", status: "RUNNING", state: vmState(),
			config:   vmConfig().with("password", vmUnkS),
			warnings: [][]string{{recordedOnly, "password"}}},
		{name: "both removed", status: "RUNNING", state: state(), config: vmConfig()},
	} {
		t.Run(tc.name, func(t *testing.T) {
			planner := newVMPlanner(t)
			if tc.status != "" {
				c, _ := newMovePanel(t, tc.status)
				planner = newVMPlannerWith(t, c)
			}

			got := planner.plan(tc.state, tc.config)

			if len(got.errors) > 0 {
				t.Fatalf("the plan failed: %q", got.errors)
			}
			if len(got.requiresReplace) > 0 {
				t.Errorf("the plan replaces the VM because of %v, want a change in place", got.requiresReplace)
			}
			wantWarnings(t, got.warnings, tc.warnings)
			if tc.absent != "" && contains(got.warnings, tc.absent) {
				t.Errorf("warnings = %q, want none with %q", got.warnings, tc.absent)
			}
			if unknown := !got.planned["status"].IsKnown(); unknown != tc.unknownStatus {
				t.Errorf("status is unknown = %v, want %v", unknown, tc.unknownStatus)
			}
			for _, secret := range []string{oldPassword, newPassword, oldSSHKey, newSSHKey} {
				if contains(got.warnings, secret) {
					t.Errorf("a warning has a value in it: %q", got.warnings)
				}
			}
		})
	}
}

// wantWarnings fails the test unless there are as many warnings as want has entries, and each entry
// has a warning with all of its parts.
func wantWarnings(t *testing.T, got []string, want [][]string) {
	t.Helper()
	if len(got) != len(want) {
		t.Errorf("%d warnings, want %d: %q", len(got), len(want), got)
	}
	for _, parts := range want {
		found := false
		for _, warning := range got {
			all := true
			for _, part := range parts {
				all = all && strings.Contains(warning, part)
			}
			found = found || all
		}
		if !found {
			t.Errorf("no warning with all of %q among %q", parts, got)
		}
	}
}

// A VM that another attribute replaces gets the new values at its creation: nothing is said of them.
func TestVmPlan_CredentialsOfAReplacedVM(t *testing.T) {
	c, _ := newMovePanel(t, "RUNNING")
	p := newVMPlannerWith(t, c)

	got := p.plan(stateWithCredentials(), configWithCredentials().
		with("password", vmStr(newPassword)).with("ssh_public_key", vmStr(newSSHKey)).with("image_id", vmNum(4)))

	if len(got.requiresReplace) != 1 || got.requiresReplace[0] != "image_id" {
		t.Errorf("requires replace = %v, want image_id alone", got.requiresReplace)
	}
	wantWarnings(t, got.warnings, [][]string{{sameNameNotice}})
}

func TestVmPlan_CredentialsReadTheVMOnce(t *testing.T) {
	for name, config := range map[string]vmValues{
		"with cpu":            configWithCredentials().with("password", vmStr(newPassword)).with("cpu_cores", vmNum(4)),
		"password alone":      configWithCredentials().with("password", vmStr(newPassword)),
		"with a disk":         configWithCredentials().with("password", vmStr(newPassword)).with("disk_size", vmNum(30)),
		"with cpu and a disk": configWithCredentials().with("ssh_public_key", vmStr(newSSHKey)).with("cpu_cores", vmNum(4)).with("disk_size", vmNum(30)),
	} {
		t.Run(name, func(t *testing.T) {
			c, panel := newMovePanel(t, "RUNNING")
			newVMPlannerWith(t, c).plan(stateWithCredentials(), config)
			if got := panel.statusReads(); got != 1 {
				t.Errorf("the plan read the VM %d times, want once", got)
			}
		})
	}
}

// A hotplug resize needs no stop, so a password that changes with it is applied by one reboot.
func TestVmPlan_CredentialsWithAResizeOnTheFly(t *testing.T) {
	c, panel := newMovePanel(t, "RUNNING")
	panel.setHotplug(true)

	got := newVMPlannerWith(t, c).plan(stateWithCredentials(),
		configWithCredentials().with("password", vmStr(newPassword)).with("cpu_cores", vmNum(4)))

	wantWarnings(t, got.warnings, [][]string{{willReboot}})
	if planned, ok := got.planned["password"]; !ok || !planned.Equal(tftypes.NewValue(tftypes.String, newPassword)) {
		t.Errorf("password is planned as %v", planned)
	}
}

// planDiagnostics runs PlanResourceChange of config over prior, nil for a VM that does not exist in
// the state, and returns the errors.
func (p *vmPlanner) planDiagnostics(prior, config vmValues) []*tfprotov6.Diagnostic {
	p.t.Helper()
	priorValue := tftypes.NewValue(p.typ, nil)
	if prior != nil {
		priorValue = p.object(prior)
	}
	priorState, err := tfprotov6.NewDynamicValue(p.typ, priorValue)
	if err != nil {
		p.t.Fatalf("encoding the prior state: %v", err)
	}
	resp, err := p.server.PlanResourceChange(context.Background(), &tfprotov6.PlanResourceChangeRequest{
		TypeName:         "prodata_vm",
		PriorState:       &priorState,
		ProposedNewState: p.dynamic(p.proposed(prior, config)),
		Config:           p.dynamic(config),
	})
	if err != nil {
		p.t.Fatalf("PlanResourceChange: %v", err)
	}
	var errs []*tfprotov6.Diagnostic
	for _, d := range resp.Diagnostics {
		if d.Severity == tfprotov6.DiagnosticSeverityError {
			errs = append(errs, d)
		}
	}
	return errs
}

// The documentation of dns and ssh_public_key warns that a change of dns is refused until a changed
// key has taken effect.
func TestVmSchema_DNSAndSSHKeyWarnOfTheRefusedChange(t *testing.T) {
	attributes := vmSchema(t).Attributes
	for name, parts := range map[string][]string{
		"dns":            {"A change is refused while a changed `ssh_public_key` has not taken effect", "restart the virtual machine"},
		"ssh_public_key": {"a change of `dns` is refused", "restart the virtual machine"},
	} {
		description := attributes[name].GetMarkdownDescription()
		for _, part := range parts {
			if !strings.Contains(description, part) {
				t.Errorf("the description of %s = %q, want it to have %q", name, description, part)
			}
		}
	}
}

// A VM cannot be created without a password: the plan of its creation or replacement fails, so that
// a VM that would be replaced is not deleted.
func TestVmPlan_PasswordOfACreatedVM(t *testing.T) {
	anotherImage := func(v vmValues) vmValues { return v.with("image_id", vmNum(4)) }
	empty := func(v vmValues) vmValues { return v.with("password", vmStr("")) }
	unknown := func(v vmValues) vmValues { return v.with("password", vmUnkS) }
	given := func(v vmValues) vmValues { return v.with("password", vmStr(newPassword)) }

	for _, tc := range []struct {
		name          string
		state, config vmValues // state is nil for a VM that is not in the state
		refused       bool
	}{
		{name: "replaced without a password", state: stateWithCredentials(), config: anotherImage(vmConfig()), refused: true},
		{name: "replaced with an empty password", state: stateWithCredentials(), config: anotherImage(empty(vmConfig())), refused: true},
		{name: "replaced without one, none in the state", state: vmState(), config: anotherImage(vmConfig()), refused: true},
		{name: "replaced with a password known at apply", state: stateWithCredentials(), config: anotherImage(unknown(vmConfig()))},
		{name: "replaced with a password", state: stateWithCredentials(), config: anotherImage(given(vmConfig()))},
		{name: "created without a password", config: vmConfig(), refused: true},
		{name: "created with an empty password", config: empty(vmConfig()), refused: true},
		{name: "created with a password known at apply", config: unknown(vmConfig())},
		{name: "created with a password", config: given(vmConfig())},
		{name: "the password removed, the VM stays", state: stateWithCredentials(), config: vmConfig()},
		{name: "another attribute changed, no password", state: vmState(), config: vmConfig().with("name", vmStr("web-2"))},
	} {
		t.Run(tc.name, func(t *testing.T) {
			errs := newVMPlanner(t).planDiagnostics(tc.state, tc.config)

			if !tc.refused {
				for _, d := range errs {
					t.Errorf("the plan failed: %s: %s", d.Summary, d.Detail)
				}
				return
			}
			if len(errs) != 1 {
				t.Fatalf("the plan has %d errors, want one", len(errs))
			}
			if errs[0].Summary != "Password Required" {
				t.Errorf("summary = %q, want Password Required", errs[0].Summary)
			}
			for _, part := range []string{"required", "deleted with its disks", "not created", "Set password"} {
				if !strings.Contains(errs[0].Detail, part) {
					t.Errorf("detail = %q, want it to have %q", errs[0].Detail, part)
				}
			}
			if at := errs[0].Attribute; at == nil || !at.Equal(tftypes.NewAttributePath().WithAttributeName("password")) {
				t.Errorf("the error is on %v, want the password attribute", at)
			}
		})
	}
}
