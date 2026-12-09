package resources

import (
	"context"
	"time"

	"terraform-provider-prodata/internal/client"
)

// retryKuberOnBusy is client.RetryOnBusy for the Kubernetes calls, except that a 503 by which
// the panel says the operation is switched off (client.IsKuberFeatureDisabled) ends the retry
// at once: it does not clear within the retry window.
func retryKuberOnBusy[T any](ctx context.Context, timeout time.Duration, fn func() (T, error)) (T, error) {
	var disabled error
	v, err := client.RetryOnBusy(ctx, timeout, func() (T, error) {
		v, err := fn()
		if client.IsKuberFeatureDisabled(err) {
			disabled = err
			var zero T
			return zero, nil
		}
		return v, err
	})
	if disabled != nil {
		var zero T
		return zero, disabled
	}
	return v, err
}
