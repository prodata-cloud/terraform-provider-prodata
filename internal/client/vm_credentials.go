package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strings"
)

// What became of the reboot that follows a change of the root password.
const (
	// RebootNotRequired: the VM was not running, so nothing is rebooted.
	RebootNotRequired = "NOT_REQUIRED"
	// RebootNotStarted: the password is set, but no new reboot was seen.
	RebootNotStarted = "NOT_STARTED"
	RebootInProgress = "IN_PROGRESS"
	RebootCompleted  = "COMPLETED"
	RebootFailed     = "FAILED"
)

// vmPasswordReboot is the data of the answers about the password of a VM. Reboot is null in the
// answer of a check, and in a read when the panel does not know the outcome.
type vmPasswordReboot struct {
	Reboot *string `json:"reboot"`
}

func (r vmPasswordReboot) value() string {
	if r.Reboot == nil {
		return ""
	}
	return *r.Reboot
}

// CredentialOption tunes ChangeVmPassword and ChangeVmSSHKey.
type CredentialOption func(*credentialCall)

type credentialCall struct {
	once bool
}

// WithOneAttempt makes a check (dryRun) send its request once: a refusal that says the VM is busy
// (see IsCredentialBusy) is returned at once. A change is not affected.
func WithOneAttempt() CredentialOption {
	return func(call *credentialCall) { call.once = true }
}

// IsCredentialBusy reports whether err, from a check or a change of a password or key, is a refusal
// that says the VM is busy and nothing was done: a 503 with the one code 961 or 370971.
func IsCredentialBusy(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode == http.StatusServiceUnavailable &&
		len(apiErr.Codes) == 1 && (apiErr.Codes[0] == 961 || apiErr.Codes[0] == 370971)
}

// ChangeVmPassword sets the root password of a VM; the panel reboots a running VM to apply it. It
// returns what became of that reboot, "" when the panel does not say. With dryRun every check of
// the change is made and nothing is changed.
func (c *Client) ChangeVmPassword(ctx context.Context, vmID int64, password string, dryRun bool, opts *RequestOpts, options ...CredentialOption) (string, error) {
	var answer vmPasswordReboot
	body := map[string]string{"password": password}
	if err := c.putVmCredential(ctx, vmID, "password", body, dryRun, &answer, opts, options); err != nil {
		return "", err
	}
	return answer.value(), nil
}

// ChangeVmSSHKey replaces the SSH public key of a VM. The panel requests no reboot: the guest
// applies the key at its next start. With dryRun every check is made and nothing is changed.
func (c *Client) ChangeVmSSHKey(ctx context.Context, vmID int64, sshPublicKey string, dryRun bool, opts *RequestOpts, options ...CredentialOption) error {
	// The answer has no data; asking for it all the same refuses a reply that is not the panel's.
	var answer struct{}
	body := map[string]string{"sshPublicKey": sshPublicKey}
	return c.putVmCredential(ctx, vmID, "ssh-key", body, dryRun, &answer, opts, options)
}

// GetVmPasswordReboot reads what became of the reboot after the last change of the password, ""
// when the panel does not know.
func (c *Client) GetVmPasswordReboot(ctx context.Context, vmID int64, opts *RequestOpts) (string, error) {
	var answer vmPasswordReboot
	path := scopedPath(fmt.Sprintf("/api/v2/vms/%d/password", vmID), opts)
	if err := c.Do(ctx, http.MethodGet, path, nil, &answer, opts); err != nil {
		return "", err
	}
	return answer.value(), nil
}

// putVmCredential sends a change of a password or key, or its check. It is repeated only after a
// refusal that says nothing was done (see retryNetworkSettingsBusy): a repeat of a change that
// was accepted would reboot the VM again. A check asked for one attempt is not repeated at all.
func (c *Client) putVmCredential(ctx context.Context, vmID int64, what string, body any, dryRun bool, result any, opts *RequestOpts, options []CredentialOption) error {
	var call credentialCall
	for _, option := range options {
		option(&call)
	}
	path := scopedPath(fmt.Sprintf("/api/v2/vms/%d/%s", vmID, what), opts)
	if dryRun {
		if strings.Contains(path, "?") {
			path += "&dryRun=true"
		} else {
			path += "?dryRun=true"
		}
	}
	if dryRun && call.once {
		return c.Do(ctx, http.MethodPut, path, body, result, opts)
	}
	var last error
	err := retryNetworkSettingsBusy(ctx, func() error {
		last = c.Do(ctx, http.MethodPut, path, body, result, opts)
		return last
	})
	// The wait to repeat a refused request was cut short: what the panel said of it stands.
	if err != nil && last != nil && !errors.Is(err, last) {
		return fmt.Errorf("%w; %w", last, err)
	}
	return err
}

// IsCredentialOutcomeUnknown reports whether err, from a change of a password or key, leaves open
// whether the panel accepted it: no answer of the panel (a dropped connection, a reply that cannot
// be read), the code 627, or a 5xx other than a 503 that says the VM is busy and nothing was done.
func IsCredentialOutcomeUnknown(err error) bool {
	if err == nil {
		return false
	}
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return true
	}
	switch {
	case apiErr.HasCode(PanelCodePlatformError):
		return true
	case IsCredentialBusy(err):
		return false
	case apiErr.StatusCode >= http.StatusInternalServerError:
		return true
	}
	// A success status with no code is not an answer of the panel either.
	return apiErr.StatusCode < http.StatusMultipleChoices && len(apiErr.Codes) == 0
}
