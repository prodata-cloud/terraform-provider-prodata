package client

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"strconv"
	"strings"
	"sync"
)

// VisibilityKind is the kind of object whose visibility to projects is managed: its path segment.
type VisibilityKind string

const (
	VisibilityLocalNetworks  VisibilityKind = "local-networks"
	VisibilitySecurityGroups VisibilityKind = "security-groups"
	VisibilityCustomImages   VisibilityKind = "custom-images"
	VisibilityVmTemplates    VisibilityKind = "vm-user-templates"
)

// Visibility is which projects see an object: its owner project, the "all projects" mode and the
// projects that the user of the API key is a member of.
type Visibility struct {
	ProjectID   int64               `json:"projectId"`
	ProjectTag  string              `json:"projectTag"`
	AllProjects bool                `json:"allProjects"`
	Projects    []VisibilityProject `json:"projects"`
}

type VisibilityProject struct {
	ID          int64  `json:"id"`
	ProjectName string `json:"projectName"`
	ProjectTag  string `json:"projectTag"`
	IsVisible   bool   `json:"isVisible"`
}

// VisibilityRequest replaces the whole visibility of an object. ProjectTags is sent only for a list
// of projects, which has to name the owner project.
type VisibilityRequest struct {
	AllProjects bool     `json:"allProjects"`
	ProjectTags []string `json:"projectTags,omitempty"`
}

func visibilityPath(kind VisibilityKind, id int64) string {
	return fmt.Sprintf("/api/v2/%s/%d/visibility", kind, id)
}

func (c *Client) GetVisibility(ctx context.Context, kind VisibilityKind, id int64, opts *RequestOpts) (*Visibility, error) {
	var result Visibility
	if err := c.Do(ctx, http.MethodGet, visibilityPath(kind, id), nil, &result, opts); err != nil {
		return nil, err
	}
	return &result, nil
}

func (c *Client) ReplaceVisibility(ctx context.Context, kind VisibilityKind, id int64, body VisibilityRequest, opts *RequestOpts) (*Visibility, error) {
	var result Visibility
	if err := c.Do(ctx, http.MethodPut, visibilityPath(kind, id), body, &result, opts); err != nil {
		return nil, err
	}
	return &result, nil
}

type visibilityObject struct {
	kind VisibilityKind
	id   int64
}

type visibilityState struct {
	changing sync.Mutex
	set      bool // guarded by changing
}

func (c *Client) visibilityState(kind VisibilityKind, id int64) *visibilityState {
	c.visibilityMu.Lock()
	defer c.visibilityMu.Unlock()
	object := visibilityObject{kind, id}
	if c.visibility == nil {
		c.visibility = map[visibilityObject]*visibilityState{}
	}
	if c.visibility[object] == nil {
		c.visibility[object] = &visibilityState{}
	}
	return c.visibility[object]
}

// LockVisibility waits until no one else holds the visibility of the object, and holds it until
// unlock is called.
func (c *Client) LockVisibility(kind VisibilityKind, id int64) (unlock func()) {
	state := c.visibilityState(kind, id)
	state.changing.Lock()
	return state.changing.Unlock
}

// MarkVisibilitySet remembers that the visibility of the object was set through this client. The
// provider makes a client for each run of Terraform, so this lasts for one plan or apply. Call it
// while holding the object.
func (c *Client) MarkVisibilitySet(kind VisibilityKind, id int64) {
	c.visibilityState(kind, id).set = true
}

// VisibilitySet says whether MarkVisibilitySet was called for the object. Call it while holding the
// object.
func (c *Client) VisibilitySet(kind VisibilityKind, id int64) bool {
	return c.visibilityState(kind, id).set
}

// IsVisibilityNotFound reports that the object does not exist.
func IsVisibilityNotFound(err error) bool {
	return IsAPIError(err, 703)
}

// IsVisibilityUnsupported reports a panel without the visibility endpoints: it answers 404 or 405 for
// an unknown route, which must not be taken for an object that is gone.
func IsVisibilityUnsupported(err error) bool {
	var apiErr *APIError
	return errors.As(err, &apiErr) && !apiErr.HasCode(703) &&
		(apiErr.StatusCode == http.StatusNotFound || apiErr.StatusCode == http.StatusMethodNotAllowed)
}

// ProjectNumber is the number after the last hyphen of a project tag. It identifies the project; the
// rest of the tag changes when the project is renamed.
func ProjectNumber(tag string) (int64, bool) {
	number, err := strconv.ParseInt(strings.TrimSpace(tag[strings.LastIndex(tag, "-")+1:]), 10, 64)
	return number, err == nil
}
