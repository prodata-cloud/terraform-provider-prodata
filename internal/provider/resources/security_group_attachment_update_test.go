package resources

import (
	"context"
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/hashicorp/terraform-plugin-framework/diag"
	"github.com/hashicorp/terraform-plugin-framework/resource"
	"github.com/hashicorp/terraform-plugin-framework/resource/schema"
	"github.com/hashicorp/terraform-plugin-framework/tfsdk"
	"github.com/hashicorp/terraform-plugin-framework/types"
	"github.com/hashicorp/terraform-plugin-go/tftypes"
)

// Tests for the change of interface_id of prodata_security_group_attachment, the one change that is
// made in place.

const (
	sgOldBinding = "/panel-main/api/v2/security-groups/7/attachments/8/9"
	sgNewBinding = "/panel-main/api/v2/security-groups/7/attachments/8/10"
	// No interface has the ID 0: what the panel says about it is about the group alone.
	sgNoBinding = "/panel-main/api/v2/security-groups/7/attachments/8/0"
)

// sgNoSuchInterface is what the panel says about the binding to interface 0 of a group that the
// project of the VM can see.
var sgNoSuchInterface = sgAnswer{status: 400, code: 703}

func sgAttachmentModel(id types.String, interfaceID int64) SecurityGroupAttachmentModel {
	return SecurityGroupAttachmentModel{ID: id, GroupID: types.Int64Value(7), VmID: types.Int64Value(8),
		InterfaceID: types.Int64Value(interfaceID), Region: types.StringValue("OVERRIDE"), ProjectTag: types.StringValue("chosen")}
}

// sgAnswer is what the panel says to a call: code 0 is success, with the binding to interfaceID,
// unless there is a status, which is then all that is answered. A dropped call gets no answer.
type sgAnswer struct {
	status, code int
	interfaceID  int64
	drop         bool
}

// The private state that says the group has left the interface of the state.
const (
	sgLeftKey   = "old_interface_detached"
	sgLeftValue = "true"
)

// newPrivate makes the empty private state that the framework passes to a resource. Its type is
// internal to the framework, so it is taken from the field that holds it.
func newPrivate[T any](*T) *T { return new(T) }

// left says whether the private state has the mark of a group that left its interface. It takes the
// getter because the type of the private state cannot be named here.
func left(t *testing.T, get func(context.Context, string) ([]byte, diag.Diagnostics)) bool {
	t.Helper()
	value, d := get(context.Background(), sgLeftKey)
	if d.HasError() {
		t.Fatal(d)
	}
	if value != nil && string(value) != sgLeftValue {
		t.Errorf("%s = %s, want %s", sgLeftKey, value, sgLeftValue)
	}
	return value != nil
}

// sgRecorder answers by method and keeps the calls it got.
type sgRecorder struct {
	mu   sync.Mutex
	sent []string
}

func (p *sgRecorder) calls() []string {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Clone(p.sent)
}

func (p *sgRecorder) resource(t *testing.T, answers map[string]sgAnswer) *SecurityGroupAttachmentResource {
	t.Helper()
	c := securityGroupClient(t, func(w http.ResponseWriter, req *http.Request) {
		p.mu.Lock()
		defer p.mu.Unlock()
		p.sent = append(p.sent, req.Method+" "+req.URL.Path)
		if req.Header.Get("X-Project-Tag") != "chosen" || req.Header.Get("X-Region") != "OVERRIDE" {
			t.Errorf("lost stored scope: %s %s", req.Method, req.URL.Path)
		}
		a, ok := answers[req.Method]
		if !ok {
			t.Errorf("unexpected request: %s %s", req.Method, req.URL.Path)
		}
		if a.drop {
			panic(http.ErrAbortHandler) // closes the connection
		}
		if a.code == 0 && a.status != 0 {
			w.WriteHeader(a.status)
			return
		}
		if a.code != 0 {
			w.WriteHeader(a.status)
			_ = json.NewEncoder(w).Encode(map[string]any{"success": false, "errors": []any{map[string]any{"code": a.code, "message": "refused"}}})
			return
		}
		var data any
		if req.Method != http.MethodDelete {
			data = map[string]any{"groupId": 7, "vmId": 8, "interfaceId": a.interfaceID}
		}
		_ = json.NewEncoder(w).Encode(map[string]any{"success": true, "data": data})
	})
	return &SecurityGroupAttachmentResource{c: c}
}

// updateAttachment runs Update of the binding of interface 9 towards the planned interface, against a
// panel that answers by method, and returns the calls it got. The response holds the prior state
// before the call, as the framework gives it, and the request and the response share one private
// state, which has the mark when marked.
func updateAttachment(t *testing.T, planned int64, marked bool, answers map[string]sgAnswer) (resource.UpdateResponse, []string) {
	t.Helper()
	panel := &sgRecorder{}
	r := panel.resource(t, answers)
	before := sgAttachmentModel(types.StringValue("7/8/9"), 9)
	after := sgAttachmentModel(types.StringUnknown(), planned)
	prior := securityGroupState(t, r, &before)
	plan := tfsdk.Plan(securityGroupState(t, r, &after))
	req := resource.UpdateRequest{State: prior, Plan: plan}
	resp := resource.UpdateResponse{State: prior}
	resp.Private = newPrivate(resp.Private)
	req.Private = resp.Private
	if marked {
		if d := req.Private.SetKey(context.Background(), sgLeftKey, []byte(sgLeftValue)); d.HasError() {
			t.Fatal(d)
		}
	}
	r.Update(context.Background(), req, &resp)
	return resp, panel.calls()
}

func wantAttachment(t *testing.T, state tfsdk.State, id string, interfaceID int64) {
	t.Helper()
	var m SecurityGroupAttachmentModel
	if d := state.Get(context.Background(), &m); d.HasError() {
		t.Fatal(d)
	}
	if want := sgAttachmentModel(types.StringValue(id), interfaceID); m != want {
		t.Errorf("state = %+v, want %+v", m, want)
	}
}

func TestSecurityGroupAttachmentUpdateMovesTheBinding(t *testing.T) {
	attached := sgAnswer{interfaceID: 10}
	both := []string{"DELETE " + sgOldBinding, "PUT " + sgNewBinding}
	for _, tc := range []struct {
		name    string
		answers map[string]sgAnswer
		failure string // the summary of the error, "" for success
		sent    []string
		left    bool // the private state says that the group has left interface 9
	}{
		{"detach, then attach", map[string]sgAnswer{http.MethodDelete: {}, http.MethodPut: attached}, "", both, false},
		{"the old interface is gone, as after a move of the VM", map[string]sgAnswer{http.MethodDelete: {status: 400, code: 703}, http.MethodPut: attached}, "", both, false},
		{"the hypervisor refuses to detach", map[string]sgAnswer{http.MethodDelete: {status: 400, code: 632}, http.MethodPut: attached}, "Unable to Detach Security Group",
			[]string{"DELETE " + sgOldBinding}, false},
		{"the hypervisor refuses to attach", map[string]sgAnswer{http.MethodDelete: {}, http.MethodPut: {status: 400, code: 632}}, "Unable to Attach Security Group", both, true},
		{"another group on the new interface", map[string]sgAnswer{http.MethodDelete: {}, http.MethodPut: {status: 409, code: 631}}, "Unable to Attach Security Group", both, true},
		{"the panel fails to attach", map[string]sgAnswer{http.MethodDelete: {}, http.MethodPut: {status: 500, code: 627}}, "Unable to Attach Security Group", both, true},
		{"the old interface is gone and the panel fails to attach", map[string]sgAnswer{http.MethodDelete: {status: 400, code: 703}, http.MethodPut: {status: 500, code: 627}},
			"Unable to Attach Security Group", both, true},
		{"the answer is about another binding", map[string]sgAnswer{http.MethodDelete: {}, http.MethodPut: {interfaceID: 11}}, "Invalid Attachment Response", both, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tc.answers[http.MethodGet] = sgNoSuchInterface
			resp, sent := updateAttachment(t, 10, false, tc.answers)

			if want := append([]string{"GET " + sgNoBinding}, tc.sent...); !slices.Equal(sent, want) {
				t.Errorf("requests = %v, want %v", sent, want)
			}
			if got := left(t, resp.Private.GetKey); got != tc.left {
				t.Errorf("the mark of the left interface = %v, want %v", got, tc.left)
			}
			if tc.failure == "" {
				if resp.Diagnostics.HasError() {
					t.Fatalf("Update failed: %v", resp.Diagnostics)
				}
				wantAttachment(t, resp.State, "7/8/10", 10)
				return
			}
			if errs := resp.Diagnostics.Errors(); len(errs) != 1 || errs[0].Summary() != tc.failure {
				t.Errorf("diagnostics = %v, want one %q", resp.Diagnostics, tc.failure)
			}
			wantAttachment(t, resp.State, "7/8/9", 9)
		})
	}
}

// Without the mark, Update to the interface of the state does nothing; Terraform does not call it then.
func TestSecurityGroupAttachmentUpdateOfTheSameInterface(t *testing.T) {
	resp, sent := updateAttachment(t, 9, false, nil)

	if resp.Diagnostics.HasError() || len(sent) != 0 {
		t.Fatalf("requests = %v, diagnostics = %v, want neither", sent, resp.Diagnostics)
	}
	wantAttachment(t, resp.State, "7/8/9", 9)
}

// An apply without a refresh after a refused installation: the interface of the state is free for
// another attachment, so nothing is detached from it.
func TestSecurityGroupAttachmentUpdateAfterTheGroupLeftTheOldInterface(t *testing.T) {
	put := []string{"PUT " + sgNewBinding}

	t.Run("attached", func(t *testing.T) {
		resp, sent := updateAttachment(t, 10, true, map[string]sgAnswer{http.MethodPut: {interfaceID: 10}})

		if resp.Diagnostics.HasError() {
			t.Fatalf("Update failed: %v", resp.Diagnostics)
		}
		if !slices.Equal(sent, put) {
			t.Errorf("requests = %v, want %v", sent, put)
		}
		wantAttachment(t, resp.State, "7/8/10", 10)
		if left(t, resp.Private.GetKey) {
			t.Error("the mark stayed after the group was attached")
		}
	})
	t.Run("refused again", func(t *testing.T) {
		resp, sent := updateAttachment(t, 10, true, map[string]sgAnswer{http.MethodPut: {status: 400, code: 632}})

		if errs := resp.Diagnostics.Errors(); len(errs) != 1 || errs[0].Summary() != "Unable to Attach Security Group" {
			t.Errorf("diagnostics = %v, want one refusal to attach", resp.Diagnostics)
		}
		if !slices.Equal(sent, put) {
			t.Errorf("requests = %v, want %v", sent, put)
		}
		wantAttachment(t, resp.State, "7/8/9", 9)
		if !left(t, resp.Private.GetKey) {
			t.Error("the mark is gone")
		}
	})
}

// wantNothingMoved checks a change that ended before anything was detached: the one error says why
// and that the group is on the old interface still, and the state is as before.
func wantNothingMoved(t *testing.T, resp resource.UpdateResponse, why string) {
	t.Helper()
	errs := resp.Diagnostics.Errors()
	if len(errs) != 1 || errs[0].Summary() != "Unable to Attach Security Group" {
		t.Fatalf("diagnostics = %v, want one refusal to attach", resp.Diagnostics)
	}
	for _, text := range []string{why, "The provider changed nothing and did not detach the group from interface 9."} {
		if !strings.Contains(errs[0].Detail(), text) {
			t.Errorf("detail = %q, want it to say %q", errs[0].Detail(), text)
		}
	}
	wantAttachment(t, resp.State, "7/8/9", 9)
	if left(t, resp.Private.GetKey) {
		t.Error("the private state says that the group has left the interface")
	}
}

// A group that the project of the VM is no longer shown cannot be attached again, so it is not
// detached from the old interface.
func TestSecurityGroupAttachmentUpdateOfAGroupNoLongerShown(t *testing.T) {
	resp, sent := updateAttachment(t, 10, false, map[string]sgAnswer{http.MethodGet: {status: 403, code: 714}})

	if want := []string{"GET " + sgNoBinding}; !slices.Equal(sent, want) {
		t.Errorf("requests = %v, want %v", sent, want)
	}
	wantNothingMoved(t, resp, "api error [714] (http 403): refused")
	wantShowHint(t, resp, true)
}

// wantShowHint checks whether the error offers the show of the group as the possible reason.
func wantShowHint(t *testing.T, resp resource.UpdateResponse, want bool) {
	t.Helper()
	detail := resp.Diagnostics.Errors()[0].Detail()
	if got := strings.Contains(detail, "may no longer be shown to the project of the VM"); got != want {
		t.Errorf("detail = %q, the show of the group is offered = %v, want %v", detail, got, want)
	}
}

// Without an answer about the group nothing is detached either, and the change can be repeated.
func TestSecurityGroupAttachmentUpdateWithoutAnAnswerAboutTheGroup(t *testing.T) {
	for _, tc := range []struct {
		name   string
		answer sgAnswer
		why    string
		once   bool // the client does not repeat the question by itself
	}{
		{"the panel fails", sgAnswer{status: 500, code: 627}, "api error [627] (http 500): refused", true},
		{"a bare 404", sgAnswer{status: 404}, "api error (http 404)", true},
		{"the connection is dropped", sgAnswer{drop: true}, "request failed", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			resp, sent := updateAttachment(t, 10, false, map[string]sgAnswer{http.MethodGet: tc.answer})

			question := "GET " + sgNoBinding
			if len(sent) == 0 || (tc.once && len(sent) != 1) || slices.ContainsFunc(sent, func(s string) bool { return s != question }) {
				t.Errorf("requests = %v, want the question about the group alone", sent)
			}
			wantNothingMoved(t, resp, tc.why)
			wantShowHint(t, resp, false)

			resp, sent = updateAttachment(t, 10, false, map[string]sgAnswer{
				http.MethodGet: sgNoSuchInterface, http.MethodDelete: {}, http.MethodPut: {interfaceID: 10}})

			if resp.Diagnostics.HasError() {
				t.Fatalf("the repeated Update failed: %v", resp.Diagnostics)
			}
			if want := []string{question, "DELETE " + sgOldBinding, "PUT " + sgNewBinding}; !slices.Equal(sent, want) {
				t.Errorf("requests = %v, want %v", sent, want)
			}
			wantAttachment(t, resp.State, "7/8/10", 10)
		})
	}
}

// readAfter runs Read on the state and the private state that an Update left, against a panel that
// has the binding of interface 9, and returns the calls it got.
func readAfter(t *testing.T, updated resource.UpdateResponse) (resource.ReadResponse, []string) {
	t.Helper()
	panel := &sgRecorder{}
	r := panel.resource(t, map[string]sgAnswer{http.MethodGet: {interfaceID: 9}})
	resp := resource.ReadResponse{State: updated.State, Private: updated.Private}
	r.Read(context.Background(), resource.ReadRequest{State: updated.State, Private: updated.Private}, &resp)
	if resp.Diagnostics.HasError() {
		t.Fatalf("Read failed: %v", resp.Diagnostics)
	}
	return resp, panel.calls()
}

// An apply without a refresh after a refused installation, with the interface_id of the state again,
// known at plan or not: the group has left that interface, so it is attached there again.
func TestSecurityGroupAttachmentUpdateBackToTheInterfaceTheGroupLeft(t *testing.T) {
	put := []string{"PUT " + sgOldBinding}

	t.Run("attached", func(t *testing.T) {
		resp, sent := updateAttachment(t, 9, true, map[string]sgAnswer{http.MethodPut: {interfaceID: 9}})

		if resp.Diagnostics.HasError() {
			t.Fatalf("Update failed: %v", resp.Diagnostics)
		}
		if !slices.Equal(sent, put) {
			t.Errorf("requests = %v, want %v", sent, put)
		}
		wantAttachment(t, resp.State, "7/8/9", 9)
		if left(t, resp.Private.GetKey) {
			t.Error("the mark stayed after the group was attached")
		}
		read, asked := readAfter(t, resp)
		if want := []string{"GET " + sgOldBinding}; !slices.Equal(asked, want) || read.State.Raw.IsNull() {
			t.Errorf("Read asked %v and left %v, want %v and the attachment", asked, read.State.Raw, want)
		}
	})
	t.Run("refused", func(t *testing.T) {
		resp, sent := updateAttachment(t, 9, true, map[string]sgAnswer{http.MethodPut: {status: 400, code: 632}})

		if errs := resp.Diagnostics.Errors(); len(errs) != 1 || errs[0].Summary() != "Unable to Attach Security Group" {
			t.Errorf("diagnostics = %v, want one refusal to attach", resp.Diagnostics)
		}
		if !slices.Equal(sent, put) {
			t.Errorf("requests = %v, want %v", sent, put)
		}
		wantAttachment(t, resp.State, "7/8/9", 9)
		if !left(t, resp.Private.GetKey) {
			t.Error("the mark is gone")
		}
		if read, asked := readAfter(t, resp); len(asked) != 0 || !read.State.Raw.IsNull() {
			t.Errorf("Read asked %v and left %v, want no request and no attachment", asked, read.State.Raw)
		}
	})
}

// With the mark the plan of an attachment is a change even when no argument differs from the state:
// its id is unknown, and Terraform then calls Update.
func TestSecurityGroupAttachmentModifyPlan(t *testing.T) {
	kept := sgAttachmentModel(types.StringValue("7/8/9"), 9)
	unknownID := sgAttachmentModel(types.StringUnknown(), 9)
	moved := sgAttachmentModel(types.StringUnknown(), 10)

	// A nil model is no state, as in a create, or no plan, as in a destroy.
	for _, tc := range []struct {
		name              string
		marked            bool
		state, plan, want *SecurityGroupAttachmentModel
	}{
		{"the interface of the state", true, &kept, &kept, &unknownID},
		{"another interface", true, &kept, &moved, &moved},
		{"no mark", false, &kept, &kept, &kept},
		{"a destroy", true, &kept, nil, nil},
		{"a create", true, nil, &kept, &kept},
	} {
		t.Run(tc.name, func(t *testing.T) {
			panel := &sgRecorder{}
			r := panel.resource(t, nil)
			value := func(m *SecurityGroupAttachmentModel) tfsdk.State {
				state := securityGroupState(t, r, &kept)
				if m == nil {
					state.Raw = tftypes.NewValue(state.Raw.Type(), nil)
				} else if d := state.Set(context.Background(), m); d.HasError() {
					t.Fatal(d)
				}
				return state
			}
			plan := tfsdk.Plan(value(tc.plan))
			req := resource.ModifyPlanRequest{State: value(tc.state), Plan: plan}
			resp := resource.ModifyPlanResponse{Plan: plan}
			resp.Private = newPrivate(resp.Private)
			req.Private = resp.Private
			if tc.marked {
				if d := req.Private.SetKey(context.Background(), sgLeftKey, []byte(sgLeftValue)); d.HasError() {
					t.Fatal(d)
				}
			}

			r.ModifyPlan(context.Background(), req, &resp)

			if len(resp.Diagnostics) != 0 || len(resp.RequiresReplace) != 0 {
				t.Errorf("diagnostics = %v, replaces = %v, want neither", resp.Diagnostics, resp.RequiresReplace)
			}
			if want := value(tc.want).Raw; !resp.Plan.Raw.Equal(want) {
				t.Errorf("plan = %v, want %v", resp.Plan.Raw, want)
			}
			if got := left(t, resp.Private.GetKey); got != tc.marked {
				t.Errorf("the mark is there = %v, want %v", got, tc.marked)
			}
			if sent := panel.calls(); len(sent) != 0 {
				t.Errorf("requests = %v, want none", sent)
			}
		})
	}
}

// The panel keeps a binding by group and interface, and would answer with the one that another
// attachment has made on the interface of the state since.
func TestSecurityGroupAttachmentReadAfterTheGroupLeftTheOldInterface(t *testing.T) {
	panel := &sgRecorder{}
	r := panel.resource(t, map[string]sgAnswer{http.MethodGet: {interfaceID: 9}})
	before := sgAttachmentModel(types.StringValue("7/8/9"), 9)
	prior := securityGroupState(t, r, &before)
	req := resource.ReadRequest{State: prior}
	resp := resource.ReadResponse{State: prior}
	resp.Private = newPrivate(resp.Private)
	req.Private = resp.Private
	if d := req.Private.SetKey(context.Background(), sgLeftKey, []byte(sgLeftValue)); d.HasError() {
		t.Fatal(d)
	}

	r.Read(context.Background(), req, &resp)

	if len(resp.Diagnostics) != 0 {
		t.Fatalf("unexpected diagnostics: %v", resp.Diagnostics)
	}
	if sent := panel.calls(); len(sent) != 0 {
		t.Errorf("requests = %v, want none", sent)
	}
	if !resp.State.Raw.IsNull() {
		t.Errorf("the attachment is in the state still: %v", resp.State.Raw)
	}
}

// Only interface_id changes in place, and the id that is made of it follows.
func TestSecurityGroupAttachmentUpdateSchema(t *testing.T) {
	var resp resource.SchemaResponse
	(&SecurityGroupAttachmentResource{}).Schema(context.Background(), resource.SchemaRequest{}, &resp)

	// replaces says whether the attribute has a plan modifier that replaces the resource.
	replaces := func(name string) bool {
		t.Helper()
		var descriptions []string
		switch a := resp.Schema.Attributes[name].(type) {
		case schema.Int64Attribute:
			for _, m := range a.PlanModifiers {
				descriptions = append(descriptions, m.Description(context.Background()))
			}
		case schema.StringAttribute:
			for _, m := range a.PlanModifiers {
				descriptions = append(descriptions, m.Description(context.Background()))
			}
		default:
			t.Fatalf("%s is a %T", name, a)
		}
		return slices.ContainsFunc(descriptions, func(d string) bool { return strings.Contains(d, "destroy and recreate") })
	}
	for name, want := range map[string]bool{"security_group_id": true, "vm_id": true, "region": true, "project_tag": true, "interface_id": false} {
		if got := replaces(name); got != want {
			t.Errorf("a change of %s replaces = %v, want %v", name, got, want)
		}
	}
	if id, ok := resp.Schema.Attributes["id"].(schema.StringAttribute); !ok || len(id.PlanModifiers) != 0 {
		t.Errorf("id must be left unknown by the plan of a change: %+v", resp.Schema.Attributes["id"])
	}
}
