package resources

import (
	"context"
	"testing"
	"time"

	"terraform-provider-prodata/internal/client"
)

func shortStillLinked(t *testing.T, window time.Duration) {
	t.Helper()
	w, i := stillLinkedWindow, stillLinkedInterval
	stillLinkedWindow, stillLinkedInterval = window, time.Millisecond
	t.Cleanup(func() { stillLinkedWindow, stillLinkedInterval = w, i })
}

// A network a just-deleted router's VM still holds is deleted once the VM is gone.
func TestDeleteWhileStillLinked_WaitsForTheRouterVM(t *testing.T) {
	shortStillLinked(t, time.Minute)
	calls := 0
	err := deleteWhileStillLinked(context.Background(), func() error {
		calls++
		if calls < 3 {
			return &client.APIError{StatusCode: 400, Codes: []int{708}, Message: "linked"}
		}
		return nil
	})
	if err != nil || calls != 3 {
		t.Fatalf("err=%v calls=%d, want success on the third delete", err, calls)
	}
}

// A use that outlasts the window, and any other error, is returned.
func TestDeleteWhileStillLinked_GivesUp(t *testing.T) {
	shortStillLinked(t, 20*time.Millisecond)
	err := deleteWhileStillLinked(context.Background(), func() error {
		return &client.APIError{StatusCode: 400, Codes: []int{708}, Message: "linked"}
	})
	if !client.IsAPIError(err, 708) {
		t.Fatalf("want 708 after the window, got %v", err)
	}
	calls := 0
	err = deleteWhileStillLinked(context.Background(), func() error {
		calls++
		return &client.APIError{StatusCode: 409, Codes: []int{788}, Message: "router holds it"}
	})
	if calls != 1 || !client.IsAPIError(err, 788) {
		t.Fatalf("calls=%d err=%v, want 788 at once", calls, err)
	}
}
