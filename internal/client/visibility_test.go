package client

import (
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"testing"
	"time"
)

const visibilityAnswer = `{"success":true,"data":{"projectId":101,"projectTag":"alpha-101","allProjects":true,` +
	`"projects":[{"id":101,"projectName":"Alpha","projectTag":"alpha-101","isVisible":true},` +
	`{"id":102,"projectName":"Beta","projectTag":"beta-102","isVisible":false}]}}`

func TestVisibilityRequests(t *testing.T) {
	want := &Visibility{ProjectID: 101, ProjectTag: "alpha-101", AllProjects: true, Projects: []VisibilityProject{
		{ID: 101, ProjectName: "Alpha", ProjectTag: "alpha-101", IsVisible: true},
		{ID: 102, ProjectName: "Beta", ProjectTag: "beta-102"},
	}}
	var method, path, project, body string
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		sent, _ := io.ReadAll(r.Body)
		method, path, project, body = r.Method, r.URL.Path, r.Header.Get("X-Project-Tag"), string(sent)
		_, _ = w.Write([]byte(visibilityAnswer))
	}))
	t.Cleanup(server.Close)
	c := newTestClient(t, server)
	opts := &RequestOpts{ProjectTag: "alpha-101"}

	for kind, route := range map[VisibilityKind]string{
		VisibilityLocalNetworks:  "/panel-main/api/v2/local-networks/5/visibility",
		VisibilitySecurityGroups: "/panel-main/api/v2/security-groups/5/visibility",
		VisibilityCustomImages:   "/panel-main/api/v2/custom-images/5/visibility",
		VisibilityVmTemplates:    "/panel-main/api/v2/vm-user-templates/5/visibility",
	} {
		check := func(call string, got *Visibility, err error, wantMethod, wantBody string) {
			t.Helper()
			if err != nil {
				t.Fatalf("%s %s: %v", call, kind, err)
			}
			if method != wantMethod || path != route || project != "alpha-101" || body != wantBody {
				t.Errorf("%s %s sent %s %s for project %q with body %q, want %s %s for alpha-101 with body %q",
					call, kind, method, path, project, body, wantMethod, route, wantBody)
			}
			if !reflect.DeepEqual(got, want) {
				t.Errorf("%s %s = %+v, want %+v", call, kind, got, want)
			}
		}
		got, err := c.GetVisibility(context.Background(), kind, 5, opts)
		check("get", got, err, http.MethodGet, "")
		got, err = c.ReplaceVisibility(context.Background(), kind, 5,
			VisibilityRequest{ProjectTags: []string{"alpha-101", "beta-102"}}, opts)
		check("replace with a list", got, err, http.MethodPut, `{"allProjects":false,"projectTags":["alpha-101","beta-102"]}`)
		got, err = c.ReplaceVisibility(context.Background(), kind, 5, VisibilityRequest{AllProjects: true}, opts)
		check("replace with all projects", got, err, http.MethodPut, `{"allProjects":true}`)
	}
}

func TestVisibilityErrors(t *testing.T) {
	refusal := func(code string) string {
		return `{"success":false,"errors":[{"code":` + code + `,"message":"refused"}]}`
	}
	for _, tc := range []struct {
		name                  string
		status                int
		body                  string
		notFound, unsupported bool
	}{
		{"an unknown route", http.StatusNotFound, refusal("404"), false, true},
		{"a bare 404", http.StatusNotFound, "", false, true},
		{"a method that is not allowed", http.StatusMethodNotAllowed, refusal("405"), false, true},
		{"a missing object answered 404", http.StatusNotFound, refusal("703"), true, false},
		{"a missing object", http.StatusBadRequest, refusal("703"), true, false},
		{"an unhandled error of the panel", http.StatusInternalServerError, refusal("627"), false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			server := newTestServer(tc.status, tc.body)
			t.Cleanup(server.Close)
			_, err := newTestClient(t, server).GetVisibility(context.Background(), VisibilityLocalNetworks, 5, nil)
			if err == nil {
				t.Fatal("no error")
			}
			if got := IsVisibilityNotFound(err); got != tc.notFound {
				t.Errorf("IsVisibilityNotFound(%v) = %v, want %v", err, got, tc.notFound)
			}
			if got := IsVisibilityUnsupported(err); got != tc.unsupported {
				t.Errorf("IsVisibilityUnsupported(%v) = %v, want %v", err, got, tc.unsupported)
			}
		})
	}
}

func TestVisibilitySet(t *testing.T) {
	c := &Client{}
	c.MarkVisibilitySet(VisibilityLocalNetworks, 5)
	for _, tc := range []struct {
		name   string
		client *Client
		kind   VisibilityKind
		id     int64
		want   bool
	}{
		{"the object marked", c, VisibilityLocalNetworks, 5, true},
		{"another kind with that ID", c, VisibilitySecurityGroups, 5, false},
		{"another ID", c, VisibilityLocalNetworks, 6, false},
		{"a new client", &Client{}, VisibilityLocalNetworks, 5, false},
	} {
		if got := tc.client.VisibilitySet(tc.kind, tc.id); got != tc.want {
			t.Errorf("%s: VisibilitySet = %v, want %v", tc.name, got, tc.want)
		}
	}
}

func TestLockVisibility(t *testing.T) {
	c := &Client{}
	// taken is closed once the object has been held and let go.
	taken := func(kind VisibilityKind, id int64) <-chan struct{} {
		done := make(chan struct{})
		go func() {
			defer close(done)
			c.LockVisibility(kind, id)()
		}()
		return done
	}
	wait := func(what string, done <-chan struct{}) {
		t.Helper()
		select {
		case <-done:
		case <-time.After(10 * time.Second):
			t.Fatalf("%s was not taken", what)
		}
	}

	unlock := c.LockVisibility(VisibilityLocalNetworks, 5)
	wait("another kind with that ID", taken(VisibilitySecurityGroups, 5))
	wait("another ID", taken(VisibilityLocalNetworks, 6))
	second := taken(VisibilityLocalNetworks, 5)
	select {
	case <-second:
		t.Fatal("the object was taken while it was held")
	case <-time.After(50 * time.Millisecond):
	}
	unlock()
	wait("the object let go", second)
}
