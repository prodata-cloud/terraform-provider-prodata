package provider

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"

	"terraform-provider-prodata/internal/client"
)

// lbPanel is a panel for the Terraform tests of load balancers: balancers with their named VMs and
// the groups attached to them, auto scaling groups and node pools with their machines. It listens
// on the loopback only. A request it does not know fails the test.
//
// A load balancer is SUCCESS from the first read after its create or configure: the provider waits
// half a minute between two reads.
//
// Every field is read and written with the lock held: use do from a test.
type lbPanel struct {
	t   *testing.T
	url string
	mu  sync.Mutex

	balancers map[int64]*lbBalancer
	groups    map[int64]*lbASG   // auto scaling groups
	pools     map[int64][]string // node pool id -> the guids of its nodes
	last      int64
	lastASG   int64 // of the groups created through the API

	// oldPanel does not know an auto scaling group as a backend and reports no groups.
	oldPanel bool
	// noContract neither says that it replaces the backends nor does it when asked.
	noContract bool
	refusals   map[string][]sgRefusal // request line -> what the next such requests get instead

	requests []lbRequest // in order
}

type lbRequest struct {
	line string         // "METHOD path below /panel-main", with the query of a delete
	body map[string]any // nil for a request without one
}

type lbBalancer struct {
	name, description, protocol, source, status string
	public, deleted, proxy                      bool
	network                                     int64
	ports                                       []client.LbPortReq
	vms                                         []string // guids of the VMs named one by one
	asgs, pools                                 []int64  // the groups attached, in the order of attaching
}

type lbASG struct {
	project  string
	network  int64
	machines []string // guids
	created  client.CreateAsgRequest
}

const (
	lbNetwork      = int64(10)
	lbOtherNetwork = int64(20)

	lbClusterID = int64(313)

	lbForeignNetworkText = "This group runs on another network — its machines are not reachable from the load balancer."
)

func newLbPanel(t *testing.T) *lbPanel {
	t.Helper()
	p := &lbPanel{t: t, balancers: map[int64]*lbBalancer{}, groups: map[int64]*lbASG{}, pools: map[int64][]string{},
		refusals: map[string][]sgRefusal{}, last: 8, lastASG: 69}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *lbPanel) do(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

// addASG puts an auto scaling group of the project "chosen" on lbNetwork with the machines.
func (p *lbPanel) addASG(id int64, machines ...string) *lbASG {
	g := &lbASG{project: "chosen", network: lbNetwork, machines: machines}
	p.do(func() { p.groups[id] = g })
	return g
}

// addBalancer puts an external TCP load balancer that was made in the panel.
func (p *lbPanel) addBalancer(b *lbBalancer) {
	b.name, b.protocol, b.source, b.status = "web", "TCP", client.LbSourceFrontend, client.LbStatusSuccess
	b.public, b.network, b.ports = true, lbNetwork, []client.LbPortReq{{BalancerPort: 80, BackendPort: 8080}}
	p.do(func() {
		p.last++
		p.balancers[p.last] = b
	})
}

// deleteASG removes a group, which leaves the load balancers it was attached to. Lock held.
func (p *lbPanel) deleteASG(id int64) {
	delete(p.groups, id)
	for _, b := range p.balancers {
		b.asgs = slices.DeleteFunc(b.asgs, func(asg int64) bool { return asg == id })
	}
}

// balancer is the only load balancer that was not deleted. Lock held.
func (p *lbPanel) balancer() *lbBalancer {
	found := p.alive()
	if len(found) != 1 {
		p.t.Errorf("%d load balancers, want one", len(found))
		return &lbBalancer{}
	}
	return found[0]
}

// alive is the load balancers that were not deleted, by id. Lock held.
func (p *lbPanel) alive() []*lbBalancer {
	var found []*lbBalancer
	for _, id := range slices.Sorted(maps.Keys(p.balancers)) {
		if b := p.balancers[id]; !b.deleted {
			found = append(found, b)
		}
	}
	return found
}

// sent is the bodies of the requests whose line begins with prefix.
func (p *lbPanel) sent(prefix string) []map[string]any {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []map[string]any
	for _, request := range p.requests {
		if strings.HasPrefix(request.line, prefix) {
			out = append(out, request.body)
		}
	}
	return out
}

// changes is the lines of the requests that were not reads, in order.
func (p *lbPanel) changes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, request := range p.requests {
		if !strings.HasPrefix(request.line, "GET ") {
			out = append(out, request.line)
		}
	}
	return out
}

func (p *lbPanel) serve(w http.ResponseWriter, r *http.Request) {
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	path, ok := strings.CutPrefix(r.URL.Path, "/panel-main")
	if !ok {
		p.unknown(w, r)
		return
	}
	request := lbRequest{line: r.Method + " " + path}
	if strings.HasPrefix(path, "/api/loadbalancer/deleteLoadbalancer/") && r.URL.RawQuery != "" {
		request.line += "?" + r.URL.RawQuery
	}
	if r.Method == http.MethodPost && r.ContentLength > 0 {
		if err := json.NewDecoder(r.Body).Decode(&request.body); err != nil {
			p.t.Errorf("%s: %v", request.line, err)
		}
	}
	p.requests = append(p.requests, request)
	if r.Header.Get("X-Region") != "TEST" {
		p.t.Errorf("request without the region: %s", request.line)
	}
	if queued := p.refusals[request.line]; len(queued) > 0 {
		p.refusals[request.line] = queued[1:]
		sgFail(w, queued[0].status, queued[0].code, queued[0].message)
		return
	}
	p.route(w, r, path, request.body)
}

func (p *lbPanel) unknown(w http.ResponseWriter, r *http.Request) {
	p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	http.NotFound(w, r)
}

func (p *lbPanel) route(w http.ResponseWriter, r *http.Request, path string, body map[string]any) {
	action, id := lbAction(path)
	switch route := r.Method + " " + action; {
	case r.Method == http.MethodPost && path == "/api/loadbalancer/createLoadbalancer":
		p.create(w, r, body)
	case r.Method == http.MethodGet && path == "/api/loadbalancer/getLoadBalancer":
		asked, err := strconv.ParseInt(r.URL.Query().Get("loadBalancerId"), 10, 64)
		if err != nil || p.balancers[asked] == nil {
			sgFail(w, http.StatusNotFound, 736, "")
			return
		}
		p.answer(w, asked, p.balancers[asked].status)
	case route == "POST loadbalancer/configureLoadbalancer" && p.balancers[id] != nil:
		p.configure(w, r, id, body)
	case (route == "POST loadbalancer/deleteLoadbalancer" || route == "POST ccm/loadbalancer/deleteLoadbalancer") && p.balancers[id] != nil:
		p.balancers[id].deleted, p.balancers[id].status = true, client.LbStatusDeleted
		lbData(w, nil)
	case r.Method == http.MethodPost && path == "/api/ccm/loadbalancer/create":
		p.createForPool(w, body)
	case route == "GET kubernetes/getK8SNodePool" && p.pools[id] != nil:
		lbData(w, map[string]any{"id": id, "poolName": "workers", "clusterId": lbClusterID, "status": map[string]any{"name": "SUCCESS"}})
	case r.Method == http.MethodGet && path == "/api/kubernetes/getClusters":
		lbData(w, []any{map[string]any{"id": lbClusterID, "name": "cluster", "status": map[string]any{"name": "SUCCESS"}}})
	case strings.HasPrefix(path, "/api/v2/"):
		p.routeV2(w, r, strings.TrimPrefix(path, "/api/v2/"), body)
	default:
		p.unknown(w, r)
	}
}

// routeV2 answers what the auto scaling group resource asks for. A deleted group is gone at once.
func (p *lbPanel) routeV2(w http.ResponseWriter, r *http.Request, path string, body map[string]any) {
	if r.Method == http.MethodGet && path == fmt.Sprintf("local-networks/%d", lbNetwork) {
		sgAnswerData(w, map[string]any{"id": lbNetwork, "name": "backends", "projectTag": "chosen"})
		return
	}
	if r.Method == http.MethodPost && path == "auto-scaling-groups" {
		g := &lbASG{project: r.Header.Get("X-Project-Tag")}
		lbRemarshal(p.t, body, &g.created)
		g.network = g.created.LocalNetworkID
		p.lastASG++
		p.groups[p.lastASG] = g
		sgAnswerData(w, lbASGData(p.lastASG, g))
		return
	}
	rest, ok := strings.CutPrefix(path, "auto-scaling-groups/")
	name, sub, _ := strings.Cut(rest, "/")
	id, err := strconv.ParseInt(name, 10, 64)
	if !ok || err != nil {
		p.unknown(w, r)
		return
	}
	g := p.groups[id]
	switch {
	case g == nil || g.project != r.Header.Get("X-Project-Tag"):
		sgFail(w, http.StatusNotFound, client.AsgNotFoundCode, "")
	case r.Method == http.MethodGet && sub == "":
		sgAnswerData(w, lbASGData(id, g))
	case r.Method == http.MethodGet && sub == "scaling-policy":
		sgAnswerData(w, nil)
	case r.Method == http.MethodDelete && sub == "":
		p.deleteASG(id)
		sgAnswerData(w, nil)
	default:
		p.unknown(w, r)
	}
}

func lbASGData(id int64, g *lbASG) map[string]any {
	return map[string]any{
		"id": id, "name": g.created.Name, "status": client.AsgStatusActive, "localNetworkId": g.network,
		"imageId": g.created.ImageID, "minSize": g.created.MinSize, "maxSize": g.created.MaxSize,
		"desiredSize": g.created.MinSize, "currentSize": len(g.machines), "memberTemplate": g.created.MemberTemplate,
	}
}

// lbAction splits the path of a request about one object: "loadbalancer/configureLoadbalancer" and
// the number at the end of it.
func lbAction(path string) (string, int64) {
	rest, ok := strings.CutPrefix(path, "/api/")
	slash := strings.LastIndexByte(rest, '/')
	if !ok || slash < 0 {
		return "", 0
	}
	id, err := strconv.ParseInt(rest[slash+1:], 10, 64)
	if err != nil {
		return "", 0
	}
	return rest[:slash], id
}

// lbData is a success of the load balancer and Kubernetes routes.
func lbData(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"error": 0, "errMessage": nil, "data": data})
}

// named is what the entries of a create or configure name. It answers the refusal itself and
// returns false when an entry is refused.
func (p *lbPanel) named(w http.ResponseWriter, r *http.Request, request client.LoadBalancerRequest) (vms []string, asgs []int64, ok bool) {
	for _, backend := range request.Backends {
		switch {
		case backend.ASGID == 0 && backend.UserVmID != "":
			vms = append(vms, backend.UserVmID)
		case p.oldPanel:
			sgFail(w, http.StatusNotFound, 748, "Backend VM null not found.")
			return nil, nil, false
		case backend.ASGID != 0 && backend.UserVmID == "":
			g := p.groups[backend.ASGID]
			if g == nil || g.project != r.Header.Get("X-Project-Tag") {
				sgFail(w, http.StatusNotFound, 804, fmt.Sprintf("Auto Scaling Group %d not found.", backend.ASGID))
				return nil, nil, false
			}
			if g.network != request.UserNetID {
				sgFail(w, http.StatusConflict, 805, lbForeignNetworkText)
				return nil, nil, false
			}
			asgs = append(asgs, backend.ASGID)
		default:
			sgFail(w, http.StatusBadRequest, 803, "")
			return nil, nil, false
		}
	}
	return vms, asgs, true
}

func (p *lbPanel) create(w http.ResponseWriter, r *http.Request, body map[string]any) {
	request := lbDecode(p.t, body)
	vms, asgs, ok := p.named(w, r, request)
	if !ok {
		return
	}
	p.add(w, &lbBalancer{
		name: request.Name, description: request.Description, protocol: request.Protocol,
		source: client.LbSourceFrontend, public: request.IsPublic, network: request.UserNetID, ports: request.Ports,
		proxy: request.ProxyProtocol != nil && *request.ProxyProtocol, vms: vms, asgs: asgs,
	})
}

// createForPool creates the load balancer of a Kubernetes node pool.
func (p *lbPanel) createForPool(w http.ResponseWriter, body map[string]any) {
	var request client.CreateLoadBalancerCCMRequest
	lbRemarshal(p.t, body, &request)
	p.add(w, &lbBalancer{
		name: request.Name, description: "CCM: " + request.Name, protocol: request.Protocol,
		source: client.LbSourceCCM, public: request.IsPublic, network: lbNetwork, ports: request.Ports,
		pools: []int64{request.NodePoolID},
	})
}

func (p *lbPanel) add(w http.ResponseWriter, b *lbBalancer) {
	p.last++
	p.balancers[p.last] = b
	b.status = client.LbStatusSuccess
	p.answer(w, p.last, client.LbStatusNew)
}

func (p *lbPanel) configure(w http.ResponseWriter, r *http.Request, id int64, body map[string]any) {
	request := lbDecode(p.t, body)
	vms, asgs, ok := p.named(w, r, request)
	if !ok {
		return
	}
	b := p.balancers[id]
	b.name, b.description, b.ports = request.Name, request.Description, request.Ports
	if request.ProxyProtocol != nil {
		b.proxy = *request.ProxyProtocol
	}
	b.vms = vms
	if request.ReplaceBackendSelectors && !p.noContract {
		b.asgs, b.pools = asgs, nil
	} else {
		// The groups that the request does not name stay attached, and their members come back.
		for _, asg := range asgs {
			if !slices.Contains(b.asgs, asg) {
				b.asgs = append(b.asgs, asg)
			}
		}
	}
	b.status = client.LbStatusSuccess
	p.answer(w, id, client.LbStatusProcessing)
}

func lbDecode(t *testing.T, body map[string]any) client.LoadBalancerRequest {
	var request client.LoadBalancerRequest
	lbRemarshal(t, body, &request)
	return request
}

func lbRemarshal(t *testing.T, body map[string]any, request any) {
	raw, err := json.Marshal(body)
	if err == nil {
		err = json.Unmarshal(raw, request)
	}
	if err != nil {
		t.Errorf("load balancer body %v: %v", body, err)
	}
}

// backends is the guids of the machines of the load balancer, the named VMs first and each once,
// and which of them are there as members of an attached group. Lock held.
func (p *lbPanel) backends(b *lbBalancer) (guids []string, managed map[string]bool) {
	managed = map[string]bool{}
	var members []string
	for _, id := range b.asgs {
		if g := p.groups[id]; g != nil {
			members = append(members, g.machines...)
		}
	}
	for _, id := range b.pools {
		members = append(members, p.pools[id]...)
	}
	for _, guid := range members {
		managed[guid] = true
	}
	for _, guid := range append(slices.Clone(b.vms), members...) {
		if !slices.Contains(guids, guid) {
			guids = append(guids, guid)
		}
	}
	return guids, managed
}

// answer writes the load balancer. The names of the fields are written out: the client's struct
// would hide a wrong one in it.
func (p *lbPanel) answer(w http.ResponseWriter, id int64, status string) {
	b := p.balancers[id]
	guids, managed := p.backends(b)
	backends := []map[string]any{}
	for i, guid := range guids {
		row := map[string]any{"ip": fmt.Sprintf("192.168.%d.%d", b.network, 100+i),
			"status": map[string]any{"name": "SUCCESS"}, "userVM": map[string]any{"guid": guid}}
		if !p.oldPanel {
			row["managedByGroup"] = managed[guid]
		}
		backends = append(backends, row)
	}
	ports := []map[string]any{}
	for _, port := range b.ports {
		ports = append(ports, map[string]any{"srcPort": port.BalancerPort, "dstPort": port.BackendPort})
	}
	data := map[string]any{
		"id": id, "name": b.name, "description": b.description, "isPublic": b.public,
		"status": map[string]any{"name": status}, "userNet": b.network, "dateCreated": "2026-12-09T10:00:00",
		"localUserVip": fmt.Sprintf("192.168.%d.250", b.network), "protocol": b.protocol, "source": b.source,
		"backends": backends, "ports": ports, "proxyProtocol": b.proxy,
	}
	if b.public {
		data["provisioningPublicIp"] = "203.0.113.20"
	}
	if !p.oldPanel {
		groups := []map[string]any{}
		if b.source != client.LbSourceCCM {
			for _, asg := range b.asgs {
				groups = append(groups, map[string]any{"id": 100 + asg, "kind": "ASG", "asgId": asg, "nodePoolId": nil})
			}
			for _, pool := range b.pools {
				groups = append(groups, map[string]any{"id": 200 + pool, "kind": "NODE_POOL", "asgId": nil, "nodePoolId": pool})
			}
		}
		data["backendGroups"] = groups
		if !p.noContract {
			data["backendSelectorContract"] = "replace-v1"
		}
	}
	lbData(w, data)
}
