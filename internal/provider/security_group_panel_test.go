package provider

import (
	"context"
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
	"time"

	"terraform-provider-prodata/internal/client"
)

// sgPanel is a panel for the Terraform tests of security groups: the groups with their owner and
// the projects they are shown to, the bindings of groups to interfaces, what the hypervisor has on
// each interface, and VMs with their local and public interfaces. It listens on the loopback only.
// A request it does not know fails the test.
//
// Every field is read and written with the lock held: use do from a test.
type sgPanel struct {
	t   *testing.T
	url string
	mu  sync.Mutex

	groups   map[int64]*sgGroup
	links    map[int64]int64                      // interface id -> group id
	applied  map[int64][]client.SecurityGroupRule // interface id -> the rules on the hypervisor
	refusing map[int64]bool                       // interfaces the hypervisor refuses to change
	vms      map[int64]*sgVM

	refusals         map[string]sgRefusal // "METHOD path below /api/v2" -> what it gets instead
	noSecurityRoutes bool                 // the security group routes answer a bare 404
	inUseText        string               // the text of a 610
	onCreateVM       func(*sgVM)          // runs when Terraform creates a VM
	onStartVM        func(*sgVM)          // runs when Terraform starts a VM, with the lock held
	refusingMove     map[int64]bool       // VMs whose move the hypervisor refuses, after the check passed
	held             map[string]sgHold    // request, as in requests -> what it waits for, see handleAfter
	reboot           string               // the outcome of the reboot for a new password of a running VM, "" for COMPLETED

	lastGroup, lastVM, lastInterface int64

	requests []string // "METHOD path below /api/v2", in order
}

type sgGroup struct {
	name, owner string
	shownTo     []string
	rules       []client.SecurityGroupRule
}

// visibleTo says whether the project owns the group or has been shown it.
func (g *sgGroup) visibleTo(project string) bool {
	return g.owner == project || slices.Contains(g.shownTo, project)
}

type sgVM struct {
	id                    int64
	project, name, status string
	networkID             int64
	privateIP             string
	publicIP              string
	publicIPID            int64
	publicInterface       int64 // 0 for a VM without a public interface
	nics                  []sgNIC
	imageID               int64
	password, sshKey      string // the last ones changed on the existing VM
}

type sgNIC struct {
	id, networkID int64
	ip, gateway   string
}

type sgRefusal struct {
	status, code int
	message      string
}

// sgHold keeps a request waiting until the panel has answered another one.
type sgHold struct {
	until    string
	answered <-chan struct{}
	release  func()
}

// sgHoldTimeout is how long a held request waits for the other one.
const sgHoldTimeout = 10 * time.Second

const (
	sgMainNetwork  = int64(10)
	sgOtherNetwork = int64(20)
	sgPublicIPID   = int64(42)
	sgPublicIP     = "203.0.113.10"
)

func newSGPanel(t *testing.T) *sgPanel {
	t.Helper()
	p := &sgPanel{
		t:      t,
		groups: map[int64]*sgGroup{}, links: map[int64]int64{}, applied: map[int64][]client.SecurityGroupRule{},
		refusing: map[int64]bool{}, vms: map[int64]*sgVM{}, refusals: map[string]sgRefusal{}, refusingMove: map[int64]bool{},
		held:      map[string]sgHold{},
		lastGroup: 6, lastVM: 6, lastInterface: 100,
	}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *sgPanel) do(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

// handleAfter makes the panel handle request only after it has answered until, counting the answers
// it gives from now on, a refusal among them. Both are written as in requests. Lock held.
func (p *sgPanel) handleAfter(request, until string) {
	answered := make(chan struct{})
	p.held[request] = sgHold{until: until, answered: answered, release: sync.OnceFunc(func() { close(answered) })}
}

// anyOrder lifts what handleAfter asked for. Lock held.
func (p *sgPanel) anyOrder() { clear(p.held) }

// waitTurn waits, without the lock, for what request is held until. A request that waits too long
// fails the test and is then handled as usual, so that Terraform can finish.
func (p *sgPanel) waitTurn(request string) {
	p.mu.Lock()
	hold, ok := p.held[request]
	p.mu.Unlock()
	if !ok {
		return
	}
	select {
	case <-hold.answered:
	case <-time.After(sgHoldTimeout):
		p.t.Errorf("%q waited %s for the answer to %q, which did not come", request, sgHoldTimeout, hold.until)
	}
}

// release lets go the requests held until this one. Lock held.
func (p *sgPanel) release(request string) {
	for _, hold := range p.held {
		if hold.until == request {
			hold.release()
		}
	}
}

// addGroup puts a group that exists before Terraform does. Lock held.
func (p *sgPanel) addGroup(id int64, name, owner string, rules ...client.SecurityGroupRule) *sgGroup {
	g := &sgGroup{name: name, owner: owner, rules: rules}
	p.groups[id] = g
	p.lastGroup = max(p.lastGroup, id)
	return g
}

// addVM puts a running VM with its main interface in sgMainNetwork. Lock held.
func (p *sgPanel) addVM(project string) *sgVM {
	p.lastVM++
	vm := &sgVM{id: p.lastVM, project: project, name: fmt.Sprintf("vm-%d", p.lastVM), status: "RUNNING",
		networkID: sgMainNetwork, privateIP: fmt.Sprintf("192.168.%d.%d", sgMainNetwork, p.lastVM), imageID: 1}
	p.vms[vm.id] = vm
	p.addNIC(vm, vm.networkID, vm.privateIP, "")
	return vm
}

// addNIC gives vm a local interface and returns its id. Lock held.
func (p *sgPanel) addNIC(vm *sgVM, networkID int64, ip, gateway string) int64 {
	p.lastInterface++
	vm.nics = append(vm.nics, sgNIC{id: p.lastInterface, networkID: networkID, ip: ip, gateway: gateway})
	return p.lastInterface
}

// attachPublicIP gives vm the public address and its interface. Lock held.
func (p *sgPanel) attachPublicIP(vm *sgVM, publicIPID int64) {
	p.lastInterface++
	vm.publicIPID, vm.publicIP, vm.publicInterface = publicIPID, sgPublicIP, p.lastInterface
}

// has says whether the VM has the interface, local or public. Lock held.
func (vm *sgVM) has(interfaceID int64) bool {
	return vm.publicInterface == interfaceID || slices.ContainsFunc(vm.nics, func(n sgNIC) bool { return n.id == interfaceID })
}

// mainInterface is the interface of the VM in its own network. Lock held.
func (vm *sgVM) mainInterface() int64 {
	for _, nic := range vm.nics {
		if nic.networkID == vm.networkID {
			return nic.id
		}
	}
	return 0
}

// link binds a group to an interface the way the panel's own page does: the hypervisor gets the
// rules too. Lock held.
func (p *sgPanel) link(groupID, interfaceID int64) {
	p.links[interfaceID] = groupID
	p.applied[interfaceID] = slices.Clone(p.groups[groupID].rules)
}

func (p *sgPanel) unlink(interfaceID int64) {
	delete(p.links, interfaceID)
	delete(p.applied, interfaceID)
}

// linksOf is the interfaces the group is bound to, in order. Lock held.
func (p *sgPanel) linksOf(groupID int64) []int64 {
	var out []int64
	for nic, group := range p.links {
		if group == groupID {
			out = append(out, nic)
		}
	}
	slices.Sort(out)
	return out
}

// groupNamed returns the id and the group of that name, or 0. Lock held.
func (p *sgPanel) groupNamed(name string) (int64, *sgGroup) {
	for id, g := range p.groups {
		if g.name == name {
			return id, g
		}
	}
	return 0, nil
}

// sent is how many requests began with prefix, such as "POST security-groups".
func (p *sgPanel) sent(prefix string) int {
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

// changes is the requests that were not reads, in order.
func (p *sgPanel) changes() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	var out []string
	for _, request := range p.requests {
		if !strings.HasPrefix(request, "GET ") {
			out = append(out, request)
		}
	}
	return out
}

func sgAnswerData(w http.ResponseWriter, data any) {
	_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
}

func sgFail(w http.ResponseWriter, status, code int, message string) {
	if message == "" {
		message = fmt.Sprintf("refused with %d", code)
	}
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": code, "message": message}}})
}

// The answers of the panel contract.
func sgEmptyGroup(w http.ResponseWriter)   { sgFail(w, http.StatusBadRequest, 609, "") }
func sgNameTaken(w http.ResponseWriter)    { sgFail(w, http.StatusBadRequest, 614, "") }
func sgOtherGroup(w http.ResponseWriter)   { sgFail(w, http.StatusBadRequest, 631, "") }
func sgHypervisor(w http.ResponseWriter)   { sgFail(w, http.StatusBadRequest, 632, "") }
func sgNotFound(w http.ResponseWriter)     { sgFail(w, http.StatusBadRequest, 703, "") }
func sgForbidden(w http.ResponseWriter)    { sgFail(w, http.StatusForbidden, 714, "") }
func sgVMNotFound(w http.ResponseWriter)   { sgFail(w, http.StatusNotFound, 601, "") }
func sgBadRequest(w http.ResponseWriter)   { sgFail(w, http.StatusBadRequest, 400, "") }
func (p *sgPanel) unknown(r *http.Request) { p.t.Errorf("unexpected request: %s %s", r.Method, r.URL) }

func (p *sgPanel) serve(w http.ResponseWriter, r *http.Request) {
	path, ok := strings.CutPrefix(r.URL.Path, "/panel-main/api/v2/")
	entry := r.Method + " " + path
	if r.URL.Query().Get("dryRun") == "true" {
		entry += "?dryRun=true"
	}
	p.waitTurn(entry)

	p.mu.Lock()
	defer p.mu.Unlock()
	defer p.release(entry)
	w.Header().Set("Content-Type", "application/json")

	if !ok {
		p.unknown(r)
		http.NotFound(w, r)
		return
	}
	p.requests = append(p.requests, entry)
	if r.Header.Get("X-Region") != "TEST" {
		p.t.Errorf("request without the region: %s %s", r.Method, path)
	}
	parts := strings.Split(path, "/")
	if parts[0] == "security-groups" && p.noSecurityRoutes {
		w.WriteHeader(http.StatusNotFound)
		return
	}
	if refusal, ok := p.refusals[r.Method+" "+path]; ok {
		sgFail(w, refusal.status, refusal.code, refusal.message)
		return
	}

	switch parts[0] {
	case "security-groups":
		p.serveGroups(w, r, parts[1:])
	case "vms":
		p.serveVMs(w, r, parts[1:])
	default:
		p.unknown(r)
		http.NotFound(w, r)
	}
}

func sgIDs(parts []string) ([]int64, bool) {
	ids := make([]int64, len(parts))
	for i, part := range parts {
		id, err := strconv.ParseInt(part, 10, 64)
		if err != nil {
			return nil, false
		}
		ids[i] = id
	}
	return ids, true
}

func (p *sgPanel) serveGroups(w http.ResponseWriter, r *http.Request, parts []string) {
	project := r.Header.Get("X-Project-Tag")
	switch {
	case len(parts) == 0 && r.Method == http.MethodGet:
		// The names of the fields are written out: the client's struct would hide a wrong one in it.
		visible := []map[string]any{}
		for _, id := range slices.Sorted(maps.Keys(p.groups)) {
			if g := p.groups[id]; g.visibleTo(project) {
				visible = append(visible, map[string]any{"id": id, "name": g.name, "rules": g.rules, "projectTag": g.owner})
			}
		}
		sgAnswerData(w, visible)

	case len(parts) == 0 && r.Method == http.MethodPost:
		var body client.SecurityGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			sgBadRequest(w)
			return
		}
		if id, _ := p.groupNamed(body.Name); id != 0 {
			sgNameTaken(w)
			return
		}
		p.lastGroup++
		p.groups[p.lastGroup] = &sgGroup{name: body.Name, owner: project, rules: body.Rules}
		sgAnswerData(w, p.groupData(p.lastGroup))

	case len(parts) == 1:
		ids, ok := sgIDs(parts)
		if !ok {
			p.unknown(r)
			http.NotFound(w, r)
			return
		}
		p.serveGroup(w, r, ids[0], project)

	case len(parts) == 4 && parts[1] == "attachments":
		ids, ok := sgIDs([]string{parts[0], parts[2], parts[3]})
		if !ok {
			p.unknown(r)
			http.NotFound(w, r)
			return
		}
		p.serveBinding(w, r, ids[0], ids[1], ids[2], project)

	default:
		p.unknown(r)
		http.NotFound(w, r)
	}
}

func (p *sgPanel) groupData(id int64) client.SecurityGroup {
	g := p.groups[id]
	return client.SecurityGroup{ID: id, Name: g.name, Rules: append([]client.SecurityGroupRule{}, g.rules...)}
}

// serveGroup is GET, PUT and DELETE of a group, which only its owner project may ask.
func (p *sgPanel) serveGroup(w http.ResponseWriter, r *http.Request, id int64, project string) {
	g := p.groups[id]
	if g == nil {
		sgNotFound(w)
		return
	}
	if g.owner != project {
		sgForbidden(w)
		return
	}
	switch r.Method {
	case http.MethodGet:
		sgAnswerData(w, p.groupData(id))
	case http.MethodPut:
		var body client.SecurityGroupRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			sgBadRequest(w)
			return
		}
		bound := p.linksOf(id)
		if len(bound) > 0 && len(body.Rules) == 0 {
			sgEmptyGroup(w)
			return
		}
		if other, _ := p.groupNamed(body.Name); other != 0 && other != id {
			sgNameTaken(w)
			return
		}
		// The rules go to every interface before they are stored: those that took them keep them.
		refused := false
		for _, nic := range bound {
			if p.refusing[nic] {
				refused = true
				continue
			}
			p.applied[nic] = slices.Clone(body.Rules)
		}
		if refused {
			sgHypervisor(w)
			return
		}
		g.name, g.rules = body.Name, body.Rules
		sgAnswerData(w, p.groupData(id))
	case http.MethodDelete:
		if len(p.linksOf(id)) > 0 {
			sgFail(w, http.StatusBadRequest, 610, p.inUseText)
			return
		}
		delete(p.groups, id)
		sgAnswerData(w, nil)
	default:
		p.unknown(r)
		http.NotFound(w, r)
	}
}

// serveBinding is GET, PUT and DELETE of the binding of a group to an interface.
func (p *sgPanel) serveBinding(w http.ResponseWriter, r *http.Request, groupID, vmID, interfaceID int64, project string) {
	g := p.groups[groupID]
	if g == nil {
		sgNotFound(w)
		return
	}
	vm := p.vms[vmID]
	found := vm != nil && vm.project == project && vm.has(interfaceID)
	current := p.links[interfaceID]
	// As the panel: the access to the group is checked before the VM and the interface are looked
	// for. A binding that is there gives it to a read and to a removal, not to an installation.
	if !g.visibleTo(project) && (r.Method == http.MethodPut || !found || current != groupID) {
		sgForbidden(w)
		return
	}
	if !found {
		sgNotFound(w)
		return
	}
	data := client.SecurityGroupAttachment{GroupID: groupID, VmID: vmID, InterfaceID: interfaceID}

	switch r.Method {
	case http.MethodGet:
		if current != groupID {
			sgNotFound(w)
			return
		}
		sgAnswerData(w, data)
	case http.MethodPut:
		switch {
		case current != 0 && current != groupID:
			sgOtherGroup(w)
		case current == groupID:
			sgAnswerData(w, data) // as the panel: nothing is sent to the hypervisor again
		case len(g.rules) == 0:
			sgEmptyGroup(w)
		case p.refusing[interfaceID]:
			sgHypervisor(w)
		default:
			p.link(groupID, interfaceID)
			sgAnswerData(w, data)
		}
	case http.MethodDelete:
		switch {
		case current != 0 && current != groupID:
			sgOtherGroup(w)
		case current == 0:
			sgAnswerData(w, nil)
		case p.refusing[interfaceID]:
			sgHypervisor(w)
		default:
			p.unlink(interfaceID)
			sgAnswerData(w, nil)
		}
	default:
		p.unknown(r)
		http.NotFound(w, r)
	}
}

// A repeated attach of the group an interface already has is answered with success and changes
// nothing, whatever an attach of another interface would get.
func TestSGPanelRepeatedAttachChangesNothing(t *testing.T) {
	p := newSGPanel(t)
	var vm *sgVM
	var nic int64
	p.do(func() {
		p.addGroup(7, "web", "chosen", sgSSH)
		vm = p.addVM("chosen")
		nic = vm.mainInterface()
		p.link(7, nic)
	})
	for _, change := range []struct {
		name  string
		apply func()
	}{
		{"other rules", func() { p.groups[7].rules = []client.SecurityGroupRule{sgWeb} }},
		{"a hypervisor that refuses", func() { p.refusing[nic] = true }},
		{"no rules", func() { p.groups[7].rules = nil }},
	} {
		p.do(change.apply)
		if _, err := p.client().AttachSecurityGroup(context.Background(), 7, vm.id, nic, nil); err != nil {
			t.Errorf("%s: a repeated attach was refused: %v", change.name, err)
		}
		p.do(func() {
			if p.links[nic] != 7 || !slices.Equal(p.applied[nic], []client.SecurityGroupRule{sgSSH}) {
				t.Errorf("%s: a repeated attach left group %d with %+v, want group 7 with %+v",
					change.name, p.links[nic], p.applied[nic], sgSSH)
			}
		})
	}
}

func (p *sgPanel) vmData(vm *sgVM) map[string]any {
	data := map[string]any{
		"id": vm.id, "guid": fmt.Sprintf("guid-%d", vm.id), "name": vm.name, "status": vm.status,
		"cpuCores": 2, "ram": 4, "diskSize": 20, "diskType": "SSD", "imageId": vm.imageID,
		"localNetworkId": vm.networkID, "privateIp": vm.privateIP,
		"publicIp": nil, "publicIpId": nil, "publicInterfaceId": nil,
	}
	if vm.publicIPID != 0 {
		data["publicIp"], data["publicIpId"] = vm.publicIP, vm.publicIPID
	}
	if vm.publicInterface != 0 {
		data["publicInterfaceId"] = vm.publicInterface
	}
	return data
}

func (p *sgPanel) nicData(vm *sgVM) []map[string]any {
	out := []map[string]any{}
	for _, nic := range vm.nics {
		var gateway any
		if nic.gateway != "" {
			gateway = nic.gateway
		}
		// The panel marks the interface that has a gateway as primary, too.
		out = append(out, map[string]any{"id": nic.id, "networkId": nic.networkID, "ip": nic.ip,
			"gateway": gateway, "primary": nic.gateway != "" || nic.networkID == vm.networkID})
	}
	return out
}

func (p *sgPanel) serveVMs(w http.ResponseWriter, r *http.Request, parts []string) {
	if len(parts) == 0 {
		if r.Method != http.MethodPost {
			p.unknown(r)
			http.NotFound(w, r)
			return
		}
		p.createVM(w, r)
		return
	}
	ids, ok := sgIDs(parts[:1])
	if !ok {
		p.unknown(r)
		http.NotFound(w, r)
		return
	}
	vm := p.vms[ids[0]]
	if vm == nil {
		sgVMNotFound(w)
		return
	}
	switch route := r.Method + " " + strings.Join(parts[1:], "/"); route {
	case "GET ", "GET status":
		sgAnswerData(w, p.vmData(vm))
	case "GET local-networks":
		sgAnswerData(w, p.nicData(vm))
	case "DELETE ":
		for _, nic := range vm.nics {
			p.unlink(nic.id)
		}
		p.unlink(vm.publicInterface)
		delete(p.vms, vm.id)
		sgAnswerData(w, nil)
	case "POST stop":
		vm.status = "STOPPED"
		sgAnswerData(w, nil)
	case "POST start":
		vm.status = "RUNNING"
		if p.onStartVM != nil {
			p.onStartVM(vm)
		}
		sgAnswerData(w, nil)
	case "POST public-ip":
		var body client.AttachPublicIPRequest
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			sgBadRequest(w)
			return
		}
		p.attachPublicIP(vm, body.PublicIPID)
		sgAnswerData(w, p.vmData(vm))
	case "DELETE public-ip":
		p.unlink(vm.publicInterface)
		vm.publicIPID, vm.publicIP, vm.publicInterface = 0, "", 0
		sgAnswerData(w, nil)
	case "PUT primary-local-network":
		p.move(w, r, vm)
	case "PUT password", "PUT ssh-key":
		p.changeCredential(w, r, vm)
	case "GET password":
		sgAnswerData(w, map[string]any{"reboot": p.rebootOutcome(vm)})
	default:
		p.unknown(r)
		http.NotFound(w, r)
	}
}

func (p *sgPanel) createVM(w http.ResponseWriter, r *http.Request) {
	var body client.CreateVmRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		sgBadRequest(w)
		return
	}
	vm := p.addVM(body.ProjectTag)
	vm.name, vm.networkID, vm.nics[0].networkID = body.Name, body.LocalNetworkID, body.LocalNetworkID
	vm.imageID = body.ImageID
	if body.PublicIPID != nil {
		p.attachPublicIP(vm, *body.PublicIPID)
	}
	if p.onCreateVM != nil {
		p.onCreateVM(vm)
	}
	sgAnswerData(w, p.vmData(vm))
}

// changeCredential is the check and the change of the password or the SSH key of a VM. The answer
// to a new password says how the reboot that applies it ended; this panel never leaves one running.
func (p *sgPanel) changeCredential(w http.ResponseWriter, r *http.Request, vm *sgVM) {
	var body map[string]string
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		sgBadRequest(w)
		return
	}
	dryRun := r.URL.Query().Get("dryRun") == "true"
	if strings.HasSuffix(r.URL.Path, "/ssh-key") {
		if !dryRun {
			vm.sshKey = body["sshPublicKey"]
		}
		sgAnswerData(w, nil)
		return
	}
	if dryRun {
		sgAnswerData(w, map[string]any{"reboot": nil})
		return
	}
	vm.password = body["password"]
	sgAnswerData(w, map[string]any{"reboot": p.rebootOutcome(vm)})
}

// rebootOutcome is what the panel says of the reboot for a new password of vm. Lock held.
func (p *sgPanel) rebootOutcome(vm *sgVM) string {
	switch {
	case vm.status != "RUNNING":
		return client.RebootNotRequired
	case p.reboot != "":
		return p.reboot
	}
	return client.RebootCompleted
}

// move is the check and the move of the main interface to another network: the interface gets
// another id, and its security group goes with it. A move that the hypervisor refuses, or whose
// group the VM's project is no longer shown, passes the check, changes nothing and is answered 627.
func (p *sgPanel) move(w http.ResponseWriter, r *http.Request, vm *sgVM) {
	var body client.MovePrimaryLocalNetworkRequest
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		sgBadRequest(w)
		return
	}
	dryRun := r.URL.Query().Get("dryRun") == "true"
	changed := body.NetworkID != vm.networkID
	previous := vm.networkID
	ip := vm.privateIP
	if changed {
		ip = fmt.Sprintf("192.168.%d.%d", body.NetworkID, vm.id)
		if body.IP != "" {
			ip = body.IP
		}
	}
	if changed && !dryRun {
		if vm.status != "STOPPED" {
			sgFail(w, http.StatusConflict, 963, "")
			return
		}
		old := vm.mainInterface()
		if group, ok := p.links[old]; p.refusingMove[vm.id] || ok && !p.groups[group].visibleTo(vm.project) {
			sgFail(w, http.StatusInternalServerError, 627, "")
			return
		}
		vm.nics = slices.DeleteFunc(vm.nics, func(n sgNIC) bool { return n.id == old })
		moved := p.addNIC(vm, body.NetworkID, ip, "")
		vm.networkID, vm.privateIP = body.NetworkID, ip
		if group, ok := p.links[old]; ok {
			p.unlink(old)
			p.link(group, moved)
		}
	}
	answer := map[string]any{
		"networkId": body.NetworkID, "networkName": "net-b", "ip": ip, "gateway": "192.168.1.1",
		"changed": changed, "gatewayMoved": changed, "requiresGuestConfiguration": false, "pendingRecovery": false,
	}
	if changed {
		answer["previousNetworkId"] = previous
	}
	if !dryRun {
		answer["id"], answer["mac"] = vm.mainInterface(), "bc:24:11:00:00:01"
	}
	sgAnswerData(w, answer)
}
