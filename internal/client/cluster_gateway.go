package client

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"strings"
)

// Gateway types of a local network: a VM of the customer's, or a router (prodata_router).
const (
	GatewayTypeVM     = "VM"
	GatewayTypeRouter = "ROUTER"
)

// ClusterGatewaySelection picks the gateway a Kubernetes cluster's nodes route through, as the
// panel lists it in the network's gateway candidates. ExpectedAddress is a precondition: the
// panel refuses the order when the interface no longer holds that address.
type ClusterGatewaySelection struct {
	Type            string `json:"type"`
	ID              int64  `json:"id"`
	InterfaceID     int64  `json:"interfaceId"`
	ExpectedAddress string `json:"expectedAddress"`
}

// GatewayCandidate is one VM or router that can be a network's gateway. UnavailableReason
// (NOT_RUNNING, INTERFACE_UNCONFIRMED, ADDRESS_UNAVAILABLE) is empty for a usable one.
type GatewayCandidate struct {
	Type              string `json:"type"`
	ID                int64  `json:"id"`
	Name              string `json:"name"`
	Role              string `json:"role"`
	Status            string `json:"status"`
	InterfaceID       *int64 `json:"interfaceId"`
	Address           string `json:"address"`
	UnavailableReason string `json:"unavailableReason"`
}

// LocalNetworkConnectivity is whether a local network reaches the internet through a router.
type LocalNetworkConnectivity struct {
	RouterConnected   bool `json:"routerConnected"`
	RouterHasPublicIP bool `json:"routerHasPublicIp"`
	InternetEnabled   bool `json:"internetEnabled"`
}

// SelectedGateway is the gateway a cluster was ordered with.
type SelectedGateway struct {
	NetworkID   int64  `json:"networkId"`
	Type        string `json:"type"`
	ID          int64  `json:"id"`
	InterfaceID int64  `json:"interfaceId"`
	Address     string `json:"address"`
	Name        string `json:"name"`
}

// ClusterNetworkConfiguration is a cluster's network as ordered: its gateway, nil for a cluster
// ordered without one.
type ClusterNetworkConfiguration struct {
	NetworkID                      *int64                    `json:"networkId"`
	ClientNetworkGatewayAtCreation string                    `json:"clientNetworkGatewayAtCreation"`
	Connectivity                   *LocalNetworkConnectivity `json:"connectivity"`
	SelectedGatewayAtCreation      *SelectedGateway          `json:"selectedGatewayAtCreation"`
}

// ListGatewayCandidates lists the VMs or the routers (gatewayType) that can be the gateway of a
// local network.
func (c *Client) ListGatewayCandidates(ctx context.Context, networkID int64, gatewayType string, opts *RequestOpts) ([]GatewayCandidate, error) {
	path := withQuery(scopedPath(fmt.Sprintf("/api/v2/local-networks/%d/gateway-candidates", networkID), opts), "type", gatewayType)
	var out []GatewayCandidate
	if err := c.Do(ctx, http.MethodGet, path, nil, &out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

// GetLocalNetworkConnectivity reports whether a local network reaches the internet.
func (c *Client) GetLocalNetworkConnectivity(ctx context.Context, networkID int64, opts *RequestOpts) (*LocalNetworkConnectivity, error) {
	var out LocalNetworkConnectivity
	if err := c.Do(ctx, http.MethodGet, scopedPath(fmt.Sprintf("/api/v2/local-networks/%d/connectivity", networkID), opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// SelectedGatewayOrderable reports whether a cluster of kuberVersion can be ordered with a
// selected gateway in the scope of opts.
func (c *Client) SelectedGatewayOrderable(ctx context.Context, kuberVersion string, opts *RequestOpts) (bool, error) {
	path := withQuery(scopedPath("/api/v2/kubernetes/order-capabilities", opts), "kuberVersion", kuberVersion)
	var out struct {
		SelectedGatewayEnabled bool `json:"selectedGatewayEnabled"`
	}
	if err := c.Do(ctx, http.MethodGet, path, nil, &out, opts); err != nil {
		return false, err
	}
	return out.SelectedGatewayEnabled, nil
}

// GetClusterNetworkConfiguration reads the network a cluster was ordered with.
func (c *Client) GetClusterNetworkConfiguration(ctx context.Context, id int64, opts *RequestOpts) (*ClusterNetworkConfiguration, error) {
	var out ClusterNetworkConfiguration
	if err := c.Do(ctx, http.MethodGet, scopedPath(fmt.Sprintf("/api/v2/kubernetes/clusters/%d/network-configuration", id), opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// UpdateClusterVersionWithGateway upgrades a cluster and moves its nodes to the selected gateway.
func (c *Client) UpdateClusterVersionWithGateway(ctx context.Context, id int64, version string, gateway ClusterGatewaySelection, opts *RequestOpts) (*Cluster, error) {
	path := fmt.Sprintf("/updateClusterKuberVersion/%d?", id) + url.Values{"version": {version}}.Encode()
	body := struct {
		GatewaySelection ClusterGatewaySelection `json:"gatewaySelection"`
	}{gateway}
	dto, err := doKuberV1[*clusterDTO](ctx, c, http.MethodPost, path, body, opts)
	return singleCluster(dto, err, fmt.Sprintf("update cluster %d version", id))
}

// DeleteClusterReleasingIP deletes a cluster and releases its public IP, even one it was given
// reserved (reservedIpPoolId), which a delete without the parameter would leave reserved.
func (c *Client) DeleteClusterReleasingIP(ctx context.Context, id int64, opts *RequestOpts) error {
	_, err := doKuberV1[json.RawMessage](ctx, c, http.MethodPost, fmt.Sprintf("/deleteCluster/%d?keepPublicIp=false", id), nil, opts)
	return err
}

// DeleteClusterKeepingIP deletes a cluster and keeps its public IP reserved for a later cluster
// (reservedIpPoolId). Without the parameter (DeleteCluster) the panel leaves the reservation as
// it is; an explicit keepPublicIp=false would drop one made earlier.
func (c *Client) DeleteClusterKeepingIP(ctx context.Context, id int64, opts *RequestOpts) error {
	_, err := doKuberV1[json.RawMessage](ctx, c, http.MethodPost, fmt.Sprintf("/deleteCluster/%d?keepPublicIp=true", id), nil, opts)
	return err
}

// withQuery adds one query parameter to path.
func withQuery(path, key, value string) string {
	sep := "?"
	if strings.Contains(path, "?") {
		sep = "&"
	}
	return path + sep + url.Values{key: {value}}.Encode()
}
