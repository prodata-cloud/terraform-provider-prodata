package client

import (
	"errors"
	"fmt"
)

// APIError is a structured error returned by the ProData API.
// It carries HTTP status code and business-logic error codes,
// enabling callers to match on specific codes without string parsing.
type APIError struct {
	StatusCode int
	Codes      []int
	Message    string
	RawBody    string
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

// IsRetryableTransient reports whether err is a genuinely transient failure
// that is worth retrying — an HTTP 503 (Service Unavailable). The panel uses
// 503 for "no compute capacity" (744) and "no IP pool in region" (743), which
// may clear on their own. It deliberately excludes code 627 (a generic HTTP
// 500 catch-all for any unmapped/downstream failure): retrying that only masks
// the real error and stalls the apply.
func IsRetryableTransient(err error) bool {
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		return false
	}
	return apiErr.StatusCode == 503
}
