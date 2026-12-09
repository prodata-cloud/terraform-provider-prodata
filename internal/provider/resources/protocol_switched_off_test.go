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
func TestInconclusive_ConsoleOperationCodes(t *testing.T) {
	for _, tc := range []struct {
		name   string
		status int
		code   int
		want   bool
	}{
		{"protocol switched off", 503, client.ProtocolUnavailableCode, false},
		{"refused", 409, client.OperationRefusedCode, false},
		{"still running", 503, client.OperationStillRunningCode, true},
		{"plain 503", 503, 0, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			err := &client.APIError{StatusCode: tc.status}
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
	h := &hookRecorder{p: p}
	_, err := p.restartWithHook(t, c, generousTime, h)
	if err != nil || h.calls != 1 || p.current() != "RUNNING" {
		t.Fatalf("restart with the protocol switched off: hook=%d posts=%v status=%s err=%v", h.calls, p.posts(), p.current(), err)
	}
}

func TestResizeProtocolSwitchedOffStopsThePlainWay(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	r := &VmResource{client: c, poll: time.Millisecond}
	stopped, err := r.stopIfRunning(context.Background(), 7, nil)
	if err != nil || !stopped || len(p.posts()) != 1 {
		t.Fatalf("resize with the protocol switched off: stopped=%v posts=%v err=%v", stopped, p.posts(), err)
	}
}

func TestPublicIPRebootProtocolSwitchedOffAttaches(t *testing.T) {
	c, p := newVMPanel(t, "RUNNING")
	p.broken["power-capabilities"] = [2]int{503, client.ProtocolUnavailableCode}
	out := pipCreate(t, c, pipCreatePlan(t, "true", ""))
	if out.Diagnostics.HasError() {
		t.Fatalf("public IP with reboot, protocol switched off: posts=%v diag=%v", p.posts(), out.Diagnostics)
	}
}

// switchedOffGatewayPanel has recoverable gateway and power operations switched off (366872) and
// takes the plain gateway write.
type switchedOffGatewayPanel struct {
	mu                         sync.Mutex
	gateway                    *string
	dryRuns, writes, protocols int
}

func (p *switchedOffGatewayPanel) serve(w http.ResponseWriter, q *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")
	ok := func(v any) { _ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": v}) }
	switch {
	case strings.HasSuffix(q.URL.Path, "/capabilities"):
		w.WriteHeader(http.StatusServiceUnavailable)
		_, _ = w.Write([]byte(`{"success":false,"data":null,"errors":[{"code":366872,"message":"Durable power children are disabled until all services are upgraded"}]}`))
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
