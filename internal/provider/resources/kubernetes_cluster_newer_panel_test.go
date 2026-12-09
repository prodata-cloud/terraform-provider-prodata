package resources

import (
	"context"
	"net/http"
	"strings"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Newer panels no longer put the kubeconfig or the SSH private key on getCluster: the
// kubeconfig comes from GET /getClusterKubeconfig (Kubernetes WRITE access), the private key
// only in the create response. These tests run the cluster resource against such a panel.

const credEndpoint = "GET /panel-main/api/kubernetes/getClusterKube" + "config/313"

func credCreatePlan(t *testing.T, flag string) tftypes.Value {
	t.Helper()
	return k8sRaw(t, map[string]tftypes.Value{
		"name": nirStr("tfc"), "kubernetes_version": nirStr("v1.31.4"),
		"high_availability": credBool(false), "network_id": nirNum(7),
		"pod_cidr": nirStr("10.244.0.0/16"), "master_flavor_id": nirNum(7),
		"ssh_access_enabled": credBool(false), "public_endpoint_enabled": credBool(false),
		"exclude_credentials_from_state": credFlag(flag),
	})
}

// A durable creation hands out no private key; the kubeconfig comes from the credentials endpoint.
func TestNewerPanel_CreateStoresTheKubeconfig(t *testing.T) {
	for _, flag := range []string{"null", "true"} {
		t.Run("flag "+flag, func(t *testing.T) {
			c, panel := newCredPanel(t)
			panel.makeNewer()
			_, sch := k8sObjType(t)
			plan := credCreatePlan(t, flag)
			req := resource.CreateRequest{Plan: tfsdk.Plan{Schema: sch, Raw: plan}}
			resp := resource.CreateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(plan.Type(), nil)}}
			(&K8sClusterResource{c: c}).Create(context.Background(), req, &resp)

			if len(resp.Diagnostics) != 0 {
				t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
			}
			m := credStateModel(t, resp.State)
			if m.KubeConfig.IsNull() != (flag == "true") || !m.PrivateKeyEncoded.IsNull() {
				t.Errorf("want kube_config stored unless excluded, and no private key: %v / %v", m.KubeConfig, m.PrivateKeyEncoded)
			}
			if flag != "true" && !containsString(panel.requestsSeen(), credEndpoint) {
				t.Errorf("the kubeconfig endpoint was never asked: %v", panel.requestsSeen())
			}
		})
	}
}

func TestNewerPanel_CreateWithoutWriteAccessWarns(t *testing.T) {
	c, panel := newCredPanel(t)
	panel.makeNewer()
	panel.refuseCredentials(http.StatusForbidden, `{"success":false,"data":null,"errors":[{"code":714,"message":"Not allowed"}]}`)
	_, sch := k8sObjType(t)
	plan := credCreatePlan(t, "null")
	req := resource.CreateRequest{Plan: tfsdk.Plan{Schema: sch, Raw: plan}}
	resp := resource.CreateResponse{State: tfsdk.State{Schema: sch, Raw: tftypes.NewValue(plan.Type(), nil)}}
	(&K8sClusterResource{c: c}).Create(context.Background(), req, &resp)

	if resp.Diagnostics.HasError() || len(resp.Diagnostics) != 1 {
		t.Fatalf("want exactly one warning, got %v", resp.Diagnostics)
	}
	if !strings.Contains(resp.Diagnostics[0].Detail(), "write access") {
		t.Errorf("the warning must say what is missing: %q", resp.Diagnostics[0].Detail())
	}
	m := credStateModel(t, resp.State)
	if !m.KubeConfig.IsNull() || !m.PrivateKeyEncoded.IsNull() {
		t.Errorf("want neither kube_config nor a private key: %v / %v", m.KubeConfig, m.PrivateKeyEncoded)
	}
}

func TestNewerPanel_ReadKeepsWhatThePanelNoLongerHandsOut(t *testing.T) {
	refusals := map[string]cannedReply{
		"handed out":          {http.StatusOK, ""},
		"not ready":           {http.StatusConflict, `{"error":409,"errMessage":"Cluster credentials are not ready","data":null}`},
		"temporarily missing": {http.StatusServiceUnavailable, `{"error":503,"errMessage":"Cluster credentials are temporarily unavailable","data":null}`},
		"no write access":     {http.StatusForbidden, `{"success":false,"data":null,"errors":[{"code":714,"message":"Not allowed"}]}`},
	}
	for name, reply := range refusals {
		t.Run(name, func(t *testing.T) {
			c, panel := newCredPanel(t)
			panel.makeNewer()
			if reply.body != "" {
				panel.refuseCredentials(reply.status, reply.body)
			}
			st, _ := credStateAndPlan(t, "null", "null", true)
			resp := resource.ReadResponse{State: st}
			(&K8sClusterResource{c: c}).Read(context.Background(), resource.ReadRequest{State: st}, &resp)

			if resp.Diagnostics.HasError() {
				t.Fatalf("a refused kubeconfig must not fail the refresh: %v", resp.Diagnostics)
			}
			assertCredentialsInState(t, resp.State, false)
		})
	}
}

func TestNewerPanel_ImportGetsTheKubeconfigButNoPrivateKey(t *testing.T) {
	c, panel := newCredPanel(t)
	panel.makeNewer()
	st, _ := credStateAndPlan(t, "null", "null", false)
	resp := resource.ReadResponse{State: st}
	(&K8sClusterResource{c: c}).Read(context.Background(), resource.ReadRequest{State: st}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	m := credStateModel(t, resp.State)
	if m.KubeConfig.IsNull() || !m.PrivateKeyEncoded.IsNull() {
		t.Errorf("want the kubeconfig and no private key: %v / %v", m.KubeConfig, m.PrivateKeyEncoded)
	}
}

func TestNewerPanel_ExcludedCredentialsAreNotDownloadedOnRead(t *testing.T) {
	c, panel := newCredPanel(t)
	panel.makeNewer()
	st, _ := credStateAndPlan(t, "true", "true", false)
	resp := resource.ReadResponse{State: st}
	(&K8sClusterResource{c: c}).Read(context.Background(), resource.ReadRequest{State: st}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	assertCredentialsInState(t, resp.State, true)
	if containsString(panel.requestsSeen(), credEndpoint) {
		t.Errorf("credentials kept out of state must not be downloaded: %v", panel.requestsSeen())
	}
}

func TestNewerPanel_UpgradeKeepsThePrivateKey(t *testing.T) {
	c, panel := newCredPanel(t)
	panel.makeNewer()
	st, plan := credStateAndPlan(t, "null", "null", true)
	plan = credPlanWithVersion(t, plan, "v1.32.1")
	resp := resource.UpdateResponse{State: st}
	(&K8sClusterResource{c: c}).Update(context.Background(),
		resource.UpdateRequest{State: st, Plan: plan}, &resp)

	if resp.Diagnostics.HasError() {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	assertCredentialsInState(t, resp.State, false)
}
