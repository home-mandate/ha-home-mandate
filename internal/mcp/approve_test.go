// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"fmt"
	"math/big"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// fakeApprover answers with result, after running during (e.g. to change the world
// while the human decides). A result with an ID enters the journal first, as
// approval.Service does. With hold, requests wait until the test ends them (end).
type fakeApprover struct {
	mu        sync.Mutex
	result    approval.Result
	err       error
	during    func()
	asked     []approval.Request
	journal   *approval.Journal
	hold      bool
	held      map[string]chan approval.Result
	cancelled []string
	stopped   bool // StopAnswers: answers are refused, as by the service
}

func (f *fakeApprover) Start(ctx context.Context, req approval.Request) (approval.Pending, error) {
	f.mu.Lock()
	f.asked = append(f.asked, req)
	during, res, err, journal, hold := f.during, f.result, f.err, f.journal, f.hold
	if res.At.Equal(answeredAt) {
		// The answer is given now: a confirmation is valid for the timeout from its answer,
		// and a slow run reaches a test minutes after answeredAt was taken.
		res.At = time.Now().UTC().Truncate(time.Second)
	}
	if hold && res.ID == "" {
		res.ID = fmt.Sprintf("%032x", len(f.asked))
	}
	f.mu.Unlock()
	expires := time.Now().Add(time.Minute)
	if journal != nil && res.ID != "" {
		if err := journal.Open(ctx, approval.Opened{ID: res.ID, Tag: "hm_request_" + res.ID, Request: req, Created: time.Now(),
			Expires: expires}); err != nil {
			return approval.Pending{}, err
		}
	}
	if during != nil {
		during()
	}
	if err != nil {
		return approval.Pending{ID: res.ID}, err
	}
	done := make(chan approval.Result, 1)
	if hold {
		f.mu.Lock()
		if f.held == nil {
			f.held = map[string]chan approval.Result{}
		}
		f.held[res.ID] = done
		f.mu.Unlock()
	} else {
		done <- res
	}
	return approval.Pending{ID: res.ID, Expires: expires, Done: done}, nil
}

// end ends the held request id with res; after StopAnswers an answer is refused.
func (f *fakeApprover) end(id string, res approval.Result) bool {
	f.mu.Lock()
	if f.stopped && res.Outcome != approval.OutcomeCancelled && res.Outcome != approval.OutcomeTimeout {
		f.mu.Unlock()
		return false
	}
	ch, ok := f.held[id]
	delete(f.held, id)
	f.mu.Unlock()
	if ok {
		res.ID = id
		ch <- res
	}
	return ok
}

func (f *fakeApprover) StopAnswers() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.stopped = true
}

func (f *fakeApprover) IsOpen(id string) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	_, ok := f.held[id]
	return ok
}

// CancelRequest withdraws a held request, as the service does for an open one.
func (f *fakeApprover) CancelRequest(id string) bool {
	f.mu.Lock()
	f.cancelled = append(f.cancelled, id)
	f.mu.Unlock()
	return f.end(id, approval.Result{Outcome: approval.OutcomeCancelled, Cause: audit.CauseWithdrawn, At: time.Now()})
}

func (f *fakeApprover) requests() []approval.Request {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]approval.Request(nil), f.asked...)
}

const approverID = "user-1" // approver of the voice assistant example

// answeredAt stands for "the fake approver answers now", by the clock the gateway checks a
// confirmation's validity against: Start replaces it with the time of the answer. A fixed
// date made every test after it fail with approval_expired once it was more than the
// validity in the past, and so did the start of the package on a slow run.
var answeredAt = time.Now().UTC().Truncate(time.Second)

func approvalHarness(t *testing.T, f *fakeApprover) *harness {
	t.Helper()
	return approvalHarnessWith(t, f, nil)
}

// approvalHarnessWith is approvalHarness with the mandate edited by edit.
func approvalHarnessWith(t *testing.T, f *fakeApprover, edit func(map[string]any)) *harness {
	t.Helper()
	h := newHarness(t, edit)
	f.journal = h.journal
	h.approver = f
	h.url = h.serve(h.log)
	return h
}

func unlock(h *harness, args map[string]any) string {
	h.t.Helper()
	call := map[string]any{"entity_id": "lock.front_door", "action": "unlock", "reason": "The parcel service is at the door"}
	for k, v := range args {
		call[k] = v
	}
	_, errText := h.call(h.session(), "perform_action", call)
	return errText
}

// E2E scenario 2 at unit level: ask → an approver confirms → executed.
func TestApprovedActionIsExecuted(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	if errText := unlock(h, nil); errText != "" {
		t.Fatalf("perform_action = %q", errText)
	}
	calls := h.ha.recorded()
	if len(calls) != 1 || calls[0].Domain != "lock" || calls[0].Service != "unlock" {
		t.Errorf("calls = %+v", calls)
	}
	reqs := f.requests()
	if len(reqs) != 1 || reqs[0].Agent != "Voice assistant" || reqs[0].Device != "lock.front_door" || reqs[0].Action != "unlock" ||
		reqs[0].Reason != "The parcel service is at the door" || len(reqs[0].Approvers) != 1 || reqs[0].Approvers[0] != approverID ||
		reqs[0].Timeout != 2*time.Minute {
		t.Errorf("asked = %+v", reqs)
	}
	e := h.lastEntry()
	if path(e, "evaluation", "decision") != "ask" || path(e, "approval", "outcome") != "approved" ||
		path(e, "approval", "by") != approverID || path(e, "result", "status") != "executed" {
		t.Errorf("audit entry = %v", e)
	}
	if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
		t.Errorf("audit log = %+v, %v", r, err)
	}
}

// E2E scenarios 3 and 4 at unit level: no execution unless approved.
func TestRefusedApprovals(t *testing.T) {
	for _, tc := range []struct {
		result  approval.Result
		err     error
		errText string
		outcome any
	}{
		{approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}, nil, "denied: approval_rejected", "rejected"},
		{approval.Result{Outcome: approval.OutcomeTimeout, At: answeredAt}, nil, "denied: approval_timeout", "timeout"},
		{approval.Result{Outcome: approval.OutcomeInvalidResponse, By: "user-2", At: answeredAt}, nil, "denied: approval_invalid", "invalid_response"},
		{approval.Result{}, approval.ErrNoApprover, "denied: no_approver", nil},
		{approval.Result{}, errors.New("database is locked"), "denied: no_approver", nil},
	} {
		h := approvalHarness(t, &fakeApprover{result: tc.result, err: tc.err})
		if errText := unlock(h, nil); errText != tc.errText {
			t.Errorf("%v %v: %q", tc.result.Outcome, tc.err, errText)
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("%v: Home Assistant called", tc.result.Outcome)
		}
		e := h.lastEntry()
		if path(e, "result", "denied_by") != "approval" || path(e, "approval", "outcome") != tc.outcome {
			t.Errorf("%v: audit entry = %v", tc.result.Outcome, e)
		}
		if tc.result.Outcome == approval.OutcomeTimeout && path(e, "approval", "by") != nil {
			t.Errorf("timeout with a responder: %v", e)
		}
	}
}

// Invalid parameters are refused before a human is bothered.
func TestParametersAreCheckedBeforeAsking(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	if errText := unlock(h, map[string]any{"params": map[string]any{"code": "1234"}}); !strings.HasPrefix(errText, "invalid_params") {
		t.Errorf("extra parameter: %q", errText)
	}
	if errText := unlock(h, map[string]any{"reason": strings.Repeat("r", maxReasonRunes+1)}); errText != "invalid_params" {
		t.Errorf("long reason: %q", errText)
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d humans asked", n)
	}
}

// What changes while the human decides is checked again before executing.
func TestChecksAfterApproval(t *testing.T) {
	approved := approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}
	for name, tc := range map[string]struct {
		during   func(h *harness)
		errText  string
		deniedBy any
		status   any
	}{
		"emergency stop": {func(h *harness) {
			_, _ = h.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('emergency_stop', 'on', '2026-10-13T12:00:00Z')`)
		}, "denied: emergency_stop", "emergency_stop", "denied"},
		"mandate revoked": {func(h *harness) {
			_ = h.mandates.Revoke(context.Background(), "m-voice-assistant", admin)
		}, "denied: mandate_changed", "mandate", "denied"},
		"mandate changed": {func(h *harness) {
			_, _ = h.mandates.Put(context.Background(), mandateDoc(h.t, h.agent.ClientID, func(d map[string]any) {
				d["limits"] = map[string]any{"max_actions_per_hour": 61}
			}), admin)
		}, "denied: mandate_changed", "mandate", "denied"},
		"Home Assistant gone": {func(h *harness) { h.ha.set(func(f *fakeHA) { f.connected = false }) },
			"unavailable", nil, "failed"},
	} {
		f := &fakeApprover{result: approved}
		h := approvalHarness(t, f)
		f.during = func() { tc.during(h) }
		if errText := unlock(h, nil); errText != tc.errText {
			t.Errorf("%s: %q", name, errText)
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("%s: Home Assistant called", name)
		}
		e := h.lastEntry()
		if path(e, "approval", "outcome") != "approved" || path(e, "result", "denied_by") != tc.deniedBy ||
			path(e, "result", "status") != tc.status {
			t.Errorf("%s: audit entry = %v", name, e)
		}
	}
}

func TestFailedCallAfterApprovalIsLogged(t *testing.T) {
	h := approvalHarness(t, &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}})
	h.ha.set(func(f *fakeHA) { f.err = hass.ErrDisconnected })
	if errText := unlock(h, nil); errText != "failed" {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "ha_unavailable" || path(e, "approval", "outcome") != "approved" {
		t.Errorf("audit entry = %v", e)
	}
}

// Without an approval service, ask stays a refusal; with one, a read is asked for too
// (issue #46).
func TestAskWithoutApprovals(t *testing.T) {
	h := newHarness(t, nil)
	if errText := unlock(h, nil); !strings.HasPrefix(errText, "approval_required") {
		t.Errorf("unlock = %q", errText)
	}
	h2 := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-read", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"read"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	h2.approver = &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h2.url = h2.serve(h2.log)
	out, errText := h2.call(h2.session(), "get_state", map[string]any{"entity_id": "light.kitchen"})
	if errText != "" || out["state"] != "off" {
		t.Errorf("get_state with read ask = %v, %q", out, errText)
	}
}

// SPEC-v0 section 11.1 item 5: a confirmation older than its timeout when the action
// would be executed has expired; nothing reaches Home Assistant.
func TestExpiredConfirmationIsNotExecuted(t *testing.T) {
	old := approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: time.Now().Add(-10 * time.Minute)}
	h := approvalHarness(t, &fakeApprover{result: old})
	if errText := unlock(h, nil); errText != "denied: approval_expired" {
		t.Errorf("expired confirmation = %q", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant called with an expired confirmation: %v", calls)
	}
	if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "denied_by") != "approval" {
		t.Errorf("audit entry = %v", e)
	}
}

func TestApprovalValidity(t *testing.T) {
	g := &Gateway{cfg: Config{ApprovalLimit: 2 * time.Minute}}
	for timeout, want := range map[time.Duration]time.Duration{
		30 * time.Second: 30 * time.Second, 0: 2 * time.Minute, time.Hour: 2 * time.Minute, -time.Second: 2 * time.Minute,
	} {
		if got := g.approvalValidity(timeout); got != want {
			t.Errorf("approvalValidity(%v) = %v, want %v", timeout, got, want)
		}
	}
}

// A request about a device the household marked as critical is a critical request: it
// only reaches devices where critical requests are on.
func TestRequestOnAMarkedDeviceIsCritical(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	h.catalog.mu.Lock()
	light := h.catalog.devices["light.kitchen"]
	light.Critical = true
	h.catalog.devices["light.kitchen"] = light
	h.catalog.mu.Unlock()
	_, _ = h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if asked := f.requests(); len(asked) != 1 || !asked[0].Critical {
		t.Errorf("requests = %+v, want one critical request", asked)
	}
	for _, tc := range []struct {
		d    pdp.Decision
		want bool
	}{
		{pdp.Decision{Resource: evaluator.Resource{Category: "lock"}, Action: "unlock"}, true},
		{pdp.Decision{Resource: evaluator.Resource{Category: "light", Critical: true}, Action: "turn_on"}, true},
		{pdp.Decision{Resource: evaluator.Resource{Category: "light", Critical: true}, Action: "read"}, false},
		{pdp.Decision{Resource: evaluator.Resource{Category: "light"}, Action: "turn_on"}, false},
	} {
		if got := criticalRequest(tc.d); got != tc.want {
			t.Errorf("criticalRequest(%+v) = %v", tc.d, got)
		}
	}
}

// An agent may have at most maxPendingAsks approval requests waiting.
func TestPendingAsksAreBounded(t *testing.T) {
	release := make(chan struct{})
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	f.during = func() { <-release }
	h := approvalHarness(t, f)
	results := make(chan string, maxPendingAsks)
	for _, id := range []string{"lock.front_door", "lock.back_door"} {
		go func() { results <- unlock(h, map[string]any{"entity_id": id}) }()
	}
	waitFor(t, func() bool { return len(f.requests()) == maxPendingAsks })
	if errText := unlock(h, map[string]any{"entity_id": "lock.garden_gate"}); !strings.HasPrefix(errText, "denied: approval_pending") {
		t.Errorf("third request = %q", errText)
	}
	close(release)
	for range maxPendingAsks {
		if r := <-results; r != "denied: approval_rejected" {
			t.Errorf("waiting request = %q", r)
		}
	}
	// The slots are free again, once the wait the refusals started is over.
	f.during = nil
	h.now.advance(cooldownMax)
	if errText := unlock(h, nil); errText != "denied: approval_rejected" {
		t.Errorf("after the others = %q", errText)
	}
}

func waitFor(t testing.TB, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testwait.Long)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// A token revoked while the human decides (e.g. after refresh token reuse) stops the
// action.
func TestRevokedTokenAfterApproval(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	f.during = func() { _, _ = h.db.Exec(`UPDATE tokens SET revoked_at = '2026-10-13T12:00:00Z'`) }
	if errText := unlock(h, nil); errText != "denied: unauthorized" {
		t.Errorf("perform_action = %q", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Error("Home Assistant called")
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "authentication" || path(e, "approval", "outcome") != "approved" {
		t.Errorf("audit entry = %v", e)
	}
}

// failingDecider loads the mandate once, then fails.
type failingDecider struct {
	Decider
	calls int
}

func (f *failingDecider) Snapshot(ctx context.Context, clientID string) (*pdp.Snapshot, error) {
	f.calls++
	snap, err := f.Decider.Snapshot(ctx, clientID)
	if f.calls > 1 {
		return snap, errors.New("database is locked")
	}
	return snap, err
}

func TestMandateUnavailableAfterApproval(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, nil)
	h.approver, h.decider = f, &failingDecider{Decider: h.pdp}
	h.url = h.serve(h.log)
	if errText := unlock(h, nil); errText != "unavailable" {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "mandate_unavailable" || len(h.ha.recorded()) != 0 {
		t.Errorf("audit entry = %v", e)
	}
}

// The human sees what will be executed: the vocabulary's names, a number with its unit.
func TestApprovalShowsTheServiceData(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-light", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"set"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	h.approver = f
	h.url = h.serve(h.log)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "set",
		"params": map[string]any{"brightness": 40}})
	if errText != "denied: approval_rejected" {
		t.Fatalf("perform_action = %q", errText)
	}
	if reqs := f.requests(); len(reqs) != 1 || len(reqs[0].Params) != 1 || reqs[0].Params["brightness"] != "40 %" {
		t.Errorf("asked = %+v", reqs)
	}
}

// Issue #108: a call of a fractional number in Home Assistant units (21.5 degrees, 2150
// hundredths) is asked and, once confirmed, executed; it was refused with
// call_fingerprint before.
func TestApprovedFractionalTemperatureIsExecuted(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-heating", "resource": map[string]any{"entity_id": "climate.living_room"},
			"actions": []any{"set_temperature"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	f.journal = h.journal
	h.approver = f
	h.url = h.serve(h.log)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature": 2150}})
	if errText != "" {
		t.Fatalf("perform_action = %q", errText)
	}
	if reqs := f.requests(); len(reqs) != 1 || reqs[0].Params["temperature"] != "21.5 °C" {
		t.Errorf("asked = %+v", reqs)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Service != "set_temperature" || calls[0].Data["temperature"] != 21.5 {
		t.Errorf("calls = %+v", calls)
	}
	if e := h.lastEntry(); path(e, "evaluation", "decision") != "ask" || path(e, "approval", "outcome") != "approved" ||
		path(e, "result", "status") != "executed" {
		t.Errorf("audit entry = %v", e)
	}
}

// Decision F2: the request says whether the action is critical (the UI channel depends
// on it) and which agent asks; the audit entry records the channel of the answer.
func TestRequestIsMarkedAndChannelRecorded(t *testing.T) {
	for _, via := range []string{approval.ViaPush, approval.ViaUI} {
		f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, Via: via, At: answeredAt}}
		h := approvalHarness(t, f)
		if errText := unlock(h, nil); errText != "" {
			t.Fatalf("%s: perform_action = %q", via, errText)
		}
		reqs := f.requests()
		if len(reqs) != 1 || !reqs[0].Critical || reqs[0].ClientID != h.agent.ClientID {
			t.Errorf("%s: asked = %+v", via, reqs)
		}
		if e := h.lastEntry(); path(e, "approval", "via") != via || path(e, "approval", "by") != approverID {
			t.Errorf("%s: audit entry = %v", via, e)
		}
		if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
			t.Errorf("%s: audit log = %+v, %v", via, r, err)
		}
	}
}

// SPEC-v0 section 11.1 item 8 and 11.3: a request ended by the emergency stop or a
// revocation before anyone answered is cancelled with its cause and the denied_by that
// matches it; nobody answered, so there is no by or via.
func TestCancelledApprovals(t *testing.T) {
	for name, tc := range map[string]struct {
		cause    string
		during   func(h *harness)
		errText  string
		deniedBy string
	}{
		"emergency stop": {audit.CauseEmergencyStop, func(h *harness) {
			_, _ = h.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('emergency_stop', 'on', '2026-10-13T12:00:00Z')`)
		}, "denied: emergency_stop", "emergency_stop"},
		"agent revoked": {audit.CauseRevoked, func(h *harness) {
			_, _ = h.db.Exec(`UPDATE tokens SET revoked_at = '2026-10-13T12:00:00Z'`)
		}, "denied: unauthorized", "authentication"},
		"only the mandate revoked": {audit.CauseRevoked, func(h *harness) {
			_ = h.mandates.Revoke(context.Background(), "m-voice-assistant", admin)
		}, "denied: revoked", "mandate"},
		"withdrawn": {audit.CauseWithdrawn, func(*harness) {}, "denied: approval_withdrawn", "approval"},
	} {
		id := strings.Repeat("c", 32)
		f := &fakeApprover{result: approval.Result{ID: id, Outcome: approval.OutcomeCancelled, Cause: tc.cause, At: answeredAt}}
		h := approvalHarness(t, f)
		f.during = func() { tc.during(h) }
		if errText := unlock(h, nil); errText != tc.errText {
			t.Errorf("%s: %q", name, errText)
		}
		if calls := h.ha.recorded(); len(calls) != 0 {
			t.Errorf("%s: Home Assistant called", name)
		}
		e := h.lastEntry()
		if path(e, "approval", "outcome") != "cancelled" || path(e, "approval", "cause") != tc.cause || path(e, "approval", "by") != nil ||
			path(e, "approval", "via") != nil || path(e, "result", "status") != "denied" || path(e, "result", "denied_by") != tc.deniedBy {
			t.Errorf("%s: audit entry = %v", name, e)
		}
		if state, outcome := h.journalRow(id); state != "ended" || outcome != "cancelled" {
			t.Errorf("%s: journal %s %s", name, state, outcome)
		}
		if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
			t.Errorf("%s: audit log = %+v, %v", name, r, err)
		}
	}
}

func (h *harness) journalRow(id string) (state, outcome string) {
	h.t.Helper()
	if err := h.db.QueryRow(`SELECT state, outcome FROM approval_journal WHERE id = ?`, id).Scan(&state, &outcome); err != nil {
		h.t.Fatal(err)
	}
	return state, outcome
}

// Every audit entry that ends an approval request carries the request's ID for the UI
// (approval.closed), whatever the outcome; it is never part of the stored entry.
func TestApprovalEntriesNameTheirRequest(t *testing.T) {
	for _, outcome := range []string{approval.OutcomeApproved, approval.OutcomeRejected, approval.OutcomeTimeout, approval.OutcomeCancelled} {
		t.Run(outcome, func(t *testing.T) {
			res := approval.Result{ID: "0123456789abcdef0123456789abcdef", Outcome: outcome, At: answeredAt}
			switch outcome {
			case approval.OutcomeApproved, approval.OutcomeRejected:
				res.By, res.Via = approverID, approval.ViaUI
			case approval.OutcomeCancelled:
				res.Cause = audit.CauseEmergencyStop
			}
			f := &fakeApprover{result: res}
			h := approvalHarness(t, f)
			var mu sync.Mutex
			var ids []string
			h.log.OnCommit(func(_ int64, e audit.Entry) {
				mu.Lock()
				defer mu.Unlock()
				ids = append(ids, e.ApprovalID)
			})
			_ = unlock(h, nil)
			mu.Lock()
			defer mu.Unlock()
			if len(ids) != 1 || ids[0] != res.ID {
				t.Errorf("approval IDs of the entries = %q", ids)
			}
			if req := f.requests(); len(req) != 1 || req[0].EntityID != "lock.front_door" {
				t.Errorf("request = %+v", req)
			}
		})
	}
}

// SPEC-v0 section 11.1 item 7: requests that lead to ask count towards the rate limit,
// whatever the human answers, so that repeated asking cannot wear the approvers down.
func TestAskRequestsCountTowardsTheRateLimit(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 2} })
	h.approver = f
	h.url = h.serve(h.log)
	s := h.session()
	for i := range 2 {
		h.now.advance(cooldownMax) // past the wait after a refusal; the limit counts real time
		if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"}); errText != "denied: approval_rejected" {
			t.Fatalf("ask %d: %q", i+1, errText)
		}
	}
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"}); errText != "rate_limited" {
		t.Errorf("third ask = %q, want rate_limited", errText)
	}
	if asked := f.requests(); len(asked) != 2 {
		t.Errorf("approvers asked %d times, want 2", len(asked))
	}
}

// Home-Mandate's own user must be known before approvers are asked: it never approves.
func TestNoApprovalRequestWithoutTheServiceUser(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	h.setHousehold("Europe/Berlin", "")
	if errText := unlock(h, nil); errText != "unavailable" {
		t.Errorf("perform_action = %q", errText)
	}
	if len(f.requests()) != 0 || len(h.ha.recorded()) != 0 {
		t.Error("asked or executed without the service user")
	}
}

// What changes while a human decides is checked again, the household's configuration
// too (lost with the connection).
func TestConfigurationLostWhileTheHumanDecides(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	f.during = func() { h.setHousehold("", "hm-service-user") }
	if errText := unlock(h, nil); errText != "unavailable" {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "timezone_unknown" || len(h.ha.recorded()) != 0 {
		t.Errorf("audit entry = %v", e)
	}
}

func (f *fakeApprover) answer(res approval.Result) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.result = res
}

// Approver fatigue: after a refusal, a timeout or an invalid answer, the agent may not ask
// again for the same device at once. The wait doubles from a minute up to an hour and ends
// with an approval; nobody is notified meanwhile, and every refusal is in the audit log.
func TestAskingAgainAfterARefusalWaits(t *testing.T) {
	rejected := approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}
	f := &fakeApprover{result: rejected}
	h := approvalHarness(t, f)
	if errText := unlock(h, nil); errText != "denied: approval_rejected" {
		t.Fatalf("first ask = %q", errText)
	}
	if errText := unlock(h, nil); !strings.HasPrefix(errText, "denied: approval_cooldown") {
		t.Errorf("asked again at once = %q", errText)
	}
	if n := len(f.requests()); n != 1 {
		t.Errorf("approvers asked %d times, want 1", n)
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "approval" || path(e, "result", "error") != "approval_cooldown" ||
		path(e, "evaluation", "decision") != "ask" || e["approval"] != nil {
		t.Errorf("audit entry = %v", e)
	}
	h.now.advance(cooldownMin)
	if errText := unlock(h, nil); errText != "denied: approval_rejected" {
		t.Fatalf("after a minute = %q", errText)
	}
	h.now.advance(cooldownMin) // the second wait is twice as long
	if errText := unlock(h, nil); !strings.HasPrefix(errText, "denied: approval_cooldown") {
		t.Errorf("a minute after the second refusal = %q", errText)
	}
	h.now.advance(cooldownMin)
	f.answer(approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: h.now.Now()})
	if errText := unlock(h, nil); errText != "" {
		t.Fatalf("after two minutes = %q", errText)
	}
	// An approval ends the waits: the next refusal waits a minute again.
	f.answer(rejected)
	_ = unlock(h, nil)
	h.now.advance(cooldownMin)
	if errText := unlock(h, nil); errText != "denied: approval_rejected" {
		t.Errorf("after an approval and a refusal = %q", errText)
	}
}

// An invalid answer starts the wait like a refusal. A single timeout does not (the human
// may just not have seen it, decision 2026-10-10): only a second timeout in a row of the
// agent for the device does, then doubling as for refusals.
func TestTimeoutsAndInvalidAnswersStartTheWait(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeInvalidResponse, By: "user-2", At: answeredAt}}
	h := approvalHarness(t, f)
	_ = unlock(h, nil)
	if errText := unlock(h, nil); !strings.HasPrefix(errText, "denied: approval_cooldown") || len(f.requests()) != 1 {
		t.Errorf("invalid answer: asked again = %q, %d requests", errText, len(f.requests()))
	}

	f = &fakeApprover{result: approval.Result{Outcome: approval.OutcomeTimeout, At: answeredAt}}
	h = approvalHarness(t, f)
	if errText := unlock(h, nil); errText != "denied: approval_timeout" {
		t.Fatalf("first = %q", errText)
	}
	if errText := unlock(h, nil); errText != "denied: approval_timeout" || len(f.requests()) != 2 {
		t.Errorf("after one timeout: %q, %d requests", errText, len(f.requests()))
	}
	if errText := unlock(h, nil); !strings.HasPrefix(errText, "denied: approval_cooldown") || len(f.requests()) != 2 {
		t.Errorf("after two timeouts: %q, %d requests", errText, len(f.requests()))
	}
}

// The timeouts in a row per agent and device, as the gateway counts them.
func TestOnlyConsecutiveTimeoutsWait(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	g := New(Config{Now: func() time.Time { return now }})
	const c, e = "agent", "lock.front_door"
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != 0 {
		t.Errorf("first timeout: %v", left)
	}
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != time.Minute {
		t.Errorf("second timeout: %v", left)
	}
	now = now.Add(time.Minute)
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != 2*time.Minute {
		t.Errorf("third timeout: %v", left)
	}
	// A refusal, then a timeout: not two timeouts in a row; the refusal's wait stands.
	g.forgive(c, e)
	g.coolDown(c, e)
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != time.Minute {
		t.Errorf("refusal then timeout: %v", left)
	}
	now = now.Add(time.Minute)
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != 2*time.Minute {
		t.Errorf("refusal, timeout, timeout: %v", left)
	}
	// An approval forgets the timeouts too.
	g.forgive(c, e)
	g.coolDownAfterTimeout(c, e)
	if left := g.cooling(c, e); left != 0 {
		t.Errorf("after an approval: %v", left)
	}
}

// The refusal says when the agent may ask again, in the text and structured.
func TestTheCooldownSaysWhenToAskAgain(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	h := approvalHarness(t, f)
	_ = unlock(h, nil)
	h.now.advance(20 * time.Second)
	res, err := h.session().CallTool(context.Background(), &sdk.CallToolParams{Name: "perform_action",
		Arguments: map[string]any{"entity_id": "lock.front_door", "action": "unlock"}})
	if err != nil || !res.IsError {
		t.Fatalf("result = %+v, %v", res, err)
	}
	text := res.Content[0].(*sdk.TextContent).Text
	out, _ := res.StructuredContent.(map[string]any)
	at := h.now.Now().Add(40 * time.Second).UTC().Format(time.RFC3339)
	if !strings.HasPrefix(text, "denied: approval_cooldown: you may ask again for this device at "+at+" (in 40 s)") ||
		!strings.Contains(text, "refused without notifying anyone") || out["retry_after"] != float64(40) || out["retry_at"] != at ||
		out["status"] != "denied" {
		t.Errorf("text %q, structured %v", text, out)
	}
}

// Nobody was bothered when no approver could be reached: the agent may ask again.
func TestNoApproverStartsNoWait(t *testing.T) {
	f := &fakeApprover{err: approval.ErrNoApprover}
	h := approvalHarness(t, f)
	for i := range 2 {
		if errText := unlock(h, nil); errText != "denied: no_approver" {
			t.Errorf("ask %d = %q", i+1, errText)
		}
	}
}

// The wait is per device: a refusal for the lock does not block a request for a light.
func TestTheWaitIsPerDevice(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-light", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"turn_on"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	h.approver = f
	h.url = h.serve(h.log)
	_ = unlock(h, nil)
	if _, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "denied: approval_rejected" {
		t.Errorf("light after a refused unlock = %q", errText)
	}
}

func TestTheWaitGrowsUpToAnHour(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	g := New(Config{Now: func() time.Time { return now }})
	var waits []time.Duration
	for range 9 {
		g.coolDown("agent", "lock.front_door")
		waits = append(waits, g.cooling("agent", "lock.front_door"))
		now = now.Add(waits[len(waits)-1])
		if left := g.cooling("agent", "lock.front_door"); left != 0 {
			t.Fatalf("still cooling %v after the wait", left)
		}
	}
	want := []time.Duration{time.Minute, 2 * time.Minute, 4 * time.Minute, 8 * time.Minute, 16 * time.Minute, 32 * time.Minute, time.Hour, time.Hour, time.Hour}
	if !slices.Equal(waits, want) {
		t.Errorf("waits = %v, want %v", waits, want)
	}
	if g.cooling("other-agent", "lock.front_door") != 0 || g.cooling("agent", "lock.back_door") != 0 {
		t.Error("the wait applies to another agent or device")
	}
	// After a quiet hour beyond the last wait, the next refusal waits a minute again, and
	// the entry is gone.
	now = now.Add(cooldownMax)
	g.coolDown("agent", "lock.front_door")
	if left := g.cooling("agent", "lock.front_door"); left != time.Minute {
		t.Errorf("after a quiet hour: %v", left)
	}
	g.forgive("agent", "lock.front_door")
	if left := g.cooling("agent", "lock.front_door"); left != 0 || len(g.cooldowns) != 0 {
		t.Errorf("after an approval: %v, %d entries", left, len(g.cooldowns))
	}
}

// Arming the alarm sends no service data: the mode is part of the service. The human
// sees it all the same. An agent that names no mode is refused before anyone is asked
// (spec #84: mode is required).
func TestApprovalShowsTheAlarmMode(t *testing.T) {
	for mode, want := range map[string]string{"night": "night", "home": "home", "vacation": "vacation", "": ""} {
		f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
		h := newHarness(t, func(d map[string]any) {
			d["rules"] = append([]any{map[string]any{"id": "r-ask-arm", "resource": map[string]any{"category": "alarm"},
				"actions": []any{"arm"}, "decision": "ask"}}, d["rules"].([]any)...)
		})
		h.approver = f
		h.url = h.serve(h.log)
		// Disarmed: arming is not already done (SPEC-v0 section 11.1 item 10).
		dev := h.catalog.devices["alarm_control_panel.home"]
		dev.State = "disarmed"
		h.catalog.devices["alarm_control_panel.home"] = dev
		args := map[string]any{"entity_id": "alarm_control_panel.home", "action": "arm"}
		if mode != "" {
			args["params"] = map[string]any{"mode": mode}
		}
		_, errText := h.call(h.session(), "perform_action", args)
		if want == "" {
			if errText != "invalid_params: mode is required" || len(f.requests()) != 0 || len(h.ha.recorded()) != 0 {
				t.Errorf("without a mode: %q, asked %d, calls %d", errText, len(f.requests()), len(h.ha.recorded()))
			}
			continue
		}
		if errText != "" {
			t.Fatalf("%q: perform_action = %q", mode, errText)
		}
		if reqs := f.requests(); len(reqs) != 1 || len(reqs[0].Params) != 1 || reqs[0].Params["mode"] != want {
			t.Errorf("%q: asked = %+v", mode, reqs)
		}
		if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Service != "alarm_arm_"+want || calls[0].Data != nil {
			t.Errorf("%q: calls = %+v", mode, calls)
		}
	}
}

// Waits of a quiet hour are forgotten, so devices never asked about again do not stay in
// memory.
func TestCooldownsOfAQuietHourAreForgotten(t *testing.T) {
	now := time.Date(2026, 10, 9, 12, 0, 0, 0, time.UTC)
	g := &Gateway{cfg: Config{Now: func() time.Time { return now }}, cooldowns: map[string]cooldown{}}
	g.coolDown("agent", "lock.front_door")
	now = now.Add(cooldownMin + cooldownMax)
	g.coolDown("agent", "cover.garage")
	if _, ok := g.cooldowns[cooldownKey("agent", "lock.front_door")]; ok || len(g.cooldowns) != 1 {
		t.Errorf("cooldowns = %v", g.cooldowns)
	}
}

// The human sees the parameters by the vocabulary's names, each number as a person reads it
// with its unit, from the integer steps exactly (S4-F4): no float noise, no trailing zeros.
func TestShownParams(t *testing.T) {
	for name, tc := range map[string]struct {
		call plannedCall
		want map[string]any
	}{
		"arm": {plannedCall{Category: "alarm", Action: "arm", Params: map[string]any{"mode": "night"}}, map[string]any{"mode": "night"}},
		"temperature": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature": int64(2150)}},
			map[string]any{"temperature": "21.5 °C"}},
		"whole degrees": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature": int64(2100)}},
			map[string]any{"temperature": "21 °C"}},
		"hundredths": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature": int64(2105)}},
			map[string]any{"temperature": "21.05 °C"}},
		"below zero": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature": int64(-5)}},
			map[string]any{"temperature": "-0.05 °C"}},
		"below zero, tenths": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature": int64(-1250)}},
			map[string]any{"temperature": "-12.5 °C"}},
		"Fahrenheit": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature_f": int64(7000)}},
			map[string]any{"temperature_f": "70 °F"}},
		"range": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2550)}},
			map[string]any{"temperature_low": "18 °C", "temperature_high": "25.5 °C"}},
		"range in Fahrenheit": {plannedCall{Category: "climate", Action: "set_temperature", Params: map[string]any{"temperature_low_f": int64(6401), "temperature_high_f": int64(7210)}},
			map[string]any{"temperature_low_f": "64.01 °F", "temperature_high_f": "72.1 °F"}},
		"brightness and colour": {plannedCall{Category: "light", Action: "set", Params: map[string]any{"brightness": int64(40), "color_temp_kelvin": int64(3000)}},
			map[string]any{"brightness": "40 %", "color_temp_kelvin": "3000 K"}},
		"volume":   {plannedCall{Category: "media", Action: "set_volume", Params: map[string]any{"volume": int64(33)}}, map[string]any{"volume": "33 %"}},
		"position": {plannedCall{Category: "cover", Action: "set_position", Params: map[string]any{"position": int64(50)}}, map[string]any{"position": "50 %"}},
		"mode":     {plannedCall{Category: "climate", Action: "set_mode", Params: map[string]any{"mode": "auto"}}, map[string]any{"mode": "auto"}},
		"a number the action does not declare": {plannedCall{Category: "light", Action: "turn_on", Params: map[string]any{"x": int64(7)}},
			map[string]any{"x": int64(7)}},
		"none": {plannedCall{Category: "light", Action: "turn_on"}, nil},
	} {
		if got := shownParams(tc.call); !reflect.DeepEqual(got, tc.want) {
			t.Errorf("%s: shownParams = %v, want %v", name, got, tc.want)
		}
	}
}

// hundredths writes every number of hundredths exactly: for each, the text read back as a
// decimal is the number again.
func TestHundredthsAreExact(t *testing.T) {
	for _, n := range []int64{0, 1, -1, 9, 10, 99, 100, 101, 110, 2150, -2150, 2105, 1999, maxExactInteger, -maxExactInteger} {
		got := hundredths(n)
		r, ok := new(big.Rat).SetString(got)
		if !ok || r.Cmp(big.NewRat(n, 100)) != 0 || strings.HasSuffix(got, "0") && strings.Contains(got, ".") || strings.HasSuffix(got, ".") ||
			strings.HasPrefix(got, "-") != (n < 0) {
			t.Errorf("hundredths(%d) = %q", n, got)
		}
	}
}
