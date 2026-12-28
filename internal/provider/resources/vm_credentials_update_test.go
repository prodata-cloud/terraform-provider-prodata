package resources

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// credentialPanel adds the calls about the password and the SSH key of the VM to a movePanel. The
// lock of the vmPanel guards all of it.
type credentialPanel struct {
	*movePanel

	// reboot is what a change of the password of a running VM answers, rebootStatuses the statuses
	// the status reads report after it, and outcomes what the reads of the outcome answer, one per
	// read, the last repeated.
	reboot         string
	rebootStatuses []string
	outcomes       []string
	// refuse maps a call ("password-check", "password", "key-check", "key", "outcome") to the answer
	// it gets instead of being carried out; refuseReads is how many reads of the outcome get the
	// answer of "outcome" before the rest are served, 0 for all of them.
	refuse      map[string]answer
	refuseReads int
	// onOutcome, when set, is called when the outcome is read.
	onOutcome func()

	passwords, keys []string // the values the panel accepted
}

func installCredentialPanel(m *movePanel) *credentialPanel {
	p := &credentialPanel{movePanel: m, reboot: "COMPLETED", refuse: map[string]answer{}}
	previous := m.extra
	m.extra = func(w http.ResponseWriter, r *http.Request) bool {
		switch {
		case r.URL.Path == vmPanelBase+"/password" && r.Method == http.MethodGet:
			p.serveOutcome(w)
		case r.URL.Path == vmPanelBase+"/password" && r.Method == http.MethodPut:
			p.serveChange(w, r, "password", "password")
		case r.URL.Path == vmPanelBase+"/ssh-key" && r.Method == http.MethodPut:
			p.serveChange(w, r, "key", "sshPublicKey")
		default:
			return previous(w, r)
		}
		return true
	}
	return p
}

func (p *credentialPanel) serveChange(w http.ResponseWriter, r *http.Request, call, field string) {
	var body map[string]string
	_ = json.NewDecoder(r.Body).Decode(&body)
	dryRun := r.URL.Query().Get("dryRun") == "true"
	if dryRun {
		call += "-check"
	} else {
		p.statusAt[call] = p.status
	}
	if a, ok := p.refuse[call]; ok {
		p.failWith(w, a)
		return
	}
	switch {
	case dryRun && call == "key-check":
		p.ok(w, nil)
	case dryRun:
		p.ok(w, map[string]any{"reboot": nil})
	case call == "key":
		p.keys = append(p.keys, body[field])
		p.ok(w, nil)
	default:
		p.passwords = append(p.passwords, body[field])
		if p.status != "RUNNING" {
			p.ok(w, map[string]any{"reboot": "NOT_REQUIRED"})
			return
		}
		if p.reboot == "IN_PROGRESS" {
			p.status, p.script = "REBOOTING", slices.Clone(p.rebootStatuses)
		}
		var reboot any
		if p.reboot != "" {
			reboot = p.reboot
		}
		p.ok(w, map[string]any{"reboot": reboot})
	}
}

func (p *credentialPanel) serveOutcome(w http.ResponseWriter) {
	if p.onOutcome != nil {
		p.onOutcome()
	}
	if a, ok := p.refuse["outcome"]; ok {
		if p.refuseReads > 0 {
			if p.refuseReads--; p.refuseReads == 0 {
				delete(p.refuse, "outcome")
			}
		}
		p.failWith(w, a)
		return
	}
	if len(p.outcomes) == 0 {
		p.ok(w, map[string]any{"reboot": p.reboot})
		return
	}
	outcome := p.outcomes[0]
	if len(p.outcomes) > 1 {
		p.outcomes = p.outcomes[1:]
	}
	p.ok(w, map[string]any{"reboot": outcome})
}

// sent is what the panel was asked to do, in order, without the reads: the calls of calls() and the
// ones about the password and the key.
func (p *credentialPanel) sent() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for i, request := range p.requests {
		check := ""
		if strings.Contains(p.queries[i], "dryRun=true") {
			check = "-check"
		}
		switch request {
		case "PUT /api/v2/vms/7/password":
			out = append(out, "password"+check)
		case "PUT /api/v2/vms/7/ssh-key":
			out = append(out, "key"+check)
		case "PUT /api/v2/vms/7/dns":
			out = append(out, "dns"+check)
		case "PUT /api/v2/vms/7/primary-local-network":
			if check != "" {
				out = append(out, "check")
			} else {
				out = append(out, "move")
			}
		case "PATCH /api/v2/vms/7/name":
			out = append(out, "rename")
		case "PATCH /api/v2/vms/7/resources":
			out = append(out, "resources")
		case "PATCH /api/v2/vms/7/disk":
			out = append(out, "disk")
		case "POST /api/v2/vms/7/stop":
			out = append(out, "stop")
		case "POST /api/v2/vms/7/start":
			out = append(out, "start")
		}
	}
	return out
}

func (p *credentialPanel) outcomeReads() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, request := range p.requests {
		if request == "GET /api/v2/vms/7/password" {
			n++
		}
	}
	return n
}

func (p *credentialPanel) accepted() (passwords, keys []string) {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.passwords), slices.Clone(p.keys)
}

// forget drops what the panel was asked so far, so that the next apply is read on its own.
func (p *credentialPanel) forget() {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.requests, p.queries, p.passwords, p.keys = nil, nil, nil, nil
}

func newCredentialHarness(t *testing.T, status string) (*updateHarness, *credentialPanel) {
	t.Helper()
	h := newUpdateHarness(t, status)
	return h, installCredentialPanel(h.panel)
}

// stateAfter is the state an Update left, as the state of the next plan.
func (h *updateHarness) stateAfter(res updateResult) vmValues {
	h.t.Helper()
	state := tfsdk.State{Schema: vmSchema(h.t), Raw: h.planner.object(vmValues{})}
	if diags := state.Set(context.Background(), &res.state); diags.HasError() {
		h.t.Fatalf("writing the state: %v", diags)
	}
	var values map[string]tftypes.Value
	if err := state.Raw.As(&values); err != nil {
		h.t.Fatalf("reading the state: %v", err)
	}
	return values
}

// wantNoChanges fails the test unless a plan of config after res changes nothing.
func (h *updateHarness) wantNoChanges(res updateResult, config vmValues) {
	h.t.Helper()
	prior := h.stateAfter(res)
	planned := h.planner.plan(prior, config)
	if len(planned.errors) > 0 || len(planned.warnings) > 0 || len(planned.requiresReplace) > 0 {
		h.t.Errorf("the next plan is not empty: errors %q, warnings %q, replace %v", planned.errors, planned.warnings, planned.requiresReplace)
	}
	object, ok := h.planner.object(prior).Type().(tftypes.Object)
	if !ok {
		h.t.Fatal("the state is not an object")
	}
	for name, want := range object.AttributeTypes {
		was, ok := prior[name]
		if !ok {
			was = tftypes.NewValue(want, nil)
		}
		if !planned.planned[name].Equal(was) {
			h.t.Errorf("the next plan changes %s", name)
		}
	}
}

// wantCredentials fails the test unless the state has the password and the key, "" for null.
func wantCredentials(t *testing.T, res updateResult, password, key string) {
	t.Helper()
	if got := res.state.Password.ValueString(); got != password || res.state.Password.IsNull() != (password == "") {
		t.Errorf("password in the state is not the expected one (null: %v)", res.state.Password.IsNull())
	}
	if got := res.state.SSHPublicKey.ValueString(); got != key || res.state.SSHPublicKey.IsNull() != (key == "") {
		t.Errorf("ssh_public_key in the state = %q, want %q", got, key)
	}
}

// wantNoValues fails the test when a diagnostic has a password or a key in it.
func wantNoValues(t *testing.T, res updateResult) {
	t.Helper()
	for _, secret := range []string{oldPassword, newPassword, oldSSHKey, newSSHKey} {
		if contains(res.errs, secret) || contains(res.warnings, secret) {
			t.Errorf("a diagnostic has a value in it: %q %q", res.errs, res.warnings)
		}
	}
}

func wantSent(t *testing.T, p *credentialPanel, want ...string) {
	t.Helper()
	wantCalls(t, p.sent(), want)
}

func withNewPassword() vmValues {
	return configWithCredentials().with("password", vmStr(newPassword))
}

// A running VM gets the new password in place, is rebooted by the panel, and the apply ends
// after the outcome says the reboot completed and the VM is RUNNING.
func TestVmCredentials_PasswordOfARunningVM(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.reboot = "IN_PROGRESS"
	p.outcomes = []string{"IN_PROGRESS", "IN_PROGRESS", "COMPLETED"}
	p.rebootStatuses = []string{"STOPPED", "REBOOTING", "RUNNING"}

	res := h.apply(stateWithCredentials(), withNewPassword())

	res.wantOK(t)
	wantSent(t, p, "password-check", "password")
	if got := p.outcomeReads(); got != 3 {
		t.Errorf("the outcome was read %d times, want until it is COMPLETED (3)", got)
	}
	if passwords, _ := p.accepted(); !slices.Equal(passwords, []string{newPassword}) {
		t.Errorf("%d passwords were accepted, want the new one once", len(passwords))
	}
	h.wantStatus("RUNNING")
	wantCredentials(t, res, newPassword, oldSSHKey)
	if res.state.ID.ValueInt64() != vmPanelVMID || res.state.Status.ValueString() != "RUNNING" {
		t.Errorf("id %v, status %v in the state, want 7 and RUNNING", res.state.ID, res.state.Status)
	}
	h.wantNoChanges(res, withNewPassword())
}

// The status of the panel can trail the outcome: the apply waits for RUNNING.
func TestVmCredentials_PasswordWaitsForRunningAfterACompletedReboot(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.reboot = "IN_PROGRESS"
	p.outcomes = []string{"COMPLETED"}
	p.rebootStatuses = []string{"REBOOTING", "REBOOTING", "STOPPED", "REBOOTING", "RUNNING"}

	res := h.apply(stateWithCredentials(), withNewPassword())

	res.wantOK(t)
	if got := res.state.Status.ValueString(); got != "RUNNING" {
		t.Errorf("status in the state = %q, want RUNNING", got)
	}
	if got := p.outcomeReads(); got != 1 {
		t.Errorf("the outcome was read %d times, want once", got)
	}
}

// A stopped VM gets the password and stays stopped.
func TestVmCredentials_PasswordOfAStoppedVM(t *testing.T) {
	h, p := newCredentialHarness(t, "STOPPED")
	stopped := stateWithCredentials().with("status", vmStr("STOPPED"))

	res := h.apply(stopped, withNewPassword())

	res.wantOK(t)
	wantSent(t, p, "password-check", "password")
	if got := p.outcomeReads(); got != 0 {
		t.Errorf("the outcome was read %d times, want none", got)
	}
	h.wantStatus("STOPPED")
	if got := res.state.Status.ValueString(); got != "STOPPED" {
		t.Errorf("status in the state = %q, want STOPPED", got)
	}
	wantCredentials(t, res, newPassword, oldSSHKey)
	h.wantNoChanges(res, withNewPassword())
}

// The key is accepted before the password, so that one reboot applies both.
func TestVmCredentials_KeyAndPasswordTogether(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.reboot = "IN_PROGRESS"
	p.outcomes = []string{"COMPLETED"}
	p.rebootStatuses = []string{"RUNNING"}
	config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey))

	res := h.apply(stateWithCredentials(), config)

	res.wantOK(t)
	wantSent(t, p, "key-check", "password-check", "key", "password")
	passwords, keys := p.accepted()
	if !slices.Equal(passwords, []string{newPassword}) || !slices.Equal(keys, []string{newSSHKey}) {
		t.Errorf("accepted %d passwords and keys %v, want one of each", len(passwords), keys)
	}
	wantCredentials(t, res, newPassword, newSSHKey)
}

// The password is saved but the reboot is not: the apply fails, says so, and keeps the new
// password in the state.
func TestVmCredentials_PasswordSavedWithoutAReboot(t *testing.T) {
	for name, tc := range map[string]struct {
		reboot   string
		outcomes []string
		timeout  string
		says     []string
	}{
		"not started": {reboot: "NOT_STARTED",
			says: []string{"was not rebooted", "may have gone unnoticed", "already works, there is nothing to do"}},
		"failed": {reboot: "IN_PROGRESS", outcomes: []string{"IN_PROGRESS", "FAILED"},
			says: []string{"was not rebooted", "the reboot failed"}},
		"failed at once": {reboot: "FAILED", says: []string{"was not rebooted"}},
		"still running at the deadline": {reboot: "IN_PROGRESS", outcomes: []string{"IN_PROGRESS"}, timeout: "300ms",
			says: []string{"was not confirmed"}},
		"an outcome the provider does not know": {reboot: "SOMETHING_NEW", says: []string{"was not confirmed"}},
		"no outcome":                            {reboot: "", says: []string{"was not confirmed"}},
		"the outcome becomes unknown":           {reboot: "IN_PROGRESS", outcomes: []string{""}, says: []string{"was not confirmed"}},
	} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, "RUNNING")
			p.reboot, p.outcomes = tc.reboot, tc.outcomes
			config := withNewPassword()
			if tc.timeout != "" {
				config = config.with("timeouts", vmTimeouts(t, h.planner, vmNullS, vmStr(tc.timeout)))
			}

			res := h.apply(stateWithCredentials(), config)

			if !res.failed() {
				t.Fatal("Update succeeded, want an error")
			}
			for _, part := range append([]string{"VM 7", "password is saved", "Stop and start it yourself"}, tc.says...) {
				if !contains(res.errs, part) {
					t.Errorf("errors = %q, want one with %q", res.errs, part)
				}
			}
			wantNoValues(t, res)
			wantSent(t, p, "password-check", "password")
			wantCredentials(t, res, newPassword, oldSSHKey)
			if !res.fullyKnown {
				t.Error("the state has unknown values")
			}
			h.wantNoChanges(res, config)
		})
	}
}

// A read of the outcome that fails in a way that may pass is repeated; one the panel refuses for good
// leaves the reboot unconfirmed.
func TestVmCredentials_ReadingTheOutcomeFails(t *testing.T) {
	t.Run("a passing failure", func(t *testing.T) {
		h, p := newCredentialHarness(t, "RUNNING")
		p.reboot, p.outcomes, p.rebootStatuses = "IN_PROGRESS", []string{"COMPLETED"}, []string{"RUNNING"}
		p.refuse["outcome"], p.refuseReads = panelRefusal, 5

		res := h.apply(stateWithCredentials(), withNewPassword())

		res.wantOK(t)
		if got := p.outcomeReads(); got != 6 {
			t.Errorf("the outcome was read %d times, want 6", got)
		}
	})
	t.Run("a final refusal", func(t *testing.T) {
		h, p := newCredentialHarness(t, "RUNNING")
		p.reboot = "IN_PROGRESS"
		p.refuse["outcome"] = answer{http.StatusForbidden, 714}

		res := h.apply(stateWithCredentials(), withNewPassword())

		if !contains(res.errs, "was not confirmed") || p.outcomeReads() != 1 {
			t.Errorf("errors %q after %d reads", res.errs, p.outcomeReads())
		}
		wantCredentials(t, res, newPassword, oldSSHKey)
	})
	t.Run("interrupted", func(t *testing.T) {
		h, p := newCredentialHarness(t, "RUNNING")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		h.ctx = ctx
		p.reboot, p.outcomes, p.onOutcome = "IN_PROGRESS", []string{"IN_PROGRESS"}, cancel

		res := h.apply(stateWithCredentials(), withNewPassword())

		if !contains(res.errs, "was not confirmed") {
			t.Errorf("errors = %q, want the reboot not confirmed", res.errs)
		}
		wantCredentials(t, res, newPassword, oldSSHKey)
	})
}

// The accepted key is in the state when the password is refused with 627; the next apply
// sends the password alone.
func TestVmCredentials_AcceptedKeyStaysWhenThePasswordFails(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.refuse["password"] = panelRefusal
	config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey))

	res := h.apply(stateWithCredentials(), config)

	if !res.failed() {
		t.Fatal("Update succeeded, want an error")
	}
	wantCredentials(t, res, oldPassword, newSSHKey)
	wantNoValues(t, res)

	delete(p.refuse, "password")
	p.forget()
	again := h.apply(h.stateAfter(res), config)

	again.wantOK(t)
	wantSent(t, p, "password-check", "password")
	wantCredentials(t, again, newPassword, newSSHKey)
}

// A lost answer to the password is not asked again; the state keeps the old password, and the
// next apply sends it.
func TestVmCredentials_UnknownOutcomeOfThePassword(t *testing.T) {
	for name, lost := range map[string]answer{
		"dropped connection": droppedAnswer,
		"502":                badGateway,
		"627":                panelRefusal,
	} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, "RUNNING")
			p.refuse["password"] = lost

			res := h.apply(stateWithCredentials(), withNewPassword())

			res.wantFailed(t, "VM 7", "outcome", "unknown", "may have been changed", "may be rebooted")
			wantNoValues(t, res)
			wantSent(t, p, "password-check", "password")
			wantCredentials(t, res, oldPassword, oldSSHKey)

			delete(p.refuse, "password")
			p.forget()
			again := h.apply(stateWithCredentials(), withNewPassword())

			again.wantOK(t)
			wantSent(t, p, "password-check", "password")
			wantCredentials(t, again, newPassword, oldSSHKey)
		})
	}
}

// A lost answer to the key says the key may have changed, and the password is not sent after it.
func TestVmCredentials_UnknownOutcomeOfTheKey(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.refuse["key"] = panelRefusal

	res := h.apply(stateWithCredentials(), withNewPassword().with("ssh_public_key", vmStr(newSSHKey)))

	res.wantFailed(t, "VM 7", "outcome", "unknown", "SSH key may have been changed")
	if contains(res.errs, "rebooted") {
		t.Errorf("errors = %q: a key asks for no reboot", res.errs)
	}
	wantSent(t, p, "key-check", "password-check", "key")
}

// A removed value and a first value are only written to the state.
func TestVmCredentials_RemovalAndFirstValuesSendNothing(t *testing.T) {
	for name, tc := range map[string]struct {
		state, config vmValues
		password, key string
	}{
		"both removed":           {stateWithCredentials(), vmConfig(), "", ""},
		"the first after import": {vmState(), configWithCredentials(), oldPassword, oldSSHKey},
	} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, "RUNNING")

			res := h.apply(tc.state, tc.config)

			res.wantOK(t)
			wantSent(t, p)
			wantCredentials(t, res, tc.password, tc.key)
			h.wantNoChanges(res, tc.config)
		})
	}
}

// A key added to a VM created without one is only written to the state; its next change is
// sent.
func TestVmCredentials_KeyAddedToAVMCreatedWithoutOne(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	withoutKey := vmState().with("password", vmStr(oldPassword))
	added := configWithCredentials()

	first := h.apply(withoutKey, added)

	first.wantOK(t)
	wantSent(t, p)
	wantCredentials(t, first, oldPassword, oldSSHKey)
	h.wantNoChanges(first, added)

	p.forget()
	second := h.apply(h.stateAfter(first), added.with("ssh_public_key", vmStr(newSSHKey)))

	second.wantOK(t)
	wantSent(t, p, "key-check", "key")
	if _, keys := p.accepted(); !slices.Equal(keys, []string{newSSHKey}) {
		t.Errorf("keys accepted: %v, want the changed one", keys)
	}
	if second.state.ID.ValueInt64() != vmPanelVMID {
		t.Errorf("id = %v, want 7", second.state.ID)
	}
	wantCredentials(t, second, oldPassword, newSSHKey)
}

// A password that changes while only the panel's record of the network is put right is sent, and the
// VM is not stopped.
func TestVmCredentials_PasswordWithANetworkRecordFix(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	h.panel.setNetworkRecord(vmNetOld, vmNetNew)

	res := h.apply(stateWithCredentials(), withNewPassword().with("local_network_id", vmNum(vmNetNew)))

	if res.failed() {
		t.Fatalf("Update failed: %q", res.errs)
	}
	wantSent(t, p, "check", "password-check", "move", "password")
	wantCredentials(t, res, newPassword, oldSSHKey)
	h.wantStatus("RUNNING")
}

// installPickyDNS gives the panel a DNS that refuses, with 999, a change that arrives after a new key
// or password was written: the hypervisor's configuration then has changes that are not applied.
func installPickyDNS(p *credentialPanel) {
	installDNSPanel(p.movePanel, "192.0.2.53", false)
	previous := p.extra
	p.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == vmPanelBase+"/dns" && r.Method == http.MethodPut && len(p.keys)+len(p.passwords) > 0 &&
			r.URL.Query().Get("dryRun") != "true" {
			p.fail(w, http.StatusConflict, 999)
			return true
		}
		return previous(w, r)
	}
}

// Password, key, disk and DNS change in one stop and start, DNS before the key and password.
func TestVmCredentials_WithADiskAndDNSChangeInOneStop(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	installPickyDNS(p)
	prior := stateWithCredentials().with("dns", vmStr("192.0.2.53"))
	config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).
		with("disk_size", vmNum(30)).with("dns", vmStr("192.0.2.54"))

	res := h.apply(prior, config)

	res.wantOK(t)
	wantSent(t, p, "dns-check", "key-check", "password-check", "stop", "dns", "key", "password", "disk", "start")
	for _, call := range []string{"key", "password"} {
		if got := h.panel.statusWhen(call); got != "STOPPED" {
			t.Errorf("the VM was %s when the %s was written, want STOPPED", got, call)
		}
	}
	if got := p.outcomeReads(); got != 0 {
		t.Errorf("the outcome was read %d times, want none: the start applies the values", got)
	}
	h.wantStatus("RUNNING")
	wantCredentials(t, res, newPassword, newSSHKey)
	if res.state.Status.ValueString() != "RUNNING" || res.state.DiskSize.ValueInt64() != 30 || res.state.DNS.ValueString() != "192.0.2.54" {
		t.Errorf("state: status %v, disk %v, dns %v", res.state.Status, res.state.DiskSize, res.state.DNS)
	}
	h.wantNoChanges(res, config)
}

// A resize made while the VM runs needs no stop; the password then reboots it once.
func TestVmCredentials_WithAResizeOnTheFly(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	h.panel.setHotplug(true)
	p.reboot, p.outcomes, p.rebootStatuses = "IN_PROGRESS", []string{"COMPLETED"}, []string{"RUNNING"}
	config := withNewPassword().with("cpu_cores", vmNum(4))

	res := h.apply(stateWithCredentials(), config)

	res.wantOK(t)
	wantSent(t, p, "password-check", "resources", "password")
	if got := p.outcomeReads(); got != 1 {
		t.Errorf("the outcome was read %d times, want once", got)
	}
	wantCredentials(t, res, newPassword, oldSSHKey)
	if got := res.state.CPUCores.ValueInt64(); got != 4 {
		t.Errorf("cpu_cores in the state = %d, want 4", got)
	}
}

// A refusal known in advance ends the apply before the rename and the stop.
func TestVmCredentials_RefusedBeforeAnythingChanges(t *testing.T) {
	for name, tc := range map[string]struct {
		call, attribute, value string
		code                   int
		status                 int
	}{
		"password": {"password-check", "password", newPassword, 787, http.StatusForbidden},
		"ssh key":  {"key-check", "ssh_public_key", newSSHKey, 782, http.StatusBadRequest},
	} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, "RUNNING")
			p.refuse[tc.call] = answer{tc.status, tc.code}
			config := configWithCredentials().with("name", vmStr("web-2")).with("disk_size", vmNum(30)).
				with(tc.attribute, vmStr(tc.value))

			res := h.apply(stateWithCredentials(), config)

			res.wantFailed(t, "VM 7", fmt.Sprintf("[%d]", tc.code), "refused")
			wantNoValues(t, res)
			wantSent(t, p, tc.call)
			if _, _, vmName, _, _, disk := h.panel.vm(); vmName != "web-1" || disk != 20 {
				t.Errorf("the VM is %s with a disk of %d GB, want it as it was", vmName, disk)
			}
			h.wantStatus("RUNNING")
		})
	}
}

// The accepted password stays in the state when the disk is refused after it, and the VM
// is started again; the next apply sends the disk alone.
func TestVmCredentials_AcceptedPasswordStaysWhenTheDiskFails(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	h.panel.failCall("disk", answer{http.StatusConflict, 999})
	config := withNewPassword().with("disk_size", vmNum(30))

	res := h.apply(stateWithCredentials(), config)

	if !contains(res.errs, "Unable to Update VM Disk") || !contains(res.errs, "The VM was started again") {
		t.Errorf("errors = %q", res.errs)
	}
	wantSent(t, p, "password-check", "stop", "password", "disk", "start")
	// A start after a step that failed is not waited for.
	h.wantStatus("STARTING")
	wantCredentials(t, res, newPassword, oldSSHKey)
	if got := res.state.DiskSize.ValueInt64(); got != 20 {
		t.Errorf("disk_size in the state = %d, want the old one", got)
	}

	delete(h.panel.failing, "disk")
	h.panel.setScript("RUNNING")
	p.forget()
	again := h.apply(h.stateAfter(res), config)

	again.wantOK(t)
	wantSent(t, p, "stop", "disk", "start")
	wantCredentials(t, again, newPassword, oldSSHKey)
}

// A panel without the new calls refuses before anything changes, and the error says to update
// it.
func TestVmCredentials_PanelWithoutTheCalls(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	missing := answer{http.StatusNotFound, http.StatusNotFound}
	p.refuse["key-check"], p.refuse["password-check"] = missing, missing

	res := h.apply(stateWithCredentials(), withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).with("name", vmStr("web-2")))

	res.wantFailed(t, "cannot change the password or SSH key of an existing virtual machine", "has to be updated")
	wantSent(t, p, "key-check")
	if _, _, vmName, _, _, _ := h.panel.vm(); vmName != "web-1" {
		t.Errorf("the VM is named %s, want it as it was", vmName)
	}
}

// While a changed key is not applied, the panel refuses a change of DNS; the VM is not
// stopped, and the error says to restart it.
func TestVmCredentials_DNSWhileTheKeyIsNotApplied(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	installDNSPanel(h.panel, "192.0.2.53", false)
	previous := p.extra
	p.extra = func(w http.ResponseWriter, r *http.Request) bool {
		if r.URL.Path == vmPanelBase+"/dns" && r.Method == http.MethodPut {
			p.fail(w, http.StatusConflict, 999)
			return true
		}
		return previous(w, r)
	}
	prior := stateWithCredentials().with("ssh_public_key", vmStr(newSSHKey)).with("dns", vmStr("192.0.2.53"))
	config := configWithCredentials().with("ssh_public_key", vmStr(newSSHKey)).with("dns", vmStr("192.0.2.54"))

	res := h.apply(prior, config)

	res.wantFailed(t, "[999]", "start or restart")
	wantSent(t, p, "dns-check")
	if got := res.state.DNS.ValueString(); got != "192.0.2.53" {
		t.Errorf("dns in the state = %q, want the old one", got)
	}
}

// With a move of the network the key and password are written after it, in the same stop.
func TestVmCredentials_WithAMoveInOneStop(t *testing.T) {
	for name, status := range map[string]string{"running": "RUNNING", "stopped": "STOPPED"} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, status)
			config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).with("local_network_id", vmNum(vmNetNew))

			res := h.apply(stateWithCredentials().with("status", vmStr(status)), config)

			res.wantOK(t)
			want := []string{"check", "key-check", "password-check", "move", "key", "password"}
			if status == "RUNNING" {
				want = []string{"check", "key-check", "password-check", "stop", "move", "key", "password", "start"}
			}
			wantSent(t, p, want...)
			h.wantStatus(status)
			res.wantNetwork(t, vmNetNew, vmNetNewIP)
			wantCredentials(t, res, newPassword, newSSHKey)
		})
	}
}

// A refusal after the network was changed says that the other changes are made.
func TestVmCredentials_RefusedAfterAMove(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	h.panel.setNoCloudInit()
	p.refuse["password"] = answer{http.StatusServiceUnavailable, 744}
	config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).with("local_network_id", vmNum(vmNetNew))

	res := h.apply(stateWithCredentials(), config)

	for _, part := range []string{"other changes of this apply are already made", "The VM was started again"} {
		if !contains(res.errs, part) {
			t.Errorf("errors = %q, want one with %q", res.errs, part)
		}
	}
	// The move is made: what it asks to be set inside the guest is still said.
	if !contains(res.warnings, "no cloud-init") {
		t.Errorf("warnings = %q, want the one about the guest without cloud-init", res.warnings)
	}
	h.wantStatus("RUNNING")
	wantCredentials(t, res, oldPassword, newSSHKey)
}

// A start that fails after a new password was written fails the apply, keeps the state of what
// was done, and says to start the VM.
func TestVmCredentials_StartFailsAfterThePassword(t *testing.T) {
	for name, config := range map[string]vmValues{
		"with a disk change": withNewPassword().with("disk_size", vmNum(30)),
		"with a move":        withNewPassword().with("local_network_id", vmNum(vmNetNew)),
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := newCredentialHarness(t, "RUNNING")
			h.panel.broken["start"] = [2]int{http.StatusForbidden, 714}

			res := h.apply(stateWithCredentials(), config)

			for _, part := range []string{"VM 7", "password is saved", "failed to start", "Stop and start it yourself"} {
				if !contains(res.errs, part) {
					t.Errorf("errors = %q, want one with %q", res.errs, part)
				}
			}
			wantNoValues(t, res)
			h.wantStatus("STOPPED")
			wantCredentials(t, res, newPassword, oldSSHKey)
			if res.state.Status.ValueString() != "STOPPED" || res.state.RestartPending.ValueBool() || !res.fullyKnown {
				t.Errorf("state: status %v, restart_pending %v, fully known %v", res.state.Status, res.state.RestartPending, res.fullyKnown)
			}
			h.wantNoChanges(res, config)
		})
	}
	t.Run("after a step that failed", func(t *testing.T) {
		h, p := newCredentialHarness(t, "RUNNING")
		h.panel.failCall("disk", answer{http.StatusConflict, 999})
		h.panel.broken["start"] = [2]int{http.StatusForbidden, 714}

		res := h.apply(stateWithCredentials(), withNewPassword().with("disk_size", vmNum(30)))

		for _, part := range []string{"Unable to Update VM Disk", "could not be started again", "password is saved"} {
			if !contains(res.errs, part) {
				t.Errorf("errors = %q, want one with %q", res.errs, part)
			}
		}
		wantSent(t, p, "password-check", "stop", "password", "disk", "start")
		wantCredentials(t, res, newPassword, oldSSHKey)
	})
	t.Run("with a key alone it is a warning", func(t *testing.T) {
		h, _ := newCredentialHarness(t, "RUNNING")
		h.panel.broken["start"] = [2]int{http.StatusForbidden, 714}
		config := configWithCredentials().with("ssh_public_key", vmStr(newSSHKey)).with("disk_size", vmNum(30))

		res := h.apply(stateWithCredentials(), config)

		if res.failed() || !contains(res.warnings, "VM updated but not restarted") {
			t.Errorf("errors %q, warnings %q", res.errs, res.warnings)
		}
	})
	t.Run("with a dns change the next apply restarts it", func(t *testing.T) {
		h, p := newCredentialHarness(t, "RUNNING")
		installPickyDNS(p)
		h.panel.broken["start"] = [2]int{http.StatusForbidden, 714}

		res := h.apply(stateWithCredentials().with("dns", vmStr("192.0.2.53")), withNewPassword().with("dns", vmStr("192.0.2.54")))

		if !res.failed() || !res.state.RestartPending.ValueBool() || contains(res.errs, "password is saved") {
			t.Errorf("errors %q, restart_pending %v", res.errs, res.state.RestartPending)
		}
		wantCredentials(t, res, newPassword, oldSSHKey)
	})
}

// panelBusy is the answer to a check or a change while the VM is busy: nothing was done.
var panelBusy = answer{http.StatusServiceUnavailable, 961}

// leaveMoveUnsettled gives the VM an earlier move of the network that was never settled: the check
// of the move forecasts nothing, and the checks in refusals get their answers, as the panel gives
// them while the move is open, until the move itself is asked for.
func leaveMoveUnsettled(p *credentialPanel, refusals map[string]answer) {
	p.scriptMoves([]moveReply{{noForecast: true}}, nil)
	for call, a := range refusals {
		p.refuse[call] = a
	}
	p.onMove = func(*http.Request) {
		delete(p.refuse, "key-check")
		delete(p.refuse, "password-check")
	}
}

// With an earlier move unsettled the panel cannot check the key and password before the move that
// settles it: they are checked once and sent after it, in the same stop.
func TestVmCredentials_UnsettledEarlierMove(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	leaveMoveUnsettled(p, map[string]answer{"key-check": panelBusy, "password-check": panelBusy})
	config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).with("local_network_id", vmNum(vmNetNew))

	res := h.apply(stateWithCredentials(), config)

	res.wantOK(t)
	wantSent(t, p, "check", "key-check", "password-check", "stop", "move", "key", "password", "start")
	h.wantStatus("RUNNING")
	res.wantNetwork(t, vmNetNew, vmNetNewIP)
	wantCredentials(t, res, newPassword, newSSHKey)
}

// A refusal that the panel can name with the earlier move unsettled ends the apply before anything
// changes; a check of the key that is put off does not stop the check of the password.
func TestVmCredentials_UnsettledEarlierMoveAndARefusal(t *testing.T) {
	for name, tc := range map[string]struct {
		refusals map[string]answer
		code     int
		sent     []string
	}{
		"of the password": {
			map[string]answer{"key-check": panelBusy, "password-check": {http.StatusForbidden, 787}},
			787, []string{"check", "key-check", "password-check"},
		},
		"of the key": {
			map[string]answer{"key-check": {http.StatusBadRequest, 782}},
			782, []string{"check", "key-check"},
		},
	} {
		t.Run(name, func(t *testing.T) {
			h, p := newCredentialHarness(t, "RUNNING")
			leaveMoveUnsettled(p, tc.refusals)
			config := withNewPassword().with("ssh_public_key", vmStr(newSSHKey)).
				with("local_network_id", vmNum(vmNetNew)).with("name", vmStr("web-2"))

			res := h.apply(stateWithCredentials(), config)

			res.wantFailed(t, "VM 7", fmt.Sprintf("[%d]", tc.code))
			wantNoValues(t, res)
			wantSent(t, p, tc.sent...)
			h.wantStatus("RUNNING")
		})
	}
}

// A refusal that the panel could not name before the move comes after it: the error says why the
// password was not checked before, and the next plan sends the password alone.
func TestVmCredentials_UnsettledEarlierMoveAndARefusalAfterIt(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	leaveMoveUnsettled(p, map[string]answer{"password-check": panelBusy})
	p.refuse["password"] = answer{http.StatusConflict, 1034}
	config := withNewPassword().with("local_network_id", vmNum(vmNetNew))

	res := h.apply(stateWithCredentials(), config)

	// wantFailed also asks for the state to be as it was: the old network and the old password.
	res.wantFailed(t, "[1034]", "the move of the network included", "could not be checked before the move",
		"an earlier move of the virtual machine had not been finished")
	wantNoValues(t, res)
	wantSent(t, p, "check", "password-check", "stop", "move", "password", "start")
	h.wantStatus("RUNNING")
	if network, _, _, _, _, _ := h.panel.vm(); network != vmNetNew {
		t.Errorf("the VM is in network %d, want %d", network, vmNetNew)
	}

	// The next plan reads the VM first.
	read := readVM(t, h, stateWithCredentials())
	var prior vmValues
	if err := read.State.Raw.As((*map[string]tftypes.Value)(&prior)); err != nil {
		t.Fatalf("reading the refreshed state: %v", err)
	}
	if !prior["local_network_id"].Equal(vmNum(vmNetNew)) || !prior["password"].Equal(vmStr(oldPassword)) {
		t.Fatalf("the refreshed state has network %v, want %d and the old password", prior["local_network_id"], vmNetNew)
	}
	planned := h.planner.plan(prior, config)
	if len(planned.errors) > 0 || len(planned.requiresReplace) > 0 {
		t.Fatalf("errors %q, replace %v, want a change in place", planned.errors, planned.requiresReplace)
	}
	for name := range config {
		if changed := !planned.planned[name].Equal(prior[name]); changed != (name == "password") {
			t.Errorf("the next plan changes %s: %v, want only the password changed", name, changed)
		}
	}
}

// Without an unsettled move a refusal of a check ends the apply before anything changes.
func TestVmCredentials_RefusedBeforeAMove(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.refuse["password-check"] = answer{http.StatusConflict, 969}

	res := h.apply(stateWithCredentials(), withNewPassword().with("local_network_id", vmNum(vmNetNew)))

	res.wantFailed(t, "VM 7", "[969]")
	wantSent(t, p, "check", "password-check")
	h.wantStatus("RUNNING")
}

// Without an unsettled move a check refused as busy is not put off: a VM that stays busy ends the
// apply before anything changes.
func TestVmCredentials_BusyCheckWithoutAnUnsettledMoveStopsTheApply(t *testing.T) {
	h, p := newCredentialHarness(t, "RUNNING")
	p.refuse["password-check"] = panelBusy
	config := withNewPassword().with("name", vmStr("web-2")).with("disk_size", vmNum(30)).
		with("timeouts", vmTimeouts(t, h.planner, vmNullS, vmStr("300ms")))

	res := h.apply(stateWithCredentials(), config)

	res.wantFailed(t, "VM 7", "[961]")
	wantNoValues(t, res)
	sent := p.sent()
	if len(sent) == 0 || slices.ContainsFunc(sent, func(call string) bool { return call != "password-check" }) {
		t.Errorf("calls = %v, want only the check of the password", sent)
	}
	h.wantStatus("RUNNING")
}
