package client

import (
	"strings"
	"testing"
)

func TestIsKuberFeatureDisabled(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want bool
	}{
		{"durable create gate", &APIError{StatusCode: 503, Codes: []int{503},
			Message: "Durable cluster creation requires the upgraded controller and services"}, true},
		{"pool lifecycle gate", &APIError{StatusCode: 503, Codes: []int{503},
			Message: "Durable pool lifecycle is disabled until the pinned controller and all services are upgraded"}, true},
		{"regional gate code", &APIError{StatusCode: 503, Codes: []int{366872}, Message: "temporarily unavailable"}, true},
		{"capacity 503", &APIError{StatusCode: 503, Codes: []int{744}, Message: "No compute capacity"}, false},
		{"preflight 503 may clear", &APIError{StatusCode: 503, Codes: []int{503},
			Message: "Cluster creation preflight is unavailable"}, false},
		{"not a 503", &APIError{StatusCode: 409, Message: "disabled until"}, false},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := IsKuberFeatureDisabled(tt.err); got != tt.want {
				t.Errorf("IsKuberFeatureDisabled = %v, want %v", got, tt.want)
			}
		})
	}
}

func TestKuberErrorDetail_NewerPanel(t *testing.T) {
	tests := []struct {
		name string
		err  *APIError
		want string
	}{
		{"network without a router", &APIError{StatusCode: 409, Codes: []int{932},
			Message: "The network has no router, connect one first"}, "Connect the network to a router"},
		{"router not ready", &APIError{StatusCode: 409, Codes: []int{1006}, Message: "not ready yet"}, "Wait a minute"},
		{"no write access", &APIError{StatusCode: 403, Codes: []int{714}, Message: "Not allowed"}, "Kubernetes write access"},
		{"switched off", &APIError{StatusCode: 503, Codes: []int{503},
			Message: "Durable cluster creation requires the upgraded controller and services"}, "switched off"},
		{"pool name reserved", &APIError{StatusCode: 409, Codes: []int{409},
			Message: "Pool name is already owned; import or resume its known creation UUID"}, "terraform import"},
		{"another mutation", &APIError{StatusCode: 409, Codes: []int{409},
			Message: "Another cluster mutation is active"}, "still running"},
		{"pool before convergence", &APIError{StatusCode: 409, Codes: []int{409},
			Message: "Cluster must converge before adding a pool"}, "still settling"},
		{"version step", &APIError{StatusCode: 409, Codes: []int{409},
			Message: "Kubernetes can only move to a newer patch or to the next minor version"}, "next minor version"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := KuberErrorDetail(tt.err); !strings.Contains(got, tt.want) {
				t.Errorf("KuberErrorDetail = %q, want it to contain %q", got, tt.want)
			}
		})
	}
}

func TestAPIError_VMCodeHints(t *testing.T) {
	for code, want := range map[int]string{999: "restart it", 1000: "more than one network", 1001: "destroy again"} {
		err := &APIError{StatusCode: 409, Codes: []int{code}, Message: "панель говорит нет"}
		if got := err.Error(); !strings.Contains(got, want) || !strings.Contains(got, "панель говорит нет") {
			t.Errorf("code %d: %q must keep the panel text and add %q", code, got, want)
		}
	}
	if got := (&APIError{StatusCode: 409, Codes: []int{614}, Message: "x"}).Error(); strings.Contains(got, ". ") {
		t.Errorf("no hint for other codes: %q", got)
	}
}
