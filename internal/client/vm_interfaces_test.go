package client

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
)

// The main interface of a VM is the one in the VM's own network (local_network_id), whatever the
// panel calls primary: it marks an interface with a gateway as primary too.
func TestGetPrimaryInterfaceID(t *testing.T) {
	const want0 = 0 // no interface: nil without an error
	for _, tc := range []struct {
		name string
		nics string
		want int64
	}{
		{"an extra interface has the gateway and is marked primary", `[
			{"id":5,"networkId":999,"ip":"10.0.9.5","gateway":"10.0.9.1","primary":true},
			{"id":9,"networkId":411,"ip":"10.0.0.5","gateway":null,"primary":false}]`, 9},
		{"two in the VM's network: the one with its private address", `[
			{"id":3,"networkId":411,"ip":"10.0.0.9"},
			{"id":8,"networkId":411,"ip":"10.0.0.5"}]`, 8},
		{"two in the VM's network, neither with the address: the lowest id", `[
			{"id":8,"networkId":411,"ip":null},
			{"id":3,"networkId":411,"ip":"10.0.0.9"}]`, 3},
		{"two with the address: the lowest id of them", `[
			{"id":2,"networkId":411,"ip":"10.0.0.9"},
			{"id":8,"networkId":411,"ip":"10.0.0.5"},
			{"id":6,"networkId":411,"ip":"10.0.0.5"}]`, 6},
		{"the only one in the network, whatever its address", `[{"id":4,"networkId":411,"ip":"10.0.0.77"}]`, 4},
		{"none in the VM's network", `[{"id":5,"networkId":999,"ip":"10.0.0.5","primary":true},{"id":6,"networkId":null,"ip":"10.0.0.5"}]`, want0},
		{"no interfaces", `[]`, want0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, seen := recordingServer(t, `{"success":true,"data":`+tc.nics+`}`)
			c := newTestClient(t, server)

			got, err := c.GetPrimaryInterfaceID(context.Background(),
				&Vm{ID: 118, LocalNetworkID: 411, PrivateIP: "10.0.0.5"},
				&RequestOpts{Region: "UZ5", ProjectTag: "proj"})
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			switch {
			case tc.want == want0 && got != nil:
				t.Errorf("id = %d, want none", *got)
			case tc.want != want0 && (got == nil || *got != tc.want):
				t.Errorf("id = %v, want %d", deref(got), tc.want)
			}
			if len(*seen) != 1 || (*seen)[0].method != http.MethodGet ||
				(*seen)[0].path != "/panel-main/api/v2/vms/118/local-networks" || (*seen)[0].query != "projectTag=proj&region=UZ5" {
				t.Errorf("requests = %+v, want one scoped GET of the VM's local networks", *seen)
			}
		})
	}
}

func deref(id *int64) any {
	if id == nil {
		return "none"
	}
	return *id
}

// A failed read is an error, not "no interface"; a 404 without a panel code is told apart as a
// panel that does not have the call.
func TestGetPrimaryInterfaceID_Errors(t *testing.T) {
	for _, tc := range []struct {
		name         string
		status       int
		body         string
		routeMissing bool
	}{
		{"the panel fails", http.StatusInternalServerError, `{"success":false,"errors":[{"code":627,"message":"unavailable"}]}`, false},
		{"404 without a panel code", http.StatusNotFound, `<html>not found</html>`, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(tc.status)
				_, _ = w.Write([]byte(tc.body))
			}))
			t.Cleanup(server.Close)
			c := newTestClient(t, server)

			got, err := c.GetPrimaryInterfaceID(context.Background(), &Vm{ID: 118, LocalNetworkID: 411}, nil)
			if err == nil {
				t.Fatalf("want an error, got id %v", deref(got))
			}
			if got != nil {
				t.Errorf("id = %d next to an error", *got)
			}
			if IsRouteMissing(err) != tc.routeMissing {
				t.Errorf("IsRouteMissing(%v) = %v, want %v", err, !tc.routeMissing, tc.routeMissing)
			}
		})
	}
}

func TestVmDecodesPublicInterfaceID(t *testing.T) {
	for _, tc := range []struct {
		name string
		body string
		want int64 // 0 for nil
	}{
		{"a number", `{"id":7,"publicInterfaceId":501}`, 501},
		{"a number with no public address", `{"id":7,"publicIp":null,"publicIpId":null,"publicInterfaceId":502}`, 502},
		{"null", `{"id":7,"publicInterfaceId":null}`, 0},
		{"no key: an older panel", `{"id":7}`, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server, _ := recordingServer(t, `{"success":true,"data":`+tc.body+`}`)
			c := newTestClient(t, server)

			vm, err := c.GetVm(context.Background(), 7, nil)
			if err != nil {
				t.Fatalf("unexpected error: %v", err)
			}
			switch got := vm.PublicInterfaceID; {
			case tc.want == 0 && got != nil:
				t.Errorf("PublicInterfaceID = %d, want nil", *got)
			case tc.want != 0 && (got == nil || *got != tc.want):
				t.Errorf("PublicInterfaceID = %v, want %d", deref(got), tc.want)
			}
		})
	}
}
