package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/hashicorp/terraform-plugin-framework/types"

	"terraform-provider-prodata/internal/client"
)

// A newer panel answers 366872 (HTTP 503) where a protocol the request needs is switched off in the
// region, and 366871 (HTTP 409) for a refusal: both say nothing was changed. 366870 (HTTP 503)
// says the operation is still running.
const (
	switchedOffText = "Durable power children are disabled until all services are upgraded"
	failedProbeText = "Known VM power operations are unavailable: connection refused"
)

func TestInconclusive_ConsoleOperationCodes(t *testing.T) {
	for _, tc := range []struct {
		name    string
		status  int
		code    int
		message string
		want    bool
	}{
		{"protocol switched off", 503, client.ProtocolUnavailableCode, switchedOffText, false},
		{"failed probe", 503, client.ProtocolUnavailableCode, failedProbeText, true},
		{"refused", 409, client.OperationRefusedCode, "refused", false},
		{"still running", 503, client.OperationStillRunningCode, "running", true},
		{"plain 503", 503, 0, "", true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &client.APIError{StatusCode: tc.status, Message: tc.message}
			if tc.code != 0 {
				err.Codes = []int{tc.code}
			}
			if got := inconclusive(err); got != tc.want {
				t.Errorf("inconclusive = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestRestartProtocolSwitchedOffRestartsThePlainWay(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	p.messages = map[int]string{client.ProtocolUnavailableCode: switchedOffText}
	h := &hookRecorder{p: p}
	_, err := p.restartWithHook(t, c, generousTime, h)
	if err != nil || h.calls != 1 || p.current() != "RUNNING" {
		t.Fatalf("restart with the protocol switched off: hook=%d posts=%v status=%s err=%v", h.calls, p.posts(), p.current(), err)
	}
}

func TestResizeProtocolSwitchedOffStopsThePlainWay(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	p.messages = map[int]string{client.ProtocolUnavailableCode: switchedOffText}
	r := &VmResource{client: c, poll: time.Millisecond}
	stopped, err := r.stopIfRunning(context.Background(), 7, nil)
	if err != nil || !stopped || len(p.posts()) != 1 {
		t.Fatalf("resize with the protocol switched off: stopped=%v posts=%v err=%v", stopped, p.posts(), err)
	}
}

func TestPublicIPRebootProtocolSwitchedOffAttaches(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	p.messages = map[int]string{client.ProtocolUnavailableCode: switchedOffText}
	out := pipCreate(t, c, pipCreatePlan(t, "true", ""))
	if out.Diagnostics.HasError() {
		t.Fatalf("public IP with reboot, protocol switched off: posts=%v diag=%v", p.posts(), out.Diagnostics)
	}
}

// A 366872 of a failed probe is no switch: the restart is not done the plain way.
func TestRestartFailedProbeIsNoFallback(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	p.messages = map[int]string{client.ProtocolUnavailableCode: failedProbeText}
	r := &VmResource{client: c, poll: time.Millisecond}
	if _, err := r.stopIfRunning(context.Background(), 7, nil); err == nil || len(p.posts()) != 0 {
		t.Fatalf("a failed probe stopped the VM: posts=%v err=%v", p.posts(), err)
	}
}

// switchedOffGatewayPanel has recoverable gateway and power operations switched off (366872) and
// takes the plain gateway write. probeFailed makes its 366872 a failed probe instead.
type switchedOffGatewayPanel struct {
	mu                         sync.Mutex
	gateway                    *string
	probeFailed                bool
	dryRuns, writes, protocols int
}

func (p *switchedOffGatewayPanel) serve(w http.ResponseWriter, q *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v}) }
	switch {
	case strings.HasSuffix(q.URL.Path, "/capabilities"):
		text := switchedOffText
		if p.probeFailed {
			text = failedProbeText
		}
		w.WriteHeader(http.StatusServiceUnavailable)
		_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "data": nil,
			"errors": []map[string]any{{"code": client.ProtocolUnavailableCode, "message": text}}})
	case strings.HasSuffix(q.URL.Path, "/status"):
		ok(map[string]any{"id": 7, "status": "STOPPED"})
	case strings.HasSuffix(q.URL.Path, "/gateway") && q.Method == http.MethodGet:
		ok(map[string]any{"interfaceId": 91, "networkId": 42, "gateway": p.gateway, "present": p.gateway != nil, "pending": false,
			"reconcileRequired": false, "otherGatewayActive": false, "requiresGuestConfiguration": false})
	case strings.HasSuffix(q.URL.Path, "/gateway") && q.Method == http.MethodPut:
		var body client.ChangeVmGatewayRequest
		_ = json.NewDecoder(q.Body).Decode(&body)
		changed := p.gateway == nil || body.Gateway == nil || *p.gateway != *body.Gateway
		if q.URL.Query().Get("dryRun") == "true" {
			p.dryRuns++
		} else {
			p.writes++
			p.gateway = body.Gateway
		}
		ok(map[string]any{"interfaceId": 91, "networkId": 42, "gateway": body.Gateway, "changed": changed,
			"previousGatewayOnAnotherInterface": false, "requiresGuestConfiguration": false})
	default:
		p.protocols++
		http.Error(w, "unexpected request", http.StatusInternalServerError)
	}
}

func switchedOffGateway(t *testing.T) (*VmGatewayResource, *switchedOffGatewayPanel) {
	t.Helper()
	p := &switchedOffGatewayPanel{}
	s := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(s.Close)
	c, err := client.New(client.Config{APIBaseURL: s.URL, APIKeyID: "fake", APISecretKey: "fake", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatal(err)
	}
	return &VmGatewayResource{client: c, poll: time.Millisecond}, p
}

func TestGatewayProtocolSwitchedOffUsesThePlainWrite(t *testing.T) {
	r, p := switchedOffGateway(t)
	data := gatewayModel()
	data.ConfigureGuest = types.BoolValue(false)
	gateway := "192.0.2.1"
	result, diags := r.apply(context.Background(), &data, client.ChangeVmGatewayRequest{NetworkID: 42, Gateway: &gateway})
	if diags.HasError() || result == nil || p.dryRuns != 1 || p.writes != 1 || p.protocols != 0 {
		t.Fatalf("diag=%v result=%+v panel=%+v", diags, result, p)
	}
	if p.gateway == nil || *p.gateway != gateway || data.InterfaceID.ValueInt64() != 91 || data.PlatformOperationUUID.ValueString() != "" {
		t.Fatalf("gateway=%v state=%+v", p.gateway, data)
	}
}

func TestGatewayProtocolSwitchedOffRefusesGuestConfiguration(t *testing.T) {
	r, p := switchedOffGateway(t)
	data := gatewayModel()
	data.ConfigureGuest = types.BoolValue(true)
	gateway := "192.0.2.1"
	_, diags := r.apply(context.Background(), &data, client.ChangeVmGatewayRequest{NetworkID: 42, Gateway: &gateway})
	if !diags.HasError() || p.dryRuns+p.writes+p.protocols != 0 {
		t.Fatalf("diag=%v panel=%+v", diags, p)
	}
	if detail := diags.Errors()[0].Detail(); !strings.Contains(detail, "configure_guest = false") {
		t.Errorf("detail does not say what to do: %s", detail)
	}
}

// A gateway once set by the recoverable protocol and now written the plain way must not keep the
// old operation: Delete would read it back and take its gateway for the one that is set.
func TestGatewayPlainWriteDropsTheFinishedOperation(t *testing.T) {
	r, p := switchedOffGateway(t)
	data := gatewayModel()
	data.ConfigureGuest = types.BoolValue(false)
	data.PlatformOperationUUID = types.StringValue("11111111-2222-3333-4444-555555555555")
	data.PlatformOperationStatus = types.StringValue("SUCCESS")
	gateway := "192.0.2.7"
	if _, diags := r.apply(context.Background(), &data, client.ChangeVmGatewayRequest{NetworkID: 42, Gateway: &gateway}); diags.HasError() {
		t.Fatalf("diag=%v", diags)
	}
	if !data.PlatformOperationUUID.IsNull() || !data.PlatformOperationStatus.IsNull() || p.writes != 1 {
		t.Fatalf("the finished operation is still recorded: %+v panel=%+v", data, p)
	}
}

func TestGatewayFailedProbeIsNoFallback(t *testing.T) {
	r, p := switchedOffGateway(t)
	p.probeFailed = true
	data := gatewayModel()
	data.ConfigureGuest = types.BoolValue(false)
	gateway := "192.0.2.1"
	if _, diags := r.apply(context.Background(), &data, client.ChangeVmGatewayRequest{NetworkID: 42, Gateway: &gateway}); !diags.HasError() || p.dryRuns+p.writes != 0 {
		t.Fatalf("a failed probe fell back to the plain write: diag=%v panel=%+v", diags, p)
	}
}
