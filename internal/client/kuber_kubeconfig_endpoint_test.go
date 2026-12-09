package client

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
)

const kubeconfigEndpointPath = "/panel-main/api/kubernetes/getClusterKubeconfig/313"

// kubeconfigPanel answers GET /getClusterKubeconfig/313 with the replies in order (the last
// one repeats) and counts the calls; any other request fails the test.
// cannedReply is one HTTP answer of a fake panel.
type cannedReply struct {
	status int
	body   string
}

func kubeconfigPanel(t *testing.T, replies ...cannedReply) (*Client, func() int) {
	t.Helper()
	var mu sync.Mutex
	calls := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet || r.URL.Path != kubeconfigEndpointPath {
			t.Errorf("unexpected request %s %s", r.Method, r.URL.Path)
			http.NotFound(w, r)
			return
		}
		mu.Lock()
		reply := replies[min(calls, len(replies)-1)]
		calls++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(reply.status)
		_, _ = w.Write([]byte(reply.body))
	}))
	t.Cleanup(srv.Close)
	return newTestClient(t, srv), func() int { mu.Lock(); defer mu.Unlock(); return calls }
}

const (
	kubeconfigOK          = `{"error":0,"errMessage":null,"data":"a3ViZWNvbmZpZw=="}`
	kubeconfigNotFound    = `{"error":404,"errMessage":"Cluster not found","data":null}`
	kubeconfigNotReady    = `{"error":409,"errMessage":"Cluster credentials are not ready","data":null}`
	kubeconfigChanged     = `{"error":409,"errMessage":"Cluster changed while retrieving credentials; retry the request","data":null}`
	kubeconfigUnavailable = `{"error":503,"errMessage":"Cluster credentials are temporarily unavailable","data":null}`
	kubeconfigNoWrite     = `{"success":false,"data":null,"errors":[{"code":714,"message":"Not allowed"}]}`
	// What production before the endpoint answers: Spring's 404 for an unknown path,
	// rendered in the V2 envelope by the catch-all handler.
	kubeconfigNoEndpoint = `{"success":false,"data":null,"errors":[{"code":404,"message":"No static resource api/kubernetes/getClusterKubeconfig/313."}]}`
)

func TestGetClusterKubeconfig_Contract(t *testing.T) {
	tests := []struct {
		name   string
		status int
		body   string
		check  func(t *testing.T, secret string, err error)
	}{
		{"ready", 200, kubeconfigOK, func(t *testing.T, secret string, err error) {
			if err != nil || secret != "a3ViZWNvbmZpZw==" {
				t.Errorf("got %q, %v", secret, err)
			}
		}},
		{"cluster not found is a not-found", 404, kubeconfigNotFound, func(t *testing.T, _ string, err error) {
			if !IsKuberNotFound(err) || errors.Is(err, ErrKubeconfigEndpointMissing) {
				t.Errorf("want a kuber not-found, got %v", err)
			}
		}},
		{"older panel without the endpoint", 404, kubeconfigNoEndpoint, func(t *testing.T, _ string, err error) {
			if !errors.Is(err, ErrKubeconfigEndpointMissing) {
				t.Errorf("want ErrKubeconfigEndpointMissing, got %v", err)
			}
		}},
		{"not ready", 409, kubeconfigNotReady, func(t *testing.T, _ string, err error) {
			if !IsKubeconfigNotReady(err) || IsKubeconfigRetry(err) {
				t.Errorf("want not-ready, got %v", err)
			}
		}},
		{"temporarily unavailable is retryable", 503, kubeconfigUnavailable, func(t *testing.T, _ string, err error) {
			if !IsRetryableTransient(err) {
				t.Errorf("want a retryable 503, got %v", err)
			}
		}},
		{"no write access", 403, kubeconfigNoWrite, func(t *testing.T, _ string, err error) {
			if !IsAPIError(err, 714) {
				t.Errorf("want 714, got %v", err)
			}
		}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			c, _ := kubeconfigPanel(t, cannedReply{tt.status, tt.body})
			secret, err := c.GetClusterKubeconfig(context.Background(), 313, nil)
			tt.check(t, secret, err)
		})
	}
}

// A credentials reply that cannot be decoded must not carry its body in the error.
func TestGetClusterKubeconfig_ErrorsDropTheBody(t *testing.T) {
	c, _ := kubeconfigPanel(t, cannedReply{200, `{"error":0,"errMessage":null,"data":{"secret":"SECRET-MARKER"}}`})
	_, err := c.GetClusterKubeconfig(context.Background(), 313, nil)
	var apiErr *APIError
	if !errors.As(err, &apiErr) {
		t.Fatalf("want an APIError, got %v", err)
	}
	if strings.Contains(apiErr.RawBody, "SECRET-MARKER") || strings.Contains(err.Error(), "SECRET-MARKER") {
		t.Errorf("the reply body leaked into the error: %+v", apiErr)
	}
}

func TestClusterKubeconfig(t *testing.T) {
	t.Run("inline kubeconfig of an older panel is used without a request", func(t *testing.T) {
		c, calls := kubeconfigPanel(t, cannedReply{200, kubeconfigOK})
		got, err := c.ClusterKubeconfig(context.Background(), &Cluster{ID: 313, Status: ClusterStatusSuccess, Kubeconfig: "aW5saW5l"}, nil)
		if err != nil || got != "aW5saW5l" || calls() != 0 {
			t.Errorf("got %q, %v after %d calls", got, err, calls())
		}
	})
	for _, status := range []string{ClusterStatusNew, ClusterStatusDeleting, ClusterStatusDeleted} {
		t.Run("nothing is asked while "+status, func(t *testing.T) {
			c, calls := kubeconfigPanel(t, cannedReply{200, kubeconfigOK})
			got, err := c.ClusterKubeconfig(context.Background(), &Cluster{ID: 313, Status: status}, nil)
			if err != nil || got != "" || calls() != 0 {
				t.Errorf("got %q, %v after %d calls", got, err, calls())
			}
		})
	}
	t.Run("an older panel without the endpoint has none yet", func(t *testing.T) {
		c, _ := kubeconfigPanel(t, cannedReply{404, kubeconfigNoEndpoint})
		got, err := c.ClusterKubeconfig(context.Background(), &Cluster{ID: 313, Status: ClusterStatusSuccess}, nil)
		if err != nil || got != "" {
			t.Errorf("got %q, %v", got, err)
		}
	})
	t.Run("a cluster that changed under the read is asked once more", func(t *testing.T) {
		c, calls := kubeconfigPanel(t, cannedReply{409, kubeconfigChanged}, cannedReply{200, kubeconfigOK})
		got, err := c.ClusterKubeconfig(context.Background(), &Cluster{ID: 313, Status: ClusterStatusSuccess}, nil)
		if err != nil || got != "a3ViZWNvbmZpZw==" || calls() != 2 {
			t.Errorf("got %q, %v after %d calls", got, err, calls())
		}
	})
	t.Run("not ready is not retried here", func(t *testing.T) {
		c, calls := kubeconfigPanel(t, cannedReply{409, kubeconfigNotReady})
		_, err := c.ClusterKubeconfig(context.Background(), &Cluster{ID: 313, Status: ClusterStatusProcessing}, nil)
		if !IsKubeconfigNotReady(err) || calls() != 1 {
			t.Errorf("got %v after %d calls", err, calls())
		}
	})
}
