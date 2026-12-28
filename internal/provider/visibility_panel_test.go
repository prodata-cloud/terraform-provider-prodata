package provider

import (
	"bytes"
	"cmp"
	"encoding/json"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// visTemplateImages added to the ID of a template made from a VM is the ID of its image: the panel
// numbers templates and images apart.
const visTemplateImages = int64(9000)

// visPanel is a panel for the Terraform tests of visibility: the projects of one company, and local
// networks, security groups, custom images and templates made from a VM with their owner and the
// projects that see them. It listens on the loopback only. A request it does not know fails the test.
type visPanel struct {
	t        *testing.T
	url      string
	mu       sync.Mutex
	projects map[int64]*visProject
	objects  map[string]*visObject // "<collection>/<id>"
	lastID   int64

	noVisibility   int           // if set, the status of the visibility routes of a panel that has none
	noVisibilityOf string        // if set, the one collection whose routes noVisibility is about
	putDelay       time.Duration // how long the next replacement waits before the panel takes it
	requests       []string      // "METHOD path below /api/v2", in order

	vms       *sgPanel // if set, the panel that takes the requests for VMs
	oldImages bool     // the list of images has the four fields of an older panel only
}

type visProject struct {
	name    string
	member  bool // the user of the API key is a member of it
	deleted bool
}

type visObject struct {
	id, owner   int64
	name        string
	allProjects bool
	shownTo     map[int64]bool // the owner among them
}

const (
	visNetworks = "local-networks"
	visGroups   = "security-groups"
	visImages   = "custom-images"
	// Templates made from a VM.
	visTemplates = "vm-user-templates"
)

// newVisPanel is a company with the projects alpha-101, beta-102 and gamma-103 of the user, and a
// removed one, omega-104.
func newVisPanel(t *testing.T) *visPanel {
	t.Helper()
	p := &visPanel{t: t, objects: map[string]*visObject{}, lastID: 4, projects: map[int64]*visProject{
		101: {name: "Alpha", member: true},
		102: {name: "Beta", member: true},
		103: {name: "Gamma", member: true},
		104: {name: "Omega", member: true, deleted: true},
	}}
	server := httptest.NewServer(http.HandlerFunc(p.serve))
	t.Cleanup(server.Close)
	p.url = server.URL
	return p
}

func (p *visPanel) do(f func()) {
	p.mu.Lock()
	defer p.mu.Unlock()
	f()
}

// tag is the current tag of the project. Lock held.
func (p *visPanel) tag(id int64) string {
	return strings.ToLower(p.projects[id].name) + "-" + strconv.FormatInt(id, 10)
}

// activeProjects is the numbers of the projects that were not removed. Lock held.
func (p *visPanel) activeProjects() []int64 {
	var out []int64
	for _, id := range slices.Sorted(maps.Keys(p.projects)) {
		if !p.projects[id].deleted {
			out = append(out, id)
		}
	}
	return out
}

// add puts an object that the owner project alone sees. Lock held.
func (p *visPanel) add(collection, name string, owner int64) *visObject {
	p.lastID++
	o := &visObject{id: p.lastID, owner: owner, name: name, shownTo: map[int64]bool{owner: true}}
	p.objects[collection+"/"+strconv.FormatInt(o.id, 10)] = o
	return o
}

// named is the object of that name. Lock held.
func (p *visPanel) named(collection, name string) *visObject {
	for key, o := range p.objects {
		if strings.HasPrefix(key, collection+"/") && o.name == name {
			return o
		}
	}
	p.t.Errorf("no %s named %q", collection, name)
	return &visObject{}
}

// choose is what the visibility window of the panel does: a list of projects, with the box of all
// projects cleared. Lock held.
func (p *visPanel) choose(o *visObject, projects ...int64) {
	o.allProjects, o.shownTo = false, map[int64]bool{}
	for _, id := range projects {
		o.shownTo[id] = true
	}
}

// showToAll is the box of all projects. Lock held.
func (p *visPanel) showToAll(o *visObject) {
	p.choose(o, p.activeProjects()...)
	o.allProjects = true
}

// addProject creates a project of the user: the objects shown to all projects get it. Lock held.
func (p *visPanel) addProject(id int64, name string) {
	p.projects[id] = &visProject{name: name, member: true}
	for _, o := range p.objects {
		if o.allProjects {
			o.shownTo[id] = true
		}
	}
}

// visibility says whether the object is shown to all projects, and the projects that see it.
func (p *visPanel) visibility(collection, name string) (bool, []int64) {
	p.mu.Lock()
	defer p.mu.Unlock()
	o := p.named(collection, name)
	return o.allProjects, slices.Sorted(maps.Keys(o.shownTo))
}

// sent is how many requests began with prefix, such as "PUT custom-images/".
func (p *visPanel) sent(prefix string) int {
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

// project is the project of a tag among those of the user, or 0: the number at its end decides.
// Lock held.
func (p *visPanel) project(tag string) int64 {
	id, err := strconv.ParseInt(tag[strings.LastIndex(tag, "-")+1:], 10, 64)
	if err != nil || p.projects[id] == nil || !p.projects[id].member || p.projects[id].deleted {
		return 0
	}
	return id
}

func (p *visPanel) serve(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPut {
		var delay time.Duration
		p.do(func() { delay, p.putDelay = p.putDelay, 0 })
		time.Sleep(delay)
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	w.Header().Set("Content-Type", "application/json")

	path, ok := strings.CutPrefix(r.URL.Path, "/panel-main/api/v2/")
	p.requests = append(p.requests, r.Method+" "+path)
	if r.Header.Get("X-Region") != "TEST" {
		p.t.Errorf("request without the region: %s %s", r.Method, path)
	}
	parts := strings.Split(path, "/")
	collection := parts[0]
	object := collection == visNetworks || collection == visGroups
	switch {
	case !ok:
	case len(parts) == 3 && parts[2] == "visibility" && (object || collection == visImages || collection == visTemplates):
		p.serveVisibility(w, r, collection+"/"+parts[1])
		return
	case len(parts) == 1 && object && r.Method == http.MethodPost:
		p.create(w, r, collection)
		return
	case len(parts) == 2 && object:
		p.serveObject(w, r, collection, parts[1])
		return
	case path == "image" && r.Method == http.MethodGet:
		p.serveImage(w, r)
		return
	case path == "images" && r.Method == http.MethodGet:
		p.serveImages(w, r)
		return
	case collection == "vms" && p.vms != nil:
		p.serveVMs(w, r)
		return
	}
	p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
	http.NotFound(w, r)
}

// serveVisibility is GET and PUT of the visibility of an object. Only its owner project may ask, and
// a replacement is checked as a whole before anything changes. Lock held.
func (p *visPanel) serveVisibility(w http.ResponseWriter, r *http.Request, key string) {
	if p.noVisibility != 0 && (p.noVisibilityOf == "" || strings.HasPrefix(key, p.noVisibilityOf+"/")) {
		sgFail(w, p.noVisibility, p.noVisibility, "No static resource")
		return
	}
	current := p.project(r.Header.Get("X-Project-Tag"))
	if current == 0 {
		sgFail(w, http.StatusBadRequest, 645, "")
		return
	}
	o := p.objects[key]
	if o == nil {
		sgNotFound(w)
		return
	}
	if o.owner != current {
		sgForbidden(w)
		return
	}
	switch r.Method {
	case http.MethodGet:
	case http.MethodPut:
		var body struct {
			AllProjects bool     `json:"allProjects"`
			ProjectTags []string `json:"projectTags"`
		}
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			sgBadRequest(w)
			return
		}
		if body.AllProjects {
			p.showToAll(o)
			break
		}
		var found []int64
		for _, tag := range body.ProjectTags {
			id := p.project(tag)
			if id == 0 {
				sgFail(w, http.StatusBadRequest, 645, "")
				return
			}
			found = append(found, id)
		}
		if !slices.Contains(found, o.owner) {
			sgFail(w, http.StatusBadRequest, 650, "")
			return
		}
		p.choose(o, found...)
	default:
		p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
		return
	}

	// The names of the fields are written out: the client's struct would hide a wrong one in it.
	projects := []map[string]any{}
	for _, id := range p.activeProjects() {
		if p.projects[id].member {
			projects = append(projects, map[string]any{"id": id, "projectName": p.projects[id].name,
				"projectTag": p.tag(id), "isVisible": o.shownTo[id]})
		}
	}
	sgAnswerData(w, map[string]any{"projectId": o.owner, "projectTag": p.tag(o.owner),
		"allProjects": o.allProjects, "projects": projects})
}

func (p *visPanel) objectData(collection string, o *visObject) map[string]any {
	if collection == visGroups {
		return map[string]any{"id": o.id, "name": o.name, "rules": []any{}, "projectTag": p.tag(o.owner)}
	}
	return map[string]any{"id": o.id, "name": o.name, "cidr": "10.1.0.0/24", "gateway": "10.1.0.1", "linked": false,
		"projectId": o.owner, "projectTag": p.tag(o.owner)}
}

// create is POST of a network or a group in the project of the request. Lock held.
func (p *visPanel) create(w http.ResponseWriter, r *http.Request, collection string) {
	var body struct {
		Name string `json:"name"`
		// A network names its project in the body, a group only in the header.
		ProjectTag string `json:"projectTag"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		sgBadRequest(w)
		return
	}
	if body.ProjectTag == "" {
		body.ProjectTag = r.Header.Get("X-Project-Tag")
	}
	owner := p.project(body.ProjectTag)
	if owner == 0 {
		sgFail(w, http.StatusBadRequest, 645, "")
		return
	}
	sgAnswerData(w, p.objectData(collection, p.add(collection, body.Name, owner)))
}

// serveObject is GET and DELETE of a network or a group by its owner project. Lock held.
func (p *visPanel) serveObject(w http.ResponseWriter, r *http.Request, collection, id string) {
	key := collection + "/" + id
	o := p.objects[key]
	tag := r.Header.Get("X-Project-Tag")
	switch {
	case o == nil || collection == visNetworks && o.owner != p.project(tag):
		sgNotFound(w)
	case o.owner != p.project(tag):
		sgForbidden(w)
	case r.Method == http.MethodGet:
		sgAnswerData(w, p.objectData(collection, o))
	case r.Method == http.MethodDelete:
		delete(p.objects, key)
		sgAnswerData(w, nil)
	default:
		p.t.Errorf("unexpected request: %s %s", r.Method, r.URL)
		http.NotFound(w, r)
	}
}

// serveImage is the lookup of a custom image by name. Lock held.
func (p *visPanel) serveImage(w http.ResponseWriter, r *http.Request) {
	name := r.URL.Query().Get("name")
	for key, o := range p.objects {
		if strings.HasPrefix(key, visImages+"/") && o.name == name {
			sgAnswerData(w, map[string]any{"id": o.id, "name": o.name, "slug": "", "isCustom": true})
			return
		}
	}
	sgNotFound(w)
}

// shown is the objects of the collection that the project sees, in the order of their IDs. Lock held.
func (p *visPanel) shown(collection string, project int64) []*visObject {
	var out []*visObject
	for key, o := range p.objects {
		if strings.HasPrefix(key, collection+"/") && o.shownTo[project] {
			out = append(out, o)
		}
	}
	slices.SortFunc(out, func(a, b *visObject) int { return cmp.Compare(a.id, b.id) })
	return out
}

// serveImages is the list of images of the project of the request: its custom images, a public
// template and the templates made from a VM that it sees, each with the slug of the OS of its VM.
// Lock held.
func (p *visPanel) serveImages(w http.ResponseWriter, r *http.Request) {
	current := p.project(r.Header.Get("X-Project-Tag"))
	if current == 0 {
		sgFail(w, http.StatusBadRequest, 645, "")
		return
	}
	// The names of the fields are written out: the client's struct would hide a wrong one in it.
	list := []map[string]any{}
	add := func(id int64, isCustom bool, name, slug any, made *visObject) {
		item := map[string]any{"id": id, "isCustom": isCustom, "name": name, "slug": slug}
		if !p.oldImages {
			item["vmUserTemplateId"], item["vmUserTemplateName"], item["projectId"], item["projectTag"] = nil, nil, nil, nil
			if made != nil {
				item["vmUserTemplateId"], item["vmUserTemplateName"] = made.id, made.name
				item["projectId"], item["projectTag"] = made.owner, p.tag(made.owner)
			}
		}
		list = append(list, item)
	}
	for _, o := range p.shown(visImages, current) {
		add(o.id, true, o.name, nil, nil)
	}
	add(2, false, nil, "ubuntu-22.04", nil)
	for _, o := range p.shown(visTemplates, current) {
		add(visTemplateImages+o.id, false, nil, "ubuntu-22.04", o)
	}
	sgAnswerData(w, list)
}

// serveVMs passes a request for VMs on, once a VM to be made from a template made from a VM is made
// from one that its project sees. Lock held.
func (p *visPanel) serveVMs(w http.ResponseWriter, r *http.Request) {
	if r.Method == http.MethodPost && r.URL.Path == "/panel-main/api/v2/vms" {
		sent, err := io.ReadAll(r.Body)
		var body struct {
			ProjectTag string `json:"projectTag"`
			ImageID    int64  `json:"imageId"`
		}
		if err != nil || json.Unmarshal(sent, &body) != nil {
			sgBadRequest(w)
			return
		}
		if body.ImageID >= visTemplateImages {
			o := p.objects[visTemplates+"/"+strconv.FormatInt(body.ImageID-visTemplateImages, 10)]
			if o == nil || !o.shownTo[p.project(body.ProjectTag)] {
				sgNotFound(w)
				return
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(sent))
	}
	p.vms.serve(w, r)
}
