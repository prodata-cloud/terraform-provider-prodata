package client

import (
	"errors"
	"fmt"
	"strings"
)

// APIError is a structured error returned by the ProData API.
// It carries HTTP status code and business-logic error codes,
// enabling callers to match on specific codes without string parsing.
type APIError struct {
	StatusCode int
	Codes      []int
	Message    string
	RawBody    string
	RetrySafe  string
}

func (e *APIError) Error() string {
	if len(e.Codes) > 0 {
		msg := fmt.Sprintf("api error %v (http %d): %s", e.Codes, e.StatusCode, e.Message)
		for _, c := range e.Codes {
			if hint, ok := codeHints[c]; ok {
				msg += ". " + hint
			}
		}
		return msg
	}
	return fmt.Sprintf("api error (http %d): %s", e.StatusCode, e.Message)
}

// codeHints says what to do about panel codes whose text alone does not (and which the
// provider's calls may receive in the caller's profile language): the VM network-settings
// refusals 999 and 1000 and the unconfirmed VM deletion 1001. None is retried.
var codeHints = map[int]string{
	999: "The server has configuration changes that are not applied yet: start or restart it, " +
		"then apply again.",
	1000: "The server has a default gateway in more than one network, so its gateway cannot be read " +
		"or changed; contact ProData support to keep the gateway in one network.",
	1001: "The panel could not confirm the server's deletion: run the destroy again in a few minutes, " +
		"and contact ProData support if it persists.",
}

// HasCode reports whether this API error contains the given error code.
func (e *APIError) HasCode(code int) bool {
	for _, c := range e.Codes {
		if c == code {
			return true
		}
	}
	return false
}

// Console operation codes of newer panels (all three say what became of the request):
//   - OperationStillRunning (HTTP 503): the operation was accepted and is still being carried out;
//     sending it again would start a second one.
//   - OperationRefused (HTTP 409): the operation was refused and nothing was changed.
//   - ProtocolUnavailable (HTTP 503): a protocol the operation needs is switched off or not
//     supported in the region; nothing was changed.
const (
	OperationStillRunningCode = 366870
	OperationRefusedCode      = 366871
	ProtocolUnavailableCode   = 366872
)

// IsOperationStillRunning reports the panel's "accepted, still running" answer.
func IsOperationStillRunning(err error) bool { return IsAPIError(err, OperationStillRunningCode) }

// IsOperationRefused reports the panel's "refused, nothing changed" answer.
func IsOperationRefused(err error) bool { return IsAPIError(err, OperationRefusedCode) }

// IsProtocolUnavailable reports the panel's 366872: a protocol the request needs is switched off in
// the region, or the panel could not confirm it (a failed probe of a service behind it).
func IsProtocolUnavailable(err error) bool { return IsAPIError(err, ProtocolUnavailableCode) }

// IsProtocolSwitchedOff reports a 366872 that names a protocol switched off until the platform's
// upgrade is complete ("... disabled until ..."): nothing was changed and nothing will be until the
// switch, a final answer. A 366872 with another text is a probe that failed to reach a service of a
// protocol that may well be on, and says nothing final.
func IsProtocolSwitchedOff(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.HasCode(ProtocolUnavailableCode) && strings.Contains(apiErr.Message, "disabled until")
}

// IsAPIError reports whether err is (or wraps) an APIError with the given code.
func IsAPIError(err error, code int) bool {
	var apiErr *APIError
	if errors.As(err, &apiErr) {
		return apiErr.HasCode(code)
	}
	return false
}

// IsNotFound reports whether err indicates that the resource does not exist
// (HTTP 404, or API codes 601/703/628/736). Code 712 (cross-project — bucket
// exists but is owned by another project) is intentionally NOT treated as
// not-found: silently dropping state for someone else's bucket would be a footgun.
func IsNotFound(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.StatusCode == 404 {
		return true
	}
	return apiErr.HasCode(601) || apiErr.HasCode(703) || apiErr.HasCode(628) || apiErr.HasCode(736)
}

// IsVmNotFound accepts only the VM status API's explicit absence code.
func IsVmNotFound(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && apiErr.StatusCode != 401 && apiErr.StatusCode != 403 && hasOnlyCode(err, 601)
}

// IsLoadBalancerNotFound accepts only the load-balancer API's explicit absence code.
// Proxy404s and errors for other resource kinds never release LB ownership.
func IsLoadBalancerNotFound(err error) bool { return hasOnlyCode(err, 736) }

// IsBucketNotFound accepts only the bucket API's explicit absence code.
func IsBucketNotFound(err error) bool { return hasOnlyCode(err, 628) }

func hasOnlyCode(err error, code int) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && len(apiErr.Codes) == 1 && apiErr.Codes[0] == code
}

const LBSelectorFenceRetryProof = "lb-backend-selector-fence-v1"
const LBSelectorFenceRetryHeader = "X-Prodata-Retry-Safe"

// IsInsufficientFreeIPs reports whether err is the panel's "not enough free IPs
// in the network to allocate a load balancer" error (code 737). It is
// deliberately NOT folded into IsNotFound: this is a create-time validation
// failure, not a missing resource — treating it as not-found would mask it.
func IsInsufficientFreeIPs(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.HasCode(737)
}

// IsRetryableTransient classifies service-unavailable responses for reads and
// explicitly idempotent operations. It does not authorize replaying an arbitrary
// mutation: RetryOnBusy additionally requires a proven pre-write refusal.
// Code 806 is ambiguous unless accompanied by the explicit LB fence retry proof.
func IsRetryableTransient(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	if apiErr.HasCode(806) {
		return len(apiErr.Codes) == 1 && apiErr.StatusCode == 503 && apiErr.RetrySafe == LBSelectorFenceRetryProof
	}
	return apiErr.StatusCode == 503
}
