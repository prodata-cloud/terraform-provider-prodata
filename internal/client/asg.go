package client

import (
	"context"
	"fmt"
	"net/http"
	"net/url"
)

// AsgNotFoundCode is the panel's answer for an auto scaling group that does not exist, is deleted,
// or belongs to another project.
const AsgNotFoundCode = 789

// Auto scaling group statuses.
const (
	AsgStatusDraft        = "DRAFT"
	AsgStatusActive       = "ACTIVE"
	AsgStatusDeleting     = "DELETING"
	AsgStatusConfigError  = "CONFIG_ERROR"
	AsgStatusRolling      = "ROLLING_UPDATE"
	AsgStatusPaused       = "PAUSED"
	AsgStatusStopped      = "STOPPED"
	AsgStatusScaledToZero = "SCALED_TO_ZERO"
)

// AsgMemberTemplate is the machine every member of a group is cloned as. A read never returns
// UserData (the panel withholds it); HasUserData on the group says whether there is one.
type AsgMemberTemplate struct {
	CPUCores        int64   `json:"cpuCores"`
	RAM             int64   `json:"ram"`
	DiskSize        int64   `json:"diskSize"`
	DiskType        string  `json:"diskType"`
	SSHPublicKey    *string `json:"sshPublicKey,omitempty"`
	UserData        *string `json:"userData,omitempty"`
	DNS             *string `json:"dns,omitempty"`
	Description     *string `json:"description,omitempty"`
	SecurityGroupID *int64  `json:"securityGroupId,omitempty"`
	ExtraDiskSize   *int64  `json:"extraDiskSize,omitempty"`
}

// AsgScalingPolicy is a group's CPU target-tracking policy.
type AsgScalingPolicy struct {
	TargetPercent   int64  `json:"targetPercent"`
	CooldownSeconds *int64 `json:"cooldownSeconds,omitempty"`
	WarmupSeconds   *int64 `json:"warmupSeconds,omitempty"`
	Enabled         *bool  `json:"enabled,omitempty"`
}

// AutoScalingGroup is a group as the panel reports it.
type AutoScalingGroup struct {
	ID                int64              `json:"id"`
	Name              string             `json:"name"`
	Description       *string            `json:"description"`
	Status            string             `json:"status"`
	Region            string             `json:"region"`
	LocalNetworkID    int64              `json:"localNetworkId"`
	ImageID           int64              `json:"imageId"`
	MinSize           int64              `json:"minSize"`
	MaxSize           int64              `json:"maxSize"`
	DesiredSize       int64              `json:"desiredSize"`
	CurrentSize       int64              `json:"currentSize"`
	MemberTemplate    *AsgMemberTemplate `json:"memberTemplate"`
	HasUserData       bool               `json:"hasUserData"`
	TemplateVersion   *int64             `json:"templateVersion"`
	ConfigErrorReason *string            `json:"configErrorReason"`
	DateCreated       *string            `json:"dateCreated"`
}

// CreateAsgRequest is the body of a group's create.
type CreateAsgRequest struct {
	Name           string            `json:"name"`
	Description    *string           `json:"description,omitempty"`
	ImageID        int64             `json:"imageId"`
	LocalNetworkID int64             `json:"localNetworkId"`
	MinSize        int64             `json:"minSize"`
	MaxSize        int64             `json:"maxSize"`
	DesiredSize    *int64            `json:"desiredSize,omitempty"`
	MemberTemplate AsgMemberTemplate `json:"memberTemplate"`
	Start          bool              `json:"start"`
	ScalingPolicy  *AsgScalingPolicy `json:"scalingPolicy,omitempty"`
}

// UpdateAsgRequest is a PATCH of a group: a nil field is left as it is. A member template replaces
// the stored one, except that a nil UserData keeps the stored script and an empty one removes it.
type UpdateAsgRequest struct {
	Name           *string            `json:"name,omitempty"`
	Description    *string            `json:"description,omitempty"`
	MinSize        *int64             `json:"minSize,omitempty"`
	MaxSize        *int64             `json:"maxSize,omitempty"`
	DesiredSize    *int64             `json:"desiredSize,omitempty"`
	MemberTemplate *AsgMemberTemplate `json:"memberTemplate,omitempty"`
}

func asgPath(suffix string, opts *RequestOpts) string {
	path := "/api/v2/auto-scaling-groups" + suffix
	if opts != nil && opts.ProjectTag != "" {
		// The panel authorises the project of ?projectTag= and never the body's (AsgController).
		path += "?" + url.Values{"projectTag": {opts.ProjectTag}}.Encode()
	}
	return path
}

// CreateAutoScalingGroup creates a group in the region and project of its network.
func (c *Client) CreateAutoScalingGroup(ctx context.Context, req CreateAsgRequest, opts *RequestOpts) (*AutoScalingGroup, error) {
	var out AutoScalingGroup
	if err := c.Do(ctx, http.MethodPost, asgPath("", opts), req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// GetAutoScalingGroup reads a group; a missing one is AsgNotFoundCode.
func (c *Client) GetAutoScalingGroup(ctx context.Context, id int64, opts *RequestOpts) (*AutoScalingGroup, error) {
	var out AutoScalingGroup
	if err := c.Do(ctx, http.MethodGet, asgPath(fmt.Sprintf("/%d", id), opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// ListAutoScalingGroups lists the groups of the project.
func (c *Client) ListAutoScalingGroups(ctx context.Context, opts *RequestOpts) ([]AutoScalingGroup, error) {
	var out []AutoScalingGroup
	if err := c.Do(ctx, http.MethodGet, asgPath("", opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

// UpdateAutoScalingGroup patches a group.
func (c *Client) UpdateAutoScalingGroup(ctx context.Context, id int64, req UpdateAsgRequest, opts *RequestOpts) (*AutoScalingGroup, error) {
	var out AutoScalingGroup
	if err := c.Do(ctx, http.MethodPatch, asgPath(fmt.Sprintf("/%d", id), opts), req, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteAutoScalingGroup starts a group's deletion: it drains its members, then disappears.
func (c *Client) DeleteAutoScalingGroup(ctx context.Context, id int64, opts *RequestOpts) error {
	return c.Do(ctx, http.MethodDelete, asgPath(fmt.Sprintf("/%d", id), opts), nil, nil, opts)
}

// GetAsgScalingPolicy reads a group's policy; nil when it has none.
func (c *Client) GetAsgScalingPolicy(ctx context.Context, id int64, opts *RequestOpts) (*AsgScalingPolicy, error) {
	var out *AsgScalingPolicy
	if err := c.Do(ctx, http.MethodGet, asgPath(fmt.Sprintf("/%d/scaling-policy", id), opts), nil, &out, opts); err != nil {
		return nil, err
	}
	return out, nil
}

// SetAsgScalingPolicy creates or replaces a group's policy.
func (c *Client) SetAsgScalingPolicy(ctx context.Context, id int64, p AsgScalingPolicy, opts *RequestOpts) (*AsgScalingPolicy, error) {
	var out AsgScalingPolicy
	if err := c.Do(ctx, http.MethodPut, asgPath(fmt.Sprintf("/%d/scaling-policy", id), opts), p, &out, opts); err != nil {
		return nil, err
	}
	return &out, nil
}

// DeleteAsgScalingPolicy removes a group's policy.
func (c *Client) DeleteAsgScalingPolicy(ctx context.Context, id int64, opts *RequestOpts) error {
	return c.Do(ctx, http.MethodDelete, asgPath(fmt.Sprintf("/%d/scaling-policy", id), opts), nil, nil, opts)
}
