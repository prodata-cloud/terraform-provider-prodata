package provider

import (
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-testing/helper/resource"
	"github.com/hashicorp/terraform-plugin-testing/plancheck"
	"github.com/hashicorp/terraform-plugin-testing/terraform"
)

// The Terraform tests of shared local networks run the real CLI against lnPanel, on the loopback,
// without TF_ACC.

// lnNetwork is a network of one project of the company, which the project may show to others.
type lnNetwork struct {
	id                  int64
	name, cidr, gateway string
	owner               string
	shownTo             []string
}

// lnPanel answers the local network calls of the panel for one company in one region.
type lnPanel struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	networks []lnNetwork
	requests []string
}

func newLNPanel(t *testing.T, networks ...lnNetwork) *lnPanel {
	t.Helper()
	p := &lnPanel{t: t, networks: networks}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

// lnConfig is the provider block for the panel, with the project beta-102, and the blocks.
func lnConfig(p *lnPanel, blocks ...string) string {
	return fmt.Sprintf(`
provider "prodata" {
  api_base_url   = %q
  api_key_id     = "fake-key"
  api_secret_key = "fake-secret"
  region         = "TEST"
  project_tag    = "beta-102"
}
`, p.url) + strings.Join(blocks, "\n")
}

func lnNetworkHCL(label, name, cidr, gateway string) string {
	return fmt.Sprintf("resource \"prodata_local_network\" %q {\n  name    = %q\n  cidr    = %q\n  gateway = %q\n}\n",
		label, name, cidr, gateway)
}

// lnProjectID is the number at the end of a project tag.
func lnProjectID(tag string) int64 {
	id, _ := strconv.ParseInt(tag[strings.LastIndex(tag, "-")+1:], 10, 64)
	return id
}

func lnData(n lnNetwork) map[string]any {
	return map[string]any{"id": n.id, "name": n.name, "cidr": n.cidr, "gateway": n.gateway, "linked": false,
		"projectId": lnProjectID(n.owner), "projectTag": n.owner}
}

// list is the networks of the project and those shown to it: its own ones first, each part by id. Lock held.
func (p *lnPanel) list(project string) []map[string]any {
	visible := slices.DeleteFunc(slices.Clone(p.networks), func(n lnNetwork) bool {
		return n.owner != project && !slices.Contains(n.shownTo, project)
	})
	slices.SortFunc(visible, func(a, b lnNetwork) int {
		if own := a.owner == project; own != (b.owner == project) {
			if own {
				return -1
			}
			return 1
		}
		return cmp.Compare(a.id, b.id)
	})
	out := []map[string]any{}
	for _, n := range visible {
		out = append(out, lnData(n))
	}
	return out
}

// sent is how many requests began with prefix, such as "DELETE local-networks/1".
func (p *lnPanel) sent(prefix string) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	n := 0
	for _, request := range p.requests {
		if strings.HasPrefix(request, prefix) {
			n++
		}
	}
	return n
}

func (p *lnPanel) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	path, ok := strings.CutPrefix(r.URL.Path, "/panel-main/api/v2/")
	p.requests = append(p.requests, r.Method+" "+path)
	if r.Header.Get("X-Region") != "TEST" {
		p.t.Errorf("request without the region: %s %s", r.Method, path)
	}
	project := r.Header.Get("X-Project-Tag")
	collection, rest, hasID := strings.Cut(path, "/")
	switch {
	case !ok || collection != "local-networks":
	case !hasID && r.Method == http.MethodGet:
		sgAnswerData(w, p.list(project))
		return
	case !hasID && r.Method == http.MethodPost:
		p.create(w, r)
		return
	case hasID:
		if id, err := strconv.ParseInt(rest, 10, 64); err == nil {
			p.serveNetwork(w, r, id, project)
			return
		}
	}
	p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	http.NotFound(w, r)
}

// create refuses a name that any network of the company has, whoever owns it. Lock held.
func (p *lnPanel) create(w http.ResponseWriter, r *http.Request) {
	var body struct{ Name string }
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		sgFail(w, http.StatusBadRequest, 400, "")
		return
	}
	if slices.ContainsFunc(p.networks, func(n lnNetwork) bool { return n.name == body.Name }) {
		sgFail(w, http.StatusBadRequest, 614, "")
		return
	}
	p.t.Errorf("unexpected create of a free name: %q", body.Name)
	sgFail(w, http.StatusBadRequest, 627, "")
}

// serveNetwork is GET and DELETE of a network, which only its owner project may ask: the others
// are told that there is no such network. Lock held.
func (p *lnPanel) serveNetwork(w http.ResponseWriter, r *http.Request, id int64, project string) {
	i := slices.IndexFunc(p.networks, func(n lnNetwork) bool { return n.id == id })
	if i < 0 || p.networks[i].owner != project {
		sgFail(w, http.StatusBadRequest, 703, "")
		return
	}
	switch r.Method {
	case http.MethodGet:
		sgAnswerData(w, lnData(p.networks[i]))
	case http.MethodDelete:
		p.networks = slices.Delete(p.networks, i, i+1)
		sgAnswerData(w, nil)
	default:
		p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// The data sources give a network shown to the project like an own one, and name the owner of each.
func TestLocalNetworkSharingLocalTerraformDataSources(t *testing.T) {
	t.Parallel()
	p := newLNPanel(t,
		lnNetwork{id: 1, name: "shared-net", cidr: "10.10.0.0/24", gateway: "10.10.0.1",
			owner: "alpha-101", shownTo: []string{"beta-102"}},
		lnNetwork{id: 5, name: "own-net", cidr: "10.20.0.0/24", gateway: "10.20.0.1", owner: "beta-102"})
	const all, one = "data.prodata_local_networks.all", "data.prodata_local_network.shared"
	sgTest(t, resource.TestCase{Steps: []resource.TestStep{{
		Config: lnConfig(p,
			"data \"prodata_local_networks\" \"all\" {}\n",
			"data \"prodata_local_network\" \"shared\" {\n  name = \"shared-net\"\n}\n"),
		Check: resource.ComposeAggregateTestCheckFunc(
			resource.TestCheckResourceAttr(all, "local_networks.#", "2"),
			resource.TestCheckTypeSetElemNestedAttrs(all, "local_networks.*",
				map[string]string{"id": "1", "name": "shared-net", "owner_project_tag": "alpha-101"}),
			resource.TestCheckTypeSetElemNestedAttrs(all, "local_networks.*",
				map[string]string{"id": "5", "name": "own-net", "owner_project_tag": "beta-102"}),
			resource.TestCheckResourceAttr(one, "id", "1"),
			resource.TestCheckResourceAttr(one, "cidr", "10.10.0.0/24"),
			resource.TestCheckResourceAttr(one, "gateway", "10.10.0.1"),
			resource.TestCheckResourceAttr(one, "owner_project_tag", "alpha-101"),
		),
	}}})
}

// A name that is taken is adopted only from the project of the resource: the shared network of
// another project stays out of the state and is not touched.
func TestLocalNetworkSharingLocalTerraformTakenName(t *testing.T) {
	t.Parallel()
	shared := lnNetwork{id: 1, name: "shared-net", cidr: "10.10.0.0/24", gateway: "10.10.0.1",
		owner: "alpha-101", shownTo: []string{"beta-102"}}
	own := lnNetwork{id: 5, name: "own-net", cidr: "10.20.0.0/24", gateway: "10.20.0.1", owner: "beta-102"}
	p := newLNPanel(t, shared, own)
	taken := lnConfig(p, lnNetworkHCL("test", shared.name, shared.cidr, shared.gateway))
	sgTest(t, resource.TestCase{
		CheckDestroy: func(_ *terraform.State) error {
			p.mu.Lock()
			defer p.mu.Unlock()
			if want := []lnNetwork{shared}; fmt.Sprint(p.networks) != fmt.Sprint(want) {
				return fmt.Errorf("networks of the panel = %v, want only the shared one, unchanged: %v", p.networks, want)
			}
			return nil
		},
		Steps: []resource.TestStep{
			{Config: taken, ExpectError: sgError(`A local network named "shared-net" already exists in project "alpha-101"`)},
			// The check reads the plan made without a refresh, from the state the refused apply left:
			// a refresh would drop a network of another project, which is not found by id.
			{Config: taken, PlanOnly: true, ExpectNonEmptyPlan: true, ConfigPlanChecks: resource.ConfigPlanChecks{
				PostApplyPreRefresh: sgActions(plancheck.ResourceActionCreate, "prodata_local_network.test"),
			}},
			{Config: lnConfig(p, lnNetworkHCL("test", own.name, own.cidr, own.gateway)),
				Check: resource.TestCheckResourceAttr("prodata_local_network.test", "id", "5")},
		},
	})
	for _, prefix := range []string{"PUT local-networks/1", "DELETE local-networks/1"} {
		if got := p.sent(prefix); got != 0 {
			t.Errorf("%s was sent %d times, want none", prefix, got)
		}
	}
}
