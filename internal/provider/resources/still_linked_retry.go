package resources

import (
	"context"
	"time"

	"github.com/hashicorp/terraform-plugin-log/tflog"

	"terraform-provider-prodata/internal/client"
)

// stillLinkedCode is the panel's refusal to delete a network or a public IP that a VM still uses.
const stillLinkedCode = 708

var (
	// stillLinkedWindow bounds the wait: a deleted router's VM is torn down on the panel's next
	// scheduler tick (about a minute), and holds its networks until then.
	stillLinkedWindow   = 4 * time.Minute
	stillLinkedInterval = 15 * time.Second
)

// deleteWhileStillLinked sends del again while the panel answers 708, for at most
// stillLinkedWindow (and within ctx). In one destroy Terraform deletes a router before its
// networks and public IP, but the panel deletes the router's VM a minute later, so the first
// delete of the network is refused although nothing will hold it for long. A 708 that outlasts
// the window is a real use and is returned.
func deleteWhileStillLinked(ctx context.Context, del func() error) error {
	deadline := time.Now().Add(stillLinkedWindow)
	for {
		err := del()
		if err == nil || !client.IsAPIError(err, stillLinkedCode) || time.Now().Add(stillLinkedInterval).After(deadline) {
			return err
		}
		tflog.Info(ctx, "Still in use (708), waiting for a deleted router's VM to go", map[string]any{"error": err.Error()})
		select {
		case <-ctx.Done():
			return err
		case <-time.After(stillLinkedInterval):
		}
	}
}
