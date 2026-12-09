package datasources

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/datasource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"

	"terraform-provider-prodata/internal/client"
)

// credDSNewerPanel is a panel that no longer puts the credentials on getCluster: the
// kubeconfig comes from GET /getClusterKubeconfig/313, answered with (status, body).
func credDSNewerPanel(t *testing.T, status int, body string) (*client.Client, *[]string) {
	t.Helper()
	var seen []string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		const base = "/panel-main/api/kubernetes"
		seen = append(seen, r.Method+" "+r.URL.Path)
		cluster := credDSClusterBody()
		delete(cluster, "clusterConfigSecret")
		delete(cluster, "privateKeyEncoded")
		w.Header().Set("Content-Type", "application/json")
		switch {
		case r.Method == http.MethodGet && r.URL.Path == base+"/getCluster/313":
			_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": cluster})
		case r.Method == http.MethodGet && r.URL.Path == base+"/getClusterKube"+"config/313":
			w.WriteHeader(status)
			_, _ = w.Write([]byte(body))
		default:
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(srv.Close)
	c, err := client.New(client.Config{APIBaseURL: srv.URL, APIKeyID: "k", APISecretKey: "s", Region: "TEST", ProjectTag: "proj"})
	if err != nil {
		t.Fatalf("client.New: %v", err)
	}
	return c, &seen
}

func TestClusterDataSource_NewerPanel(t *testing.T) {
	handedOut := `{"error":0,"errMessage":null,"data":"` + credDSB64(credDSKubeconfigYAML()) + `"}`
	tests := []struct {
		name, flag, body string
		status           int
		wantConfig       bool
		wantRequests     int
	}{
		{"handed out", "null", handedOut, http.StatusOK, true, 2},
		{"no write access", "null", `{"success":false,"data":null,"errors":[{"code":714,"message":"Not allowed"}]}`,
			http.StatusForbidden, false, 2},
		{"credentials kept out of state are not downloaded", "true", handedOut, http.StatusOK, false, 1},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, seen := credDSNewerPanel(t, tt.status, tt.body)
			cfg := credDSConfig(t, map[string]tftypes.Value{
				"id": tftypes.NewValue(tftypes.Number, 313), "exclude_credentials_from_state": credDSFlag(tt.flag),
			})
			resp := datasource.ReadResponse{State: tfsdk.State{Schema: cfg.Schema, Raw: tftypes.NewValue(cfg.Raw.Type(), nil)}}
			(&K8sClusterDataSource{c: c}).Read(context.Background(), datasource.ReadRequest{Config: cfg}, &resp)

			if resp.Diagnostics.HasError() {
				t.Fatalf("a refused kubeconfig must not fail the lookup: %v", resp.Diagnostics)
			}
			var got K8sClusterDataSourceModel
			if d := resp.State.Get(context.Background(), &got); d.HasError() {
				t.Fatalf("read state: %v", d)
			}
			if tt.wantConfig {
				if host, _ := got.KubeConfig.Attributes()["host"].(types.String); host.ValueString() != "https://k8s.example.com:6443" {
					t.Errorf("kube_config.host = %v", host)
				}
			} else if !got.KubeConfig.IsNull() {
				t.Errorf("kube_config must be null: %v", got.KubeConfig)
			}
			if !got.PrivateKeyEncoded.IsNull() {
				t.Errorf("a newer panel hands out no private key on lookup: %v", got.PrivateKeyEncoded)
			}
			if len(*seen) != tt.wantRequests {
				t.Errorf("requests = %v, want %d", *seen, tt.wantRequests)
			}
		})
	}
}
