package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

const (
	testVMPassword = "test-new-password"
	testVMSSHKey   = "ssh-ed25519 AAAATESTKEY user@example"
)

func TestChangeVmPassword_SendsTheValueInTheBodyOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		dryRun bool
		reply  string
		query  string
		want   string
	}{
		"change": {false, `{"success":true,"data":{"reboot":"IN_PROGRESS"}}`, "projectTag=proj&region=UZ5", RebootInProgress},
		"check":  {true, `{"success":true,"data":{"reboot":null}}`, "projectTag=proj&region=UZ5&dryRun=true", ""},
	} {
		t.Run(name, func(t *testing.T) {
			server, seen := recordingServer(t, tc.reply)
			got, err := newTestClient(t, server).ChangeVmPassword(context.Background(), 118, testVMPassword, tc.dryRun,
				&RequestOpts{Region: "UZ5", ProjectTag: "proj"})
			if err != nil || got != tc.want {
				t.Fatalf("reboot = %q, err = %v; want %q", got, err, tc.want)
			}
			want := recordedRequest{http.MethodPut, "/panel-main/api/v2/vms/118/password", tc.query, `{"password":"test-new-password"}`}
			if len(*seen) != 1 || (*seen)[0] != want {
				t.Fatalf("requests = %+v, want %+v", *seen, want)
			}
		})
	}
}

func TestChangeVmSSHKey_SendsTheValueInTheBodyOnly(t *testing.T) {
	for name, tc := range map[string]struct {
		dryRun bool
		query  string
	}{
		"change": {false, "projectTag=proj&region=UZ5"},
		"check":  {true, "projectTag=proj&region=UZ5&dryRun=true"},
	} {
		t.Run(name, func(t *testing.T) {
			server, seen := recordingServer(t, `{"success":true,"data":null}`)
			err := newTestClient(t, server).ChangeVmSSHKey(context.Background(), 118, testVMSSHKey, tc.dryRun,
				&RequestOpts{Region: "UZ5", ProjectTag: "proj"})
			if err != nil {
				t.Fatal(err)
			}
			want := recordedRequest{http.MethodPut, "/panel-main/api/v2/vms/118/ssh-key", tc.query,
				`{"sshPublicKey":"ssh-ed25519 AAAATESTKEY user@example"}`}
			if len(*seen) != 1 || (*seen)[0] != want {
				t.Fatalf("requests = %+v, want %+v", *seen, want)
			}
		})
	}
}

func TestGetVmPasswordReboot(t *testing.T) {
	for name, tc := range map[string]struct{ reply, want string }{
		"completed":   {`{"success":true,"data":{"reboot":"COMPLETED"}}`, RebootCompleted},
		"not known":   {`{"success":true,"data":{"reboot":null}}`, ""},
		"no data":     {`{"success":true,"data":null}`, ""},
		"a new value": {`{"success":true,"data":{"reboot":"SOMETHING_NEW"}}`, "SOMETHING_NEW"},
	} {
		t.Run(name, func(t *testing.T) {
			server, seen := recordingServer(t, tc.reply)
			got, err := newTestClient(t, server).GetVmPasswordReboot(context.Background(), 118,
				&RequestOpts{Region: "UZ5", ProjectTag: "proj"})
			if err != nil || got != tc.want {
				t.Fatalf("reboot = %q, err = %v; want %q", got, err, tc.want)
			}
			want := recordedRequest{http.MethodGet, "/panel-main/api/v2/vms/118/password", "projectTag=proj&region=UZ5", ""}
			if len(*seen) != 1 || (*seen)[0] != want {
				t.Fatalf("requests = %+v, want %+v", *seen, want)
			}
		})
	}
}

// credentialServer answers every request the same way and counts them; status 0 drops the connection.
func credentialServer(t *testing.T, status int, body string) (*Client, *atomic.Int64) {
	t.Helper()
	var requests atomic.Int64
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		requests.Add(1)
		if status == 0 {
			panic(http.ErrAbortHandler)
		}
		w.WriteHeader(status)
		_, _ = w.Write([]byte(body))
	}))
	t.Cleanup(server.Close)
	return newTestClient(t, server), &requests
}

func credentialRefusal(code int) string {
	return fmt.Sprintf(`{"success":false,"data":null,"errors":[{"code":%d,"message":"refused"}]}`, code)
}

// A change whose answer does not say whether it was accepted is sent once: repeating it would
// reboot the VM a second time.
func TestVmCredentials_AnUnknownOutcomeIsSentOnce(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
	}{
		"dropped connection":       {0, ""},
		"bad gateway":              {http.StatusBadGateway, "<html>Bad Gateway</html>"},
		"627":                      {http.StatusInternalServerError, credentialRefusal(627)},
		"627 with another HTTP":    {http.StatusBadRequest, credentialRefusal(627)},
		"another 503":              {http.StatusServiceUnavailable, credentialRefusal(744)},
		"unreadable success":       {http.StatusOK, "<html>hello</html>"},
		"success without envelope": {http.StatusOK, "{}"},
	} {
		t.Run(name, func(t *testing.T) {
			c, requests := credentialServer(t, tc.status, tc.body)
			_, passwordErr := c.ChangeVmPassword(context.Background(), 118, testVMPassword, false, nil)
			if got := requests.Load(); got != 1 {
				t.Errorf("the password was sent %d times, want once", got)
			}
			keyErr := c.ChangeVmSSHKey(context.Background(), 118, testVMSSHKey, false, nil)
			if got := requests.Load(); got != 2 {
				t.Errorf("the key was sent %d times, want once", got-1)
			}
			for value, err := range map[string]error{testVMPassword: passwordErr, testVMSSHKey: keyErr} {
				if err == nil || !IsCredentialOutcomeUnknown(err) {
					t.Errorf("err = %v, want an unknown outcome", err)
				} else if strings.Contains(err.Error(), value) {
					t.Errorf("the error has the value in it: %v", err)
				}
			}
		})
	}
}

func TestVmCredentials_ARefusalIsNotAnUnknownOutcome(t *testing.T) {
	c, requests := credentialServer(t, http.StatusForbidden, credentialRefusal(787))
	_, err := c.ChangeVmPassword(context.Background(), 118, testVMPassword, false, nil)
	if !IsAPIError(err, 787) || IsCredentialOutcomeUnknown(err) || requests.Load() != 1 {
		t.Fatalf("err = %v after %d requests, want the refusal 787, known, sent once", err, requests.Load())
	}

	for _, code := range []int{961, 370971} {
		busy := &APIError{StatusCode: http.StatusServiceUnavailable, Codes: []int{code}}
		if IsCredentialOutcomeUnknown(busy) || IsCredentialOutcomeUnknown(fmt.Errorf("wrapped: %w", busy)) {
			t.Errorf("503 / %d says that nothing was done, it is not an unknown outcome", code)
		}
	}
	both := &APIError{StatusCode: http.StatusServiceUnavailable, Codes: []int{961, 627}}
	if !IsCredentialOutcomeUnknown(both) {
		t.Error("a 627 next to 961 leaves the outcome unknown")
	}
	if IsCredentialOutcomeUnknown(nil) {
		t.Error("no error is no unknown outcome")
	}
}

// A context that ends while the client waits to repeat a request refused as busy leaves nothing
// unknown: the panel said that nothing was done.
func TestVmCredentials_ABusyRefusalStaysKnownWhenTheWaitIsCut(t *testing.T) {
	c, requests := credentialServer(t, http.StatusServiceUnavailable, credentialRefusal(961))
	for _, change := range []func(context.Context) error{
		func(ctx context.Context) error {
			_, err := c.ChangeVmPassword(ctx, 118, testVMPassword, false, nil)
			return err
		},
		func(ctx context.Context) error { return c.ChangeVmSSHKey(ctx, 118, testVMSSHKey, false, nil) },
	} {
		ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
		before := requests.Load()
		err := change(ctx)
		cancel()
		if got := requests.Load() - before; got != 1 {
			t.Errorf("%d requests within the wait, want 1", got)
		}
		if !IsAPIError(err, 961) || !errors.Is(err, context.DeadlineExceeded) || IsCredentialOutcomeUnknown(err) {
			t.Errorf("err = %v, want the refusal 961 and the deadline, not an unknown outcome", err)
		}
	}
}

// A check sent once returns the refusal at once, and only a 503 with the one code 961 or 370971
// says that the VM is busy and nothing was done.
func TestVmCredentials_ACheckSentOnceSaysThatTheVMIsBusy(t *testing.T) {
	for name, tc := range map[string]struct {
		status int
		body   string
		busy   bool
	}{
		"961":    {http.StatusServiceUnavailable, credentialRefusal(961), true},
		"370971": {http.StatusServiceUnavailable, credentialRefusal(370971), true},
		"969":    {http.StatusConflict, credentialRefusal(969), false},
		"370970": {http.StatusConflict, credentialRefusal(370970), false},
		"787":    {http.StatusForbidden, credentialRefusal(787), false},
		"961 with another code": {http.StatusServiceUnavailable,
			`{"success":false,"data":null,"errors":[{"code":961,"message":"refused"},{"code":627,"message":"refused"}]}`, false},
	} {
		t.Run(name, func(t *testing.T) {
			c, requests := credentialServer(t, tc.status, tc.body)
			// The wait ends before a second repeat would: a check that is repeated does not hang the test.
			ctx, cancel := context.WithTimeout(context.Background(), 3*time.Second)
			defer cancel()

			_, passwordErr := c.ChangeVmPassword(ctx, 118, testVMPassword, true, nil, WithOneAttempt())
			if got := requests.Load(); got != 1 {
				t.Errorf("the password was checked %d times, want once", got)
			}
			before := requests.Load()
			keyErr := c.ChangeVmSSHKey(ctx, 118, testVMSSHKey, true, nil, WithOneAttempt())
			if got := requests.Load() - before; got != 1 {
				t.Errorf("the key was checked %d times, want once", got)
			}
			for _, err := range []error{passwordErr, keyErr} {
				if err == nil || IsCredentialBusy(err) != tc.busy {
					t.Errorf("IsCredentialBusy(%v) = %v, want %v", err, IsCredentialBusy(err), tc.busy)
				}
			}
		})
	}
}

// Only a check asked for one attempt is sent once: an ordinary check and a change are repeated after
// a refusal that says the VM is busy.
func TestVmCredentials_OtherRequestsAreRepeatedWhileTheVMIsBusy(t *testing.T) {
	for name, tc := range map[string]struct {
		dryRun  bool
		options []CredentialOption
	}{
		"an ordinary check":              {dryRun: true},
		"a change asked for one attempt": {options: []CredentialOption{WithOneAttempt()}},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			var requests atomic.Int64
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				if requests.Add(1) == 1 {
					w.WriteHeader(http.StatusServiceUnavailable)
					_, _ = w.Write([]byte(credentialRefusal(961)))
					return
				}
				_, _ = w.Write([]byte(`{"success":true,"data":null}`))
			}))
			t.Cleanup(server.Close)

			err := newTestClient(t, server).ChangeVmSSHKey(context.Background(), 118, testVMSSHKey, tc.dryRun, nil, tc.options...)
			if err != nil || requests.Load() != 2 {
				t.Errorf("err = %v after %d requests, want success after 2", err, requests.Load())
			}
		})
	}
}
