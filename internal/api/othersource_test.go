// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"encoding/json"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/people"
)

// newOtherSourceHarness is the API of a gateway whose people sign in with another source
// than Home Assistant's: their persons have IDs of the gateway's own.
func newOtherSourceHarness(t testing.TB) *harness {
	t.Helper()
	h := newHarness(t)
	persons, err := people.NewStore(h.st.DB(), people.StoreConfig{SignInSource: "house"})
	if err != nil {
		t.Fatal(err)
	}
	h.persons = persons
	h.adm.SetPersons(persons.IsPerson)
	h.approvers = approval.NewApprovers(h.st.DB(), h.log, map[string]approval.ChannelCheck{testAdapter: h.home.CheckChannel}, persons)
	h.build()
	return h
}

// personOf is the ID of the person the candidates name name.
func personOf(t testing.TB, list wireApproverList, name string) string {
	t.Helper()
	i := slices.IndexFunc(list.Candidates.People, func(p wirePerson) bool { return p.Name == name })
	if i < 0 {
		t.Fatalf("no candidate %q in %+v", name, list.Candidates.People)
	}
	return list.Candidates.People[i].UserID
}

// signedInAs makes requests of the account subject with the token of their session, as the UI
// does: the harness makes tokens for the IDs of Home Assistant only.
func (h *harness) signedInAs(subject string) reqOpt {
	h.t.Helper()
	var session wireSession
	h.ok(http.MethodGet, "/api/session", nil, &session, as(subject))
	return func(r *http.Request) { as(subject)(r); r.Header.Set("X-HM-CSRF", session.CSRFToken) }
}

// The API names everyone by their person, whatever the source calls them: candidates,
// owners of phones, approvers with their rights, names, and who did what.
func TestPeopleOfAnotherSourceAreNamedByTheirPerson(t *testing.T) {
	h := newOtherSourceHarness(t)
	var session wireSession
	h.ok(http.MethodGet, "/api/session", nil, &session)
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	markus, anna := personOf(t, list, "Markus M."), personOf(t, list, "Anna")
	for _, id := range []string{markus, anna} {
		if !strings.HasPrefix(id, people.IDPrefix) {
			t.Errorf("person ID %q", id)
		}
	}
	if session.User.ID != markus || session.User.Name != "Markus" {
		t.Errorf("session of %+v, want the person %s", session.User, markus)
	}
	admin := h.signedInAs(adminID)
	i := slices.IndexFunc(list.Candidates.Devices, func(d wireCandidateDevice) bool { return d.Service == "mobile_app_pixel_9" })
	if owner := list.Candidates.Devices[i].OwnerUserID; owner == nil || *owner != anna {
		t.Errorf("owner of Anna's phone = %v, want %s", owner, anna)
	}

	h.ok(http.MethodPut, "/api/approvers/"+markus, putBody([]map[string]any{dev("mobile_app_iphone_von_markus", true)}, true, true, nil), &list, admin)
	if len(list.Approvers) != 1 || list.Approvers[0].UserID != markus || list.Approvers[0].Name != "Markus M." || list.Approvers[0].Reach.Critical == "none" {
		t.Errorf("approvers = %+v", list.Approvers)
	}
	guest := personOf(t, list, "Gast")
	if r := h.do(http.MethodPut, "/api/approvers/"+guest, putBody(nil, true, false, nil), admin); r.field() != "/ui" {
		t.Errorf("the UI for a guest = %d %s", r.code, r.body)
	}

	a := h.admit("Voice")
	h.ok(http.MethodPost, "/api/agents/revoke", map[string]any{"client_id": a.ClientID}, nil, admin)
	var agents []wireAgent
	h.ok(http.MethodGet, "/api/agents", nil, &agents)
	if len(agents) != 1 || agents[0].RevokedByName == nil || *agents[0].RevokedByName != "Markus" {
		t.Errorf("agents = %+v", agents)
	}
}

// An approver of another source answers in the UI as their person; another administrator
// does not, and the subject of the source is the name of no person here.
func TestApproverOfAnotherSourceAnswersInTheUI(t *testing.T) {
	h := newOtherSourceHarness(t)
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	markus, admin, anna := personOf(t, list, "Markus M."), h.signedInAs(adminID), h.signedInAs(annaID)
	if r := h.do(http.MethodPut, "/api/approvers/"+adminID, putBody(nil, true, false, nil), admin); r.field() != "/user_id" {
		t.Errorf("approver by the subject = %d %s", r.code, r.body)
	}
	h.ok(http.MethodPut, "/api/approvers/"+markus, putBody(nil, true, false, nil), nil, admin)

	id, done := h.ask(lightRequest(markus))
	if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}, anna); r.errCode() != codeNotFound {
		t.Fatalf("answer of someone else = %d %s", r.code, r.body)
	}
	go h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}, admin)
	if res := <-done; res.Outcome != approval.OutcomeApproved || res.By != markus {
		t.Errorf("result = %+v, want the approval of %s", res, markus)
	}
}

// sources are gateways whose people sign in with Home Assistant, whose IDs are its
// subjects, and with another source, whose IDs are the gateway's own.
var sources = map[string]func(testing.TB) *harness{"Home Assistant": newHarness, "another source": newOtherSourceHarness}

// candidateOf is the person the candidates name name, asked for as an administrator who
// stays one.
func (h *harness) candidateOf(name string) string {
	h.t.Helper()
	var list wireApproverList
	h.ok(http.MethodGet, "/api/approvers", nil, &list)
	return personOf(h.t, list, name)
}

// Home-Mandate's own account never approves, whoever it is: also when it becomes the one
// of someone set up as approver, and alike for every source. A request they got before
// shows them nothing and takes no answer of theirs, the next one asks them no more, the
// preview calls them what they are, and they cannot be stored again.
func TestTheOwnAccountNeverApproves(t *testing.T) {
	for name, build := range sources {
		t.Run(name, func(t *testing.T) {
			h := build(t)
			markus := h.candidateOf("Markus M.")
			admin := h.signedInAs(adminID)
			h.ok(http.MethodPut, "/api/approvers/"+markus, putBody(nil, true, false, nil), nil, admin)
			h.withPlaceholder()
			id, _ := h.ask(lightRequest(markus))
			var page wireApprovalPage
			if h.ok(http.MethodGet, "/api/approvals/"+id, nil, &page, admin); page.Status != pageOpen {
				t.Fatalf("page of the approver = %+v", page)
			}

			h.status.ServiceUser = adminID
			page = wireApprovalPage{}
			if h.ok(http.MethodGet, "/api/approvals/"+id, nil, &page, admin); page.Status != pageUnavailable || page.Request != nil {
				t.Errorf("page of the own account = %+v", page)
			}
			if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}, admin); r.code != http.StatusNotFound {
				t.Errorf("answer of the own account = %d %s, want 404", r.code, r.body)
			}
			if !h.approvals.IsOpen(id) {
				t.Error("the answer of the own account ended the request")
			}
			if _, err := h.approvals.Start(t.Context(), lightRequest(markus)); !errors.Is(err, approval.ErrNoApprover) {
				t.Errorf("request to the own account only: %v, want ErrNoApprover", err)
			}
			preview, err := h.srv.ApproversPreview(t.Context(), "hm-voice-cautious", audit.Actor{Kind: audit.ActorUser, ID: markus})
			if err != nil || len(preview.People) != 1 || !preview.People[0].Service || preview.People[0].Normal != approval.ReachNone {
				t.Errorf("preview = %+v, %v", preview, err)
			}
			if r := h.do(http.MethodPut, "/api/approvers/"+markus, putBody(nil, true, false, nil), admin); r.field() != "/user_id" {
				t.Errorf("the own account stored again = %d %s", r.code, r.body)
			}
		})
	}
}

// Signing out ends the session for the people of every source, and needs the database no
// more than the session itself: the token the page has names the person.
func TestDirectSignOutOfEverySource(t *testing.T) {
	for name, build := range sources {
		t.Run(name, func(t *testing.T) {
			h := build(t)
			h.direct, h.publicURL = &fakeSignIn{codes: map[string]string{"code-admin": adminID}}, publicURL
			h.build()
			d := &direct{harness: h, d: h.srv.DirectHandler()}
			b := newBrowser()
			d.signInWith(b, "code-admin")
			var session wireSession
			if err := json.Unmarshal(d.api(b, http.MethodGet, "/session", nil).Body.Bytes(), &session); err != nil || session.CSRFToken == "" {
				t.Fatalf("session = %+v, %v", session, err)
			}
			write := func(csrf string) func(*http.Request) {
				return func(r *http.Request) {
					r.Header.Set("Sec-Fetch-Site", "same-origin")
					r.Header.Set("X-HM-CSRF", csrf)
				}
			}
			if r := d.send(b, http.MethodPost, "/ui/signout", write(h.srv.csrfToken("someone-else", h.now.Now()))); r.Code != http.StatusForbidden {
				t.Errorf("sign-out with a token of someone else = %d", r.Code)
			}
			token := b.cookies[uiCookie].Value
			_ = h.st.Close()
			if r := d.send(b, http.MethodPost, "/ui/signout", write(session.CSRFToken)); r.Code != http.StatusNoContent {
				t.Fatalf("sign-out = %d %s", r.Code, r.Body)
			}
			if b.cookies[uiCookie] != nil || h.srv.ui.valid(token) {
				t.Error("the session outlived the sign-out")
			}
		})
	}
}

// Who cannot be told apart from the only administrator may not confirm their own proposal,
// and the log says why.
func TestConfirmingAuditModeLogsWhyItIsRefused(t *testing.T) {
	h := newOtherSourceHarness(t)
	admin := h.signedInAs(adminID)
	a := h.admit("Voice")
	id := h.mandateOf(a.ClientID).ID
	_ = h.st.Close()
	if r := h.do(http.MethodPost, "/api/mandates/"+id+"/audit-mode/confirm", map[string]any{"digest": "sha256:" + strings.Repeat("0", 64)}, admin); r.code < 400 {
		t.Errorf("confirmed without the database: %d %s", r.code, r.body)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "not known whether there is another administrator") {
		t.Errorf("not logged:\n%s", logs)
	}
}

// Without the persons nobody can tell whose session it is: the sign-out is refused and says
// so, and the session stays, as the page still shows it.
func TestDirectSignOutWithoutThePersons(t *testing.T) {
	h := newOtherSourceHarness(t)
	h.direct, h.publicURL = &fakeSignIn{codes: map[string]string{"code-admin": adminID}}, publicURL
	h.build()
	d := &direct{harness: h, d: h.srv.DirectHandler()}
	b := newBrowser()
	d.signInWith(b, "code-admin")
	token := b.cookies[uiCookie].Value
	h.srv.cfg.Persons = nil
	if r := d.send(b, http.MethodPost, "/ui/signout", nil); r.Code != http.StatusServiceUnavailable {
		t.Errorf("sign-out = %d %s, want 503", r.Code, r.Body)
	}
	if !h.srv.ui.valid(token) {
		t.Error("the refused sign-out ended the session")
	}
	if logs := h.logs.String(); !strings.Contains(logs, "sign-out refused") {
		t.Errorf("not logged:\n%s", logs)
	}
}

// Someone of whom nobody can tell whether they are the own account is taken for it.
func TestAnUnclearOwnAccountFailsClosed(t *testing.T) {
	h := newOtherSourceHarness(t)
	markus := h.candidateOf("Markus M.")
	if h.srv.isOwnAccount(t.Context(), markus) {
		t.Fatal("a person is taken for the own account")
	}
	h.srv.cfg.Persons = nil
	if !h.srv.isOwnAccount(t.Context(), markus) {
		t.Error("not taken for the own account")
	}
	if logs := h.logs.String(); !strings.Contains(logs, "taken as it") {
		t.Errorf("not logged:\n%s", logs)
	}
}
