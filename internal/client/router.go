package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// Router statuses as the panel reports them.
const (
	RouterStatusNew      = "STATUS_NEW"
	RouterStatusRunning  = "STATUS_RUNNING"
	RouterStatusError    = "STATUS_ERROR"
	RouterStatusDeleting = "STATUS_DELETING"
	RouterStatusDeleted  = "STATUS_DELETED"
)

// RouterNetwork is one network attached to a router and the address the router holds on it.
type RouterNetwork struct {
	UserNetID        int64  `json:"userNetId"`
	Name             string `json:"name"`
	CIDR             string `json:"cidr"`
	Gateway          string `json:"gateway"`
	RouterIP         string `json:"routerIp"`
	IsSubnetGateway  bool   `json:"isSubnetGateway"`
	OutboundInternet bool   `json:"outboundInternet"`
}

// Router is a ProData router: a managed VM that routes between local networks and, with a public
// IP, gives them outbound internet.
type Router struct {
	ID         int64           `json:"id"`
	Name       string          `json:"name"`
	GUID       string          `json:"guid"`
	Region     string          `json:"region"`
	ProjectTag string          `json:"projectTag"`
	Status     string          `json:"status"`
	PublicIP   string          `json:"publicIp"`
	PublicIPID *int64          `json:"publicIpId"`
	Networks   []RouterNetwork `json:"networks"`
	// ServiceIPState is the router's service address that Kubernetes clusters of its networks
	// need: NONE, PENDING or READY (newer panels only; empty on older ones).
	ServiceIPState  string `json:"serviceIpState"`
	ServiceIPReason string `json:"serviceIpReason"`
}

// RouterNetworkSpec names a network to attach and, optionally, the address the router takes on it.
// Without IP the router takes the network's own gateway address.
type RouterNetworkSpec struct {
	NetworkID int64  `json:"networkId"`
	IP        string `json:"ip,omitempty"`
}

type CreateRouterRequest struct {
	Region     string              `json:"region,omitempty"`
	ProjectTag string              `json:"projectTag,omitempty"`
	Name       string              `json:"name"`
	Networks   []RouterNetworkSpec `json:"networks"`
	PublicIPID *int64              `json:"publicIpId,omitempty"`
}

// UpdateRouterRequest changes a router by deltas. Empty fields leave that part alone. AddNetworks
// attaches networks, or re-addresses one the router already holds; RemoveNetworks detaches.
type UpdateRouterRequest struct {
	Region         string              `json:"region,omitempty"`
	ProjectTag     string              `json:"projectTag,omitempty"`
	Name           string              `json:"name,omitempty"`
	RemoveNetworks []int64             `json:"removeNetworkIds,omitempty"`
	AddNetworks    []RouterNetworkSpec `json:"addNetworks,omitempty"`
	PublicIPID     *int64              `json:"publicIpId,omitempty"`
	RemovePublicIP *bool               `json:"removePublicIp,omitempty"`
}

func routerPath(suffix string, opts *RequestOpts) string {
	path := "/api/v2/routers" + suffix
	if opts != nil && opts.ProjectTag != "" {
		path += "?" + url.Values{"projectTag": {opts.ProjectTag}}.Encode()
	}
	return path
}

func (c *Client) CreateRouter(ctx context.Context, req CreateRouterRequest, opts *RequestOpts) (*Router, error) {
	var out Router
	if err := c.Do(ctx, http.MethodPost, routerPath("", opts), req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) GetRouter(ctx context.Context, id int64, opts *RequestOpts) (*Router, error) {
	var out Router
	if err := c.Do(ctx, http.MethodGet, routerPath(fmt.Sprintf("/%d", id), opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

func (c *Client) ListRouters(ctx context.Context, opts *RequestOpts) ([]Router, error) {
	var out []Router
	if err := c.Do(ctx, http.MethodGet, routerPath("", opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

func (c *Client) UpdateRouter(ctx context.Context, id int64, req UpdateRouterRequest, opts *RequestOpts) (*Router, error) {
	var out Router
	if err := c.Do(ctx, http.MethodPatch, routerPath(fmt.Sprintf("/%d", id), opts), req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// SetRouterOutboundInternet switches outbound internet for one network of a router. The panel
// refuses it (939) without a public IP on the router and (940) where the router does not hold the
// network's gateway address.
func (c *Client) SetRouterOutboundInternet(ctx context.Context, id, networkID int64, on bool, opts *RequestOpts) (*Router, error) {
	var out Router
	body := map[string]bool{"outboundInternet": on}
	if err := c.Do(ctx, http.MethodPatch, routerPath(fmt.Sprintf("/%d/networks/%d", id, networkID), opts), body, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteRouter deletes a router; the router is gone from the API at once and its VM is torn down
// in the background. deletePublicIP deletes its public IP too instead of returning it to the pool.
func (c *Client) DeleteRouter(ctx context.Context, id int64, deletePublicIP bool, opts *RequestOpts) error {
	params := url.Values{}
	if opts != nil && opts.ProjectTag != "" {
		params.Set("projectTag", opts.ProjectTag)
	}
	if deletePublicIP {
		params.Set("deletePublicIp", "true")
	}
	path := fmt.Sprintf("/api/v2/routers/%d", id)
	if len(params) > 0 {
		path += "?" + params.Encode()
	}
	return c.Do(ctx, http.MethodDelete, path, nil, nil, opts)
}
