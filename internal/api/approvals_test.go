// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
)

func findOpen(list []wireApprovalRequest, id string) (wireApprovalRequest, bool) {
	for _, r := range list {
		if r.ID == id {
			return r, true
		}
	}
	return wireApprovalRequest{}, false
}

// The card shows the service data and the reason cleaned like the push (S1); every
// administrator sees open requests, can_answer only who may answer here now (F2).
func TestOpenApprovals(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true, UICritical: true})
	h.putApprover(approval.Approver{UserID: annaID, UI: true})
	id, _ := h.ask(unlockRequest(adminID, annaID))
	var got wireApprovals
	h.ok(http.MethodGet, "/api/approvals", nil, &got)
	req, ok := findOpen(got.Open, id)
	if !ok {
		t.Fatalf("open = %+v", got.Open)
	}
	if req.Agent.DisplayName != "Voice <b>" || req.EntityID != "lock.front_door" || req.DeviceName != "Haustür" || *req.Area != "hall" ||
		req.Action != "unlock" || !req.Critical || req.Reason == nil || strings.Contains(*req.Reason, "://") ||
		strings.ContainsAny(*req.Reason, "[]()") || len(req.Params) != 1 || req.Params[0] != (wireParam{"code", "1234"}) ||
		strings.Join(req.Recipients, ",") != "Markus" || !req.CanAnswer || req.ExpiresAt <= req.CreatedAt ||
		req.State == nil || *req.State != "locked" {
		t.Errorf("request = %+v", req)
	}
	// Anna has no UI for critical actions: not reached, she sees it but cannot answer here.
	h.ok(http.MethodGet, "/api/approvals", nil, &got, as(annaID))
	if req, _ := findOpen(got.Open, id); req.CanAnswer {
		t.Error("Anna may answer a critical request in the UI")
	}
	if len(got.History) != 0 {
		t.Errorf("history = %+v", got.History)
	}
}

// A deny that audit mode does not enforce but that requires a confirmation: the card says
// that the mandate would deny it, and by which rule (SPEC-v0 section 11.1 item 2), cleaned
// like the push. A plain request has none.
func TestOpenApprovalSaysTheMandateWouldDeny(t *testing.T) {
	for rule, want := range map[string]*string{"r-no-kitchen<b>": ptr("r-no-kitchen b"), "": nil} {
		h := newHarness(t)
		h.putApprover(approval.Approver{UserID: annaID, UI: true})
		req := lightRequest(annaID)
		req.WouldDenyRule = rule
		id, _ := h.ask(req)
		var got wireApprovals
		h.ok(http.MethodGet, "/api/approvals", nil, &got)
		open, ok := findOpen(got.Open, id)
		if !ok || (open.WouldDenyRule == nil) != (want == nil) || (want != nil && *open.WouldDenyRule != *want) {
			t.Errorf("%q: request = %+v", rule, open)
		}
	}
}

// Combination table: who may answer in the UI (F2), as the server reports it and as it
// enforces it on the answer. The request stays open after every refusal.
func TestAnswerCombinations(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ap       *approval.Approver
		user     string
		critical bool
		want     bool
	}{
		{"approver with UI", &approval.Approver{UserID: annaID, UI: true}, annaID, false, true},
		{"UI, critical without ui_critical", &approval.Approver{UserID: annaID, UI: true}, annaID, true, false},
		{"UI and ui_critical, critical", &approval.Approver{UserID: annaID, UI: true, UICritical: true}, annaID, true, true},
		{"device only", &approval.Approver{UserID: annaID, Devices: []approval.Device{{Channel: phone("mobile_app_pixel_9"), Critical: true}}}, annaID, false, false},
		{"not an approver of it", &approval.Approver{UserID: annaID, UI: true}, adminID, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			h.putApprover(*tc.ap)
			// A second approver on a phone, so that every request reaches someone.
			h.putApprover(approval.Approver{UserID: guestID, Devices: []approval.Device{{Channel: phone("mobile_app_old_phone"), Critical: true}}})
			if tc.user == adminID { // an administrator with the UI, but no approver of this request
				h.putApprover(approval.Approver{UserID: adminID, UI: true, UICritical: true})
			}
			req := lightRequest(annaID, guestID)
			if tc.critical {
				req = unlockRequest(annaID, guestID)
			}
			id, done := h.ask(req)
			var got wireApprovals
			h.ok(http.MethodGet, "/api/approvals", nil, &got, as(tc.user))
			if r, _ := findOpen(got.Open, id); r.CanAnswer != tc.want {
				t.Errorf("can_answer = %v, want %v", r.CanAnswer, tc.want)
			}
			r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}, as(tc.user))
			if !tc.want {
				if r.errCode() != codeNotFound {
					t.Errorf("answer = %d %s", r.code, r.body)
				}
				if _, open := findOpen(h.openFor(tc.user), id); !open {
					t.Error("refused answer ended the request")
				}
				h.approvals.CancelAll()
				<-done
				return
			}
			var entry wireHistoryEntry
			r.json(t, &entry)
			if r.code != http.StatusOK || entry.Outcome != "approved" || entry.Via != "ui" || entry.ByName == nil || *entry.ByName != "Anna" ||
				entry.Seq == 0 || entry.EntityID != req.EntityID {
				t.Errorf("answer = %d %+v", r.code, entry)
			}
			if res := <-done; res.Outcome != approval.OutcomeApproved || res.By != annaID || res.Via != approval.ViaUI {
				t.Errorf("result = %+v", res)
			}
		})
	}
}

func (h *harness) openFor(user string) []wireApprovalRequest {
	var got wireApprovals
	h.ok(http.MethodGet, "/api/approvals", nil, &got, as(user))
	return got.Open
}

// Negative catalog: unknown, guessed or malformed IDs and the nonce look alike (not_found).
func TestAnswerRefusals(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true})
	id, done := h.ask(lightRequest(adminID))
	for _, bad := range []string{"0123456789abcdef0123456789abcdef", id[:31], id + "0", strings.ToUpper(id), "x"} {
		if r := h.do(http.MethodPost, "/api/approvals/"+bad+"/answer", map[string]any{"approve": false}); r.errCode() != codeNotFound {
			t.Errorf("answer %q = %d", bad, r.code)
		}
	}
	if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{}); r.field() != "/approve" {
		t.Errorf("no decision = %d %s", r.code, r.body)
	}
	if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": false}, header("X-HM-CSRF", "")); r.errCode() != codeCSRF {
		t.Errorf("without CSRF = %d", r.code)
	}
	// Rejecting answers with the closed request.
	var entry wireHistoryEntry
	h.ok(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": false}, &entry)
	if entry.Outcome != "rejected" || entry.Via != "ui" {
		t.Errorf("rejected = %+v", entry)
	}
	<-done
	// Answered: a second answer finds nothing.
	if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}); r.errCode() != codeNotFound {
		t.Errorf("second answer = %d", r.code)
	}
	limited := false
	for range answerLimit {
		if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}); r.errCode() == codeRateLimited {
			limited = r.header.Get("Retry-After") != ""
			break
		}
	}
	if !limited {
		t.Error("answers are not limited")
	}
}

// When the outcome is not written in time (the action is still running), the answer
// says "unavailable": it counted, the history will show the outcome.
func TestAnswerWithoutAuditEntryInTime(t *testing.T) {
	h := newHarness(t)
	old := answerWait
	answerWait = 50 * time.Millisecond
	defer func() { answerWait = old }()
	h.putApprover(approval.Approver{UserID: adminID, UI: true})
	h.log.OnCommit(nil) // nobody reports the entry
	id, done := h.ask(lightRequest(adminID))
	if r := h.do(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": true}); r.errCode() != codeUnavailable {
		t.Errorf("answer = %d %s", r.code, r.body)
	}
	if res := <-done; res.Outcome != approval.OutcomeApproved {
		t.Errorf("the answer did not count: %+v", res)
	}
}

// The history: endings with an answer, cancelled ones with their cause (SPEC-v0 section
// 11.1 item 8), and the two of decision F1 that older logs hold without an approval,
// shown as cancelled with the cause they stand for.
func TestApprovalHistory(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	at := testStart.Add(-time.Minute)
	ask := func(result audit.Result, appr *audit.Approval) {
		e := audit.Entry{Event: audit.EventDecision, Agent: &audit.Agent{ClientID: "hm-client:voice-1", DisplayName: "Voice"},
			Request:    &audit.Request{Time: at.Add(-30 * time.Second), Resource: audit.Resource{EntityID: "lock.front_door"}, Action: "unlock"},
			Mandate:    &audit.Mandate{ID: "m-voice", Digest: "sha256:" + strings.Repeat("a", 64)},
			Evaluation: &audit.Evaluation{Decision: "ask", Reason: "rule", RuleID: ptr("r-locks"), ApprovalTimeout: "PT2M"}, Result: &result, Approval: appr}
		if _, err := h.log.Append(ctx, e); err != nil {
			t.Fatal(err)
		}
	}
	cancelled := func(cause string) *audit.Approval {
		return &audit.Approval{Outcome: audit.OutcomeCancelled, Cause: cause, At: at}
	}
	ask(audit.Result{Status: audit.StatusExecuted}, &audit.Approval{Outcome: "approved", By: adminID, Via: "push", At: at})
	ask(audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, &audit.Approval{Outcome: "timeout", At: at})
	ask(audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}, nil)
	ask(audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAuthentication}, nil)
	ask(audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}, cancelled(audit.CauseInterrupted))
	ask(audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}, cancelled(audit.CauseRevoked))
	ask(audit.Result{Status: audit.StatusFailed, Error: "outcome_unknown"}, &audit.Approval{Outcome: "approved", By: adminID, Via: "ui", At: at})
	var got wireApprovals
	h.ok(http.MethodGet, "/api/approvals", nil, &got)
	if len(got.History) != 7 {
		t.Fatalf("history = %+v", got.History)
	}
	want := []struct{ outcome, cause string }{{"approved", ""}, {"cancelled", "revoked"}, {"cancelled", "interrupted"},
		{"cancelled", "revoked"}, {"cancelled", "emergency_stop"}, {"timeout", ""}, {"approved", ""}}
	for i, e := range got.History {
		if e.Outcome != want[i].outcome || e.Cause != want[i].cause || e.DeviceName != "Haustür" || e.CreatedAt != "2026-10-03T09:58:30.000Z" {
			t.Errorf("history[%d] = %+v", i, e)
		}
	}
	if a := got.History[6]; *a.ByName != "Markus" || a.Via != "push" || a.AnsweredAt != "2026-10-03T09:59:00.000Z" {
		t.Errorf("approved = %+v", a)
	}
	if e := got.History[2]; e.ByName != nil || e.Via != "" || e.AnsweredAt != "2026-10-03T09:59:00.000Z" {
		t.Errorf("interrupted = %+v", e)
	}
	if got.History[4].ByName != nil || got.History[4].Via != "" {
		t.Errorf("emergency stop = %+v", got.History[4])
	}
	// The result is part of the history: an approval whose execution has an unknown outcome
	// says so.
	if e := got.History[0]; e.Error != "outcome_unknown" {
		t.Errorf("outcome unknown = %+v", e)
	}
	// A device that is gone from the catalog shows its entity ID.
	h.cat.devices = nil
	h.ok(http.MethodGet, "/api/approvals", nil, &got)
	if got.History[0].DeviceName != "lock.front_door" {
		t.Errorf("device name = %q", got.History[0].DeviceName)
	}
}

// Cause and error reach the UI only from the known sets; anything else (a log written by
// another version, or changed in the database) is shown as a generic value.
func TestHistoryShowsOnlyKnownCausesAndErrors(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	for _, tc := range []struct {
		entry      string
		cause, err string
	}{
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"cancelled","cause":"interrupted"},"result":{"status":"denied"}}`, "interrupted", ""},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"cancelled","cause":"<b>later</b>"},"result":{"status":"denied"}}`, "", ""},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"outcome_unknown"}}`, "", "outcome_unknown"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"\u202e"}}`, "", "other"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"already_in_state"}}`, "", "already_in_state"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"state_changed"}}`, "", "state_changed"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"device_busy"}}`, "", "device_busy"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"token_unchecked"}}`, "", "token_unchecked"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"not_found"}}`, "", "not_found"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"abandoned"}}`, "", "abandoned"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"failed","error":"temperature_unit_changed"}}`, "", "temperature_unit_changed"},
		// Approved, but refused before the call (issue #263): the reason, never just "approved".
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"executed"}}`, "", ""},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"approval","error":"approval_stale"}}`, "", "approval_stale"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"approval"}}`, "", "approval_expired"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"mandate"}}`, "", "mandate_changed"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"emergency_stop"}}`, "", "emergency_stop"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"authentication"}}`, "", "unauthorized"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"audit","error":"log_unwritable"}}`, "", "log_unwritable"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"approval","error":"<b>new</b>"}}`, "", "other"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"denied","denied_by":"rate_limit"}}`, "", "other"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{"status":"later"}}`, "", "other"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"approved"},"result":{}}`, "", "other"},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"rejected"},"result":{"status":"denied","denied_by":"approval"}}`, "", ""},
		{`{"request":{"time":"2026-10-03T09:58:30Z"},"approval":{"outcome":"timeout"},"result":{"status":"denied","denied_by":"approval"}}`, "", ""},
	} {
		got, err := h.srv.historyEntry(ctx, 1, testStart, json.RawMessage(tc.entry))
		if err != nil || got.Cause != tc.cause || got.Error != tc.err {
			t.Errorf("%s: %+v, %v", tc.entry, got, err)
		}
	}
}

func TestAuditCommittedIgnoresOtherEntries(t *testing.T) {
	h := newHarness(t)
	h.srv.AuditCommitted(1, audit.Entry{Event: audit.EventAgentRegistered})
	// A history entry that cannot be built (no request) is not announced.
	h.srv.AuditCommitted(2, audit.Entry{Event: audit.EventDecision, ApprovalID: "x"})
}

// A request's page (issue #53): its approvers see what is to be confirmed; anyone else,
// an unknown ID and a malformed one get the same answer; once it is answered everyone
// sees only the outcome; only administrators reach the page at all (issue #92 later).
func TestApprovalPage(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true, UICritical: true})
	id, done := h.ask(unlockRequest(adminID))
	var page wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &page)
	if page.Status != pageOpen || page.Request == nil || page.Request.ID != id || page.Request.EntityID != "lock.front_door" ||
		!page.Request.CanAnswer || page.Outcome != "" {
		t.Errorf("approver = %+v", page)
	}
	unavailable := wireApprovalPage{Status: pageUnavailable}
	for _, tc := range []struct {
		name, user, id string
	}{
		{"not an approver", annaID, id},
		{"unknown", adminID, strings.Repeat("0", 32)},
		{"malformed", adminID, "0123456789ABCDEF0123456789ABCDEF"},
		{"short", adminID, id[:31]},
	} {
		var got wireApprovalPage
		h.ok(http.MethodGet, "/api/approvals/"+tc.id, nil, &got, as(tc.user))
		if got != unavailable {
			t.Errorf("%s = %+v", tc.name, got)
		}
	}
	if r := h.do(http.MethodGet, "/api/approvals/"+id, nil, as(guestID)); r.errCode() != codeForbidden {
		t.Errorf("no administrator = %d", r.code)
	}
	h.ok(http.MethodPost, "/api/approvals/"+id+"/answer", map[string]any{"approve": false}, nil)
	<-done
	// Not in the journal yet (or deleted after a day): nothing to show.
	var got wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got)
	if got != unavailable {
		t.Errorf("ended, not in the journal = %+v", got)
	}
	h.closed.set(id, approval.Closed{Outcome: approval.OutcomeRejected})
	for _, user := range []string{adminID, annaID} {
		var got wireApprovalPage
		h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got, as(user))
		if got != (wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeRejected}) {
			t.Errorf("ended, seen by %s = %+v", user, got)
		}
	}
}

// The page says when an approved request was not executed, and why (issue #263): while the
// confirmation executes it says so, and only an executed one has neither.
func TestApprovalPageAfterAnApproval(t *testing.T) {
	h := newHarness(t)
	id := strings.Repeat("a", 32)
	for _, tc := range []struct {
		name   string
		closed approval.Closed
		want   wireApprovalPage
	}{
		{"executing", approval.Closed{Outcome: approval.OutcomeApproved, Executing: true}, wireApprovalPage{Executing: true}},
		{"executed", approval.Closed{Outcome: approval.OutcomeApproved, Result: audit.Result{Status: audit.StatusExecuted}}, wireApprovalPage{}},
		{"stale", approval.Closed{Outcome: approval.OutcomeApproved, Result: audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval, Error: "approval_stale"}},
			wireApprovalPage{Error: "approval_stale"}},
		{"mandate", approval.Closed{Outcome: approval.OutcomeApproved, Result: audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}},
			wireApprovalPage{Error: "mandate_changed"}},
		{"failed", approval.Closed{Outcome: approval.OutcomeApproved, Result: audit.Result{Status: audit.StatusFailed, Error: "device_busy"}},
			wireApprovalPage{Error: "device_busy"}},
		{"no result", approval.Closed{Outcome: approval.OutcomeApproved}, wireApprovalPage{Error: "other"}},
	} {
		h.closed.set(id, tc.closed)
		tc.want.Status, tc.want.Outcome = pageClosed, approval.OutcomeApproved
		var got wireApprovalPage
		h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got)
		if got != tc.want {
			t.Errorf("%s = %+v, want %+v", tc.name, got, tc.want)
		}
	}
	// A refused request has no error of its own: it was never to be executed.
	h.closed.set(id, approval.Closed{Outcome: approval.OutcomeRejected, Result: audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval}})
	var got wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got)
	if got != (wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeRejected}) {
		t.Errorf("rejected = %+v", got)
	}
}

// An approver withdrawn while the request is open (removed from the approvers) no longer
// sees it, though the mandate still names them.
func TestApprovalPageAfterWithdrawal(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true, UICritical: true})
	h.putApprover(approval.Approver{UserID: annaID, UI: true, UICritical: true})
	id, _ := h.ask(unlockRequest(adminID, annaID))
	var got wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got, as(annaID))
	if got.Status != pageOpen {
		t.Fatalf("before = %+v", got)
	}
	if n := h.approvals.Withdraw(annaID); n != 1 {
		t.Fatalf("withdrawn from %d", n)
	}
	var after wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &after, as(annaID))
	if after != (wireApprovalPage{Status: pageUnavailable}) {
		t.Errorf("after = %+v", after)
	}
}

// The journal comes first: a request it has closed shows its outcome even while the
// service still lists it.
func TestApprovalPageJournalFirst(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true})
	id, _ := h.ask(lightRequest(adminID))
	h.closed.set(id, approval.Closed{Outcome: approval.OutcomeApproved, Executing: true})
	var got wireApprovalPage
	h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got)
	if got != (wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeApproved, Executing: true}) {
		t.Errorf("page = %+v", got)
	}
}

// The page passes on only known outcomes and causes; a cause only with cancelled; a
// journal it cannot read is an error, never "unavailable".
func TestApprovalPageShowsOnlyKnownOutcomes(t *testing.T) {
	h := newHarness(t)
	id := strings.Repeat("a", 32)
	for name, tc := range map[string]struct {
		in   approval.Closed
		want wireApprovalPage
	}{
		"withdrawn":               {approval.Closed{Outcome: approval.OutcomeCancelled, Cause: audit.CauseWithdrawn}, wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeCancelled, Cause: audit.CauseWithdrawn}},
		"unknown cause":           {approval.Closed{Outcome: approval.OutcomeCancelled, Cause: "<b>"}, wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeCancelled}},
		"cause without cancelled": {approval.Closed{Outcome: approval.OutcomeTimeout, Cause: audit.CauseRevoked}, wireApprovalPage{Status: pageClosed, Outcome: approval.OutcomeTimeout}},
		"unknown outcome":         {approval.Closed{Outcome: "maybe"}, wireApprovalPage{Status: pageUnavailable}},
	} {
		h.closed.set(id, tc.in)
		var got wireApprovalPage
		h.ok(http.MethodGet, "/api/approvals/"+id, nil, &got)
		if got != tc.want {
			t.Errorf("%s = %+v", name, got)
		}
	}
	h.closed.err = approval.ErrJournal
	if r := h.do(http.MethodGet, "/api/approvals/"+id, nil); r.errCode() != codeInternal {
		t.Errorf("journal unreadable = %d %s", r.code, r.body)
	}
}

// A page that stops waiting for an approval request is forgotten alone: another page
// waiting for the same request still gets the outcome, and once nobody waits, the
// request is forgotten.
func TestWaitersForgetOnlyTheOneRemoved(t *testing.T) {
	w := newWaiters()
	gone, staying := w.add("r-1"), w.add("r-1")
	w.remove("r-1", gone)
	w.done("r-1", wireHistoryEntry{})
	select {
	case <-staying:
	default:
		t.Error("the remaining waiter got no outcome")
	}
	select {
	case <-gone:
		t.Error("the removed waiter got the outcome")
	default:
	}
	w.remove("r-1", staying)
	if n := len(w.byID); n != 0 {
		t.Errorf("%d requests remembered with nobody waiting", n)
	}
}
