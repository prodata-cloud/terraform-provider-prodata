package resources

import (
	"context"
	"fmt"
	"time"

	"terraform-provider-prodata/internal/client"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/types"
)

// credentialAction is what an update does with password or ssh_public_key.
type credentialAction int

const (
	// credentialKeep: nothing to send; the value is unchanged, or removed from the configuration.
	credentialKeep credentialAction = iota
	// credentialSend: the new value is set on the VM.
	credentialSend
	// credentialUnknown: the new value is not known yet; apply decides by what it turns out to be.
	credentialUnknown
	// credentialRecord: the state has no value (after an import, after the attribute was removed, or
	// for a key added to a VM created without one), so the configured one is only written to state.
	credentialRecord
)

// credentialActionOf is the one rule, for ModifyPlan and Update alike, of what becomes of password
// and ssh_public_key.
func credentialActionOf(state, plan types.String) credentialAction {
	switch {
	case plan.IsNull() || plan.Equal(state):
		return credentialKeep
	case state.IsNull():
		return credentialRecord
	case plan.IsUnknown():
		return credentialUnknown
	}
	return credentialSend
}

// changes reports whether the value on the VM changes, or may.
func (a credentialAction) changes() bool { return a == credentialSend || a == credentialUnknown }

const (
	credentialRebootSummary    = "Changing password reboots the virtual machine"
	credentialMayRebootSummary = "Changing password may reboot the virtual machine"
	credentialKeySummary       = "The new SSH key takes effect after the next restart of the virtual machine"
	credentialStopSummary      = "The new sign-in data takes effect with the stop and start of this apply"
	credentialRecordSummary    = "Recorded in state only, not sent to the virtual machine"
)

// credentialWarnings is what terraform plan says of password and ssh_public_key. vm is the VM as the
// panel reports it, nil when it was not read; stops says whether something else in the same apply
// stops a running VM and starts it again, and moveOnly that only a move of the network does. No value
// is named.
func credentialWarnings(password, key credentialAction, vm *client.Vm, stops, moveOnly bool) diag.Diagnostics {
	var diags diag.Diagnostics

	recorded := ""
	switch {
	case password == credentialRecord && key == credentialRecord:
		recorded = "password and ssh_public_key have"
	case password == credentialRecord:
		recorded = "password has"
	case key == credentialRecord:
		recorded = "ssh_public_key has"
	}
	if recorded != "" {
		diags.AddWarning(credentialRecordSummary,
			recorded+" no value in the Terraform state yet (after an import, after the attribute was removed from "+
				"the configuration, or for a key added to a virtual machine that was created without one), so this "+
				"apply only records the configured value: nothing is sent to the virtual machine. To set it on the "+
				"virtual machine, change the value once more and apply again.")
	}
	if !password.changes() && !key.changes() {
		return diags
	}

	// A VM that could not be read may be running.
	running := vm == nil || vm.Status == "RUNNING"
	switch {
	case stops && running:
		what := "password"
		switch {
		case password.changes() && key.changes():
			what = "password and SSH key"
		case key.changes():
			what = "SSH key"
		}
		when := "This apply stops and starts the virtual machine once for all changes"
		if vm == nil {
			when = "The virtual machine could not be read. If the virtual machine is running, this apply stops and " +
				"starts it once for all changes"
		}
		detail := fmt.Sprintf("%s; the new %s takes effect when it starts, without a separate reboot.", when, what)
		if moveOnly {
			detail += " If the virtual machine is already in that network, it is not stopped for the move: a new " +
				"password then reboots it, and a new SSH key without a new password takes effect after the next restart."
		}
		diags.AddWarning(credentialStopSummary, detail)

	case password.changes() && running:
		summary, both := credentialRebootSummary, ""
		var detail string
		switch {
		case password == credentialUnknown:
			summary = credentialMayRebootSummary
			detail = "The new password is known only after other resources are applied. If it differs from the " +
				"current one, a running virtual machine is rebooted to apply it."
			if key.changes() {
				both = " The new SSH key takes effect with that reboot, or else after the next restart."
			}
		case vm == nil:
			summary = credentialMayRebootSummary
			detail = "The virtual machine could not be read. If the virtual machine is running, it is rebooted to " +
				"apply the new password."
			if key.changes() {
				both = " It is rebooted once, after which the new password and the new SSH key both take effect."
			}
		case key.changes():
			detail = "The virtual machine is running: it is rebooted once, after which the new password and the new " +
				"SSH key both take effect. The virtual machine is not recreated."
		default:
			detail = "The virtual machine is running: it is rebooted to apply the new password. The virtual machine " +
				"is not recreated."
		}
		diags.AddWarning(summary, detail+both)

	case key.changes():
		diags.AddWarning(credentialKeySummary,
			"The SSH key is changed without a reboot: the guest applies the new key at the next restart of the "+
				"virtual machine.")
	}
	return diags
}

// credentialUpdate is what one Update does with a new password and SSH key.
type credentialUpdate struct {
	// accepted writes the state after the panel took a value: whatever fails next, it is kept.
	accepted func()
	// unchecked says which values the panel could not check beforehand (see checkCredentials).
	unchecked uncheckedCredentials
	// passwordSent is true once the panel has taken the new password in this update.
	passwordSent bool
	// unapplied is the error of a password that is saved while its reboot is not: it fails the apply
	// after the whole state is written.
	unapplied diag.Diagnostics
}

// credentialsDue reports whether the update has a password or an SSH key to send.
func credentialsDue(state, plan *VmResourceModel) bool {
	return credentialActionOf(state.Password, plan.Password) == credentialSend ||
		credentialActionOf(state.SSHPublicKey, plan.SSHPublicKey) == credentialSend
}

// uncheckedCredentials says which of the new values the panel could not check beforehand.
type uncheckedCredentials struct{ password, key bool }

// checkCredentials asks the panel, before anything is done to the VM, whether it will take the new
// SSH key and password. unsettledMove says that an earlier move of the VM was not finished: the panel
// then refuses these checks as busy until the move of this apply settles it, so each is made once, and
// one that is refused as busy is put off. It returns which were.
func (r *VmResource) checkCredentials(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts, unsettledMove bool) (uncheckedCredentials, *updateStepError) {
	var unchecked uncheckedCredentials
	var options []client.CredentialOption
	if unsettledMove {
		options = append(options, client.WithOneAttempt())
	}
	putOff := func(err error) bool { return unsettledMove && client.IsCredentialBusy(err) }

	if credentialActionOf(state.SSHPublicKey, plan.SSHPublicKey) == credentialSend {
		err := r.client.ChangeVmSSHKey(ctx, vmID, plan.SSHPublicKey.ValueString(), true, opts, options...)
		if unchecked.key = putOff(err); err != nil && !unchecked.key {
			return unchecked, credentialRefusal("Unable to Check VM SSH Key", vmID, err)
		}
	}
	if credentialActionOf(state.Password, plan.Password) == credentialSend {
		_, err := r.client.ChangeVmPassword(ctx, vmID, plan.Password.ValueString(), true, opts, options...)
		if unchecked.password = putOff(err); err != nil && !unchecked.password {
			return unchecked, credentialRefusal("Unable to Check VM Password", vmID, err)
		}
	}
	return unchecked, nil
}

// credentialRefusal is the step that failed with a refusal of the panel.
func credentialRefusal(summary string, vmID int64, err error) *updateStepError {
	if client.IsRouteMissing(err) {
		return &updateStepError{"The panel cannot change the password or SSH key of an existing virtual machine",
			fmt.Errorf("VM %d: the panel has no call for it; the panel has to be updated: %w", vmID, err)}
	}
	return &updateStepError{summary, fmt.Errorf("VM %d: %w", vmID, err)}
}

// refusalOfValue is the step that failed because the panel refused to take a new value. unchecked
// says that the value could not be checked beforehand, which the error then explains.
func refusalOfValue(summary string, vmID int64, err error, unchecked bool) *updateStepError {
	if unchecked {
		err = fmt.Errorf("the new value could not be checked before the move, because an earlier move of the "+
			"virtual machine had not been finished: %w", err)
	}
	return credentialRefusal(summary, vmID, err)
}

// sendCredentials sets the new SSH key and then the new password: the key first, so that the reboot
// that applies the password applies it too. A value the panel has taken is moved into state at
// once. It returns what the panel said of the reboot of the password.
func (r *VmResource) sendCredentials(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts, update *credentialUpdate) (string, *updateStepError) {
	if credentialActionOf(state.SSHPublicKey, plan.SSHPublicKey) == credentialSend {
		if err := r.client.ChangeVmSSHKey(ctx, vmID, plan.SSHPublicKey.ValueString(), false, opts); err != nil {
			if client.IsCredentialOutcomeUnknown(err) {
				return "", &updateStepError{"The outcome of the SSH key change is unknown",
					fmt.Errorf("VM %d: the panel did not say whether it accepted the new SSH key, so the SSH key may "+
						"have been changed. Apply again: the key is sent once more. %w", vmID, err)}
			}
			return "", refusalOfValue("Unable to Change VM SSH Key", vmID, err, update.unchecked.key)
		}
		state.SSHPublicKey = plan.SSHPublicKey
		update.accepted()
	}
	if credentialActionOf(state.Password, plan.Password) != credentialSend {
		return "", nil
	}
	reboot, err := r.client.ChangeVmPassword(ctx, vmID, plan.Password.ValueString(), false, opts)
	if err != nil {
		if client.IsCredentialOutcomeUnknown(err) {
			return "", &updateStepError{"The outcome of the password change is unknown",
				fmt.Errorf("VM %d: the panel did not say whether it accepted the new password, so the password may "+
					"have been changed, and a running virtual machine may be rebooted. Apply again: the password is "+
					"sent once more. %w", vmID, err)}
		}
		return "", refusalOfValue("Unable to Change VM Password", vmID, err, update.unchecked.password)
	}
	state.Password = plan.Password
	update.passwordSent = true
	update.accepted()
	return reboot, nil
}

// changeCredentials sends the new SSH key and password to a VM that nothing else stops, and waits
// for the reboot the password asks for.
func (r *VmResource) changeCredentials(ctx context.Context, vmID int64, state, plan *VmResourceModel, opts *client.RequestOpts, update *credentialUpdate) *updateStepError {
	reboot, failed := r.sendCredentials(ctx, vmID, state, plan, opts, update)
	if failed != nil {
		return failed
	}
	if update.passwordSent {
		update.unapplied.Append(r.awaitPasswordReboot(ctx, vmID, reboot, opts)...)
	}
	return nil
}

// awaitPasswordReboot waits for the reboot that applies a new password to end and for the VM to be
// RUNNING again; reboot is what the panel answered to the change. It returns nothing when the
// password needs no reboot or the reboot completed, and otherwise the error of a password that is
// saved but not applied. The wait is bounded by ctx (timeouts.update). The VM is not stopped or
// started here.
func (r *VmResource) awaitPasswordReboot(ctx context.Context, vmID int64, reboot string, opts *client.RequestOpts) diag.Diagnostics {
	for reboot == client.RebootInProgress {
		outcome, err := r.client.GetVmPasswordReboot(ctx, vmID, opts)
		switch {
		case err == nil:
			reboot = outcome
		case !inconclusive(err):
			return passwordNotConfirmed(vmID, fmt.Sprintf("its outcome could not be read: %v", err))
		}
		if reboot == client.RebootInProgress && !pause(ctx, r.pollInterval()) {
			why := fmt.Sprintf("it was still running when the wait ended: %v", ctx.Err())
			if err != nil {
				why += fmt.Sprintf("; the last read of its outcome failed: %v", err)
			}
			return passwordNotConfirmed(vmID, why)
		}
	}

	switch reboot {
	case client.RebootNotRequired:
		return nil
	case client.RebootNotStarted:
		return passwordNotRebooted(vmID, "the platform saw no new reboot, though one that ended at once may have gone "+
			"unnoticed (if the new password already works, there is nothing to do)")
	case client.RebootFailed:
		return passwordNotRebooted(vmID, "the reboot failed")
	case client.RebootCompleted:
	default:
		return passwordNotConfirmed(vmID, "the panel does not know the outcome of the reboot")
	}

	// The status of the VM in the panel can trail the outcome of the reboot.
	status := "unknown"
	for {
		vm, err := r.client.GetVmStatus(ctx, vmID, opts)
		switch {
		case err == nil:
			status = vm.Status
			switch status {
			case "RUNNING":
				return nil
			case "ERROR", "DELETED":
				return passwordNotConfirmed(vmID, "the virtual machine is in status "+status)
			}
		case !inconclusive(err):
			return passwordNotConfirmed(vmID, fmt.Sprintf("the virtual machine could not be read: %v", err))
		}
		if !pause(ctx, r.pollInterval()) {
			return passwordNotConfirmed(vmID, fmt.Sprintf("the virtual machine is not RUNNING (last status %s): %v", status, ctx.Err()))
		}
	}
}

// pause waits for d and reports whether ctx is still alive afterwards.
func pause(ctx context.Context, d time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d):
		return true
	}
}

// passwordNotRebooted is the error of a saved password whose reboot did not happen.
func passwordNotRebooted(vmID int64, why string) diag.Diagnostics {
	return diag.Diagnostics{diag.NewErrorDiagnostic("The password was changed, but the virtual machine was not rebooted",
		fmt.Sprintf("VM %d: the new password is saved, but the virtual machine was not rebooted: %s. Stop and start "+
			"it yourself for the new password to take effect.", vmID, why))}
}

// passwordNotStarted is the error of a saved password whose VM was stopped and did not start again,
// after everything else was done.
func passwordNotStarted(vmID int64, err error) diag.Diagnostics {
	return passwordNotRebooted(vmID, fmt.Sprintf("the changes of this apply are made, but it failed to start again: %v", err))
}

// passwordNotConfirmed is the error of a saved password whose reboot nothing confirmed.
func passwordNotConfirmed(vmID int64, why string) diag.Diagnostics {
	return diag.Diagnostics{diag.NewErrorDiagnostic("The password was changed, but the reboot was not confirmed",
		fmt.Sprintf("VM %d: the new password is saved, but the reboot of the virtual machine was not confirmed: %s. "+
			"Stop and start it yourself for the new password to take effect.", vmID, why))}
}
