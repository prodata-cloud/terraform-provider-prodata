package ephemeralresources

import (
	"context"
	"net/http"
	"testing"
)

// A newer panel serves the credentials only from its dedicated endpoint, with its own refusals.
func TestK8sKubeconfig_OpenNewerPanel(t *testing.T) {
	handedOut := replyWith(http.StatusOK, `{"error":0,"errMessage":null,"data":"`+b64(certKubeconfig())+`"}`)

	t.Run("handed out", func(t *testing.T) {
		p := newFakePanelWithKubeconfig(t, replyWith(http.StatusOK, clusterReply(t, "SUCCESS", "")), handedOut)
		resp := p.open(context.Background(), t, clusterIDOnly())
		if resp.Diagnostics.HasError() {
			t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
		}
		if got := resultOf(t, resp); got.Host.ValueString() != fixtureHost || got.ClientKey.ValueString() != markerKey {
			t.Errorf("credentials not taken from the endpoint")
		}
		reqs := p.requests()
		if len(reqs) != 2 || reqs[1].Header.Get("X-Project-Tag") != "test-project" {
			t.Errorf("want getCluster then the endpoint, in the cluster's scope: %d requests", len(reqs))
		}
	})

	refusals := []struct {
		name, body, summary string
		status              int
	}{
		{"no write access", `{"success":false,"data":null,"errors":[{"code":714,"message":"Not allowed"}]}`,
			"Not allowed to download the kubeconfig", http.StatusForbidden},
		{"not ready", `{"error":409,"errMessage":"Cluster credentials are not ready","data":null}`,
			"Kubeconfig is not available", http.StatusConflict},
		{"cluster gone", `{"error":404,"errMessage":"Cluster not found","data":null}`,
			"Kubernetes cluster not found", http.StatusNotFound},
	}
	for _, tt := range refusals {
		t.Run(tt.name, func(t *testing.T) {
			p := newFakePanelWithKubeconfig(t, replyWith(http.StatusOK, clusterReply(t, "SUCCESS", "")),
				replyWith(tt.status, tt.body))
			resp := p.open(context.Background(), t, clusterIDOnly())
			assertFailedClosed(t, resp, tt.summary)
		})
	}
}
