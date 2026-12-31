// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Tests of a call that Home Assistant executes while its answer is lost: the connection
// drops or the call times out after the request went out. The outcome is unknown, and the
// audit log, the journal and the agent say so (outcome_unknown), as the restart recovery
// does; a call that never went out is ha_unavailable.

// lostAnswerHA lets every call reach Home Assistant (it is recorded) and then loses the
// answer: it answers with answer, or without one waits for the end of the command's time
// (the CallTimeout of the gateway) and says outcome_unknown.
type lostAnswerHA struct {
	*fakeHA
	answer platform.Result
}

func (l *lostAnswerHA) carryOut(ctx context.Context, c platform.Command) platform.Result {
	if r := l.fakeHA.carryOut(ctx, c); r.Outcome != platform.OutcomeDone {
		return r
	}
	if l.answer.Outcome != "" {
		return l.answer
	}
	<-ctx.Done()
	return lostTo(ctx.Err())
}

// lostTo is the answer to a command that was sent before err ended the wait for its answer.
func lostTo(err error) platform.Result {
	return platform.Result{Outcome: platform.OutcomeUnknown, Detail: "secret detail: " + err.Error()}
}

// loseAnswers makes the gateway's calls to Home Assistant lose their answers (lostAnswerHA)
// and sets its CallTimeout; before the first call.
func (h *harness) loseAnswers(answer platform.Result, callTimeout time.Duration) {
	h.t.Helper()
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	h.gw.cfg.HA = h.adapter(&lostAnswerHA{fakeHA: h.ha, answer: answer})
	if callTimeout > 0 {
		h.gw.cfg.CallTimeout = callTimeout
	}
}

// shortCallTimeout bounds a call to Home Assistant that never answers.
const shortCallTimeout = 50 * time.Millisecond

// The ways an answer gets lost after the call went out.
var lostAnswers = map[string]struct {
	answer  platform.Result
	timeout time.Duration
}{
	"disconnected after the call was sent":      {answer: answerLost},
	"deadline exceeded after the call was sent": {answer: lostTo(context.DeadlineExceeded)},
	"no answer within the CallTimeout":          {timeout: shortCallTimeout},
}

// errLostAnswer is the agent's answer to a call whose answer was lost.
const errLostAnswer = codeFailed + ": " + approval.ErrorOutcomeUnknown

// A direct action whose answer is lost: Home Assistant got the call once, the agent hears
// "failed: outcome_unknown", the audit log says failed/outcome_unknown and no intent is
// left behind.
func TestALostAnswerToADirectActionIsOutcomeUnknown(t *testing.T) {
	for name, tc := range lostAnswers {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.loseAnswers(tc.answer, tc.timeout)
			_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			if errText != errLostAnswer {
				t.Errorf("perform_action = %q", errText)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "outcome_unknown" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if n := h.intentCount(); n != 0 {
				t.Errorf("intents = %d, want none", n)
			}
		})
	}
}

// A confirmed action whose answer is lost: executed once, the journal and the audit log
// end with failed/outcome_unknown, and approval_status says so while the result is kept
// and from the journal.
func TestALostAnswerToAConfirmedActionIsOutcomeUnknown(t *testing.T) {
	for name, tc := range lostAnswers {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.loseAnswers(tc.answer, tc.timeout)
			ref, _ := pendingUnlock(t, h, f)
			id := f.heldIDs()[0]
			f.end(id, approvedNow(h))
			out, errText := settledStatus(t, h, ref)
			if answer := statusText(out, errText); answer != errLostAnswer {
				t.Errorf("approval_status = %q", answer)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
			if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != "failed" ||
				path(e, "result", "error") != "outcome_unknown" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if r := h.journalResult(id); r["status"] != "failed" || r["error"] != "outcome_unknown" {
				t.Errorf("journal result = %v", r)
			}
			h.now.advance(resultKeep + time.Minute) // from the journal now
			if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref}); errText != errLostAnswer {
				t.Errorf("approval_status from the journal = %q", errText)
			}
		})
	}
}

// A call that never went out (no connection, the context ended before the write) is
// failed/ha_unavailable and the agent hears "failed", direct or confirmed.
func TestACallNotSentIsHAUnavailable(t *testing.T) {
	for name, failure := range map[string]platform.Result{"no connection": notConnected, "deadline before the write": notSent(context.DeadlineExceeded),
		"cancelled before the write": notSent(context.Canceled)} {
		t.Run("direct: "+name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.ha.set(func(f *fakeHA) { f.fails = failure })
			_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			if errText != codeFailed {
				t.Errorf("perform_action = %q", errText)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_unavailable" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
		})
		t.Run("confirmed: "+name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.ha.set(func(f *fakeHA) { f.fails = failure })
			ref, _ := pendingUnlock(t, h, f)
			id := f.heldIDs()[0]
			f.end(id, approvedNow(h))
			if out, errText := settledStatus(t, h, ref); statusText(out, errText) != codeFailed {
				t.Errorf("approval_status = %v, %q", out, errText)
			}
			if r := h.journalResult(id); r["status"] != "failed" || r["error"] != "ha_unavailable" {
				t.Errorf("journal result = %v", r)
			}
		})
	}
}

// giveUpHA is Home Assistant with an agent that gives up during the call: the agent's
// context ends (giveUp), and the answer is not_sent if the command was not written yet,
// outcome_unknown if it was.
type giveUpHA struct {
	*fakeHA
	giveUp func()
	answer platform.Result
}

func (g giveUpHA) carryOut(context.Context, platform.Command) platform.Result {
	g.giveUp()
	return g.answer
}

// A direct call whose agent gave up after its turn and the checks, but before it was
// written, sent nothing and Home Assistant was connected: failed/abandoned, not
// ha_unavailable, and its idempotency key is free again. Given up once it was written it
// is outcome_unknown and keeps its key. A call that found Home Assistant disconnected as
// its agent gave up was ha_unavailable before commands; the outcome of a command only says
// "not sent", so it is abandoned now (#238 step 3, S3-F4): nothing was sent either way and
// the key is free again, only the audit's error differs.
func TestACallTheAgentGaveUpBeforeItWasWrittenIsAbandoned(t *testing.T) {
	for name, tc := range map[string]struct {
		answer  platform.Result
		code    string
		keyKept bool
	}{
		"cancelled before the write": {notSent(context.Canceled), errAbandoned, false},
		"deadline before the write":  {notSent(context.DeadlineExceeded), errAbandoned, false},
		"cancelled after the write":  {lostTo(context.Canceled), approval.ErrorOutcomeUnknown, true},
		"disconnected as it gave up": {notConnected, errAbandoned, false},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			h.gw.mu.Lock()
			h.gw.cfg.HA = h.adapter(giveUpHA{fakeHA: h.ha, giveUp: cancel, answer: tc.answer})
			h.gw.mu.Unlock()
			d, err := h.gw.enforce(context.Background(), h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
			if err != nil {
				t.Fatal(err)
			}
			_, _, err = h.gw.executeOnce(ctx, h.agent, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"},
				directKey, guard{token: h.token})
			if err == nil || !strings.HasPrefix(err.Error(), codeFailed) {
				t.Errorf("executeOnce = %v", err)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != tc.code || path(e, "result", "denied_by") != nil {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if h.intentCount() != 0 {
				t.Errorf("%d intents left", h.intentCount())
			}
			if _, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now()); err != nil || kept != tc.keyKept {
				t.Errorf("key kept = %v, %v; want %v", kept, err, tc.keyKept)
			}
		})
	}
}

// An agent that hears "failed: outcome_unknown" may call again. Without a key the repeat
// is a new call and is sent (the tool description tells it to check the state first);
// with the same key it gets the earlier outcome and nothing is sent again.
func TestRepeatingADirectActionAfterALostAnswer(t *testing.T) {
	for name, key := range map[string]string{"without a key": "", "with the same key": "lights-0001"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.loseAnswers(lostAnswers["disconnected after the call was sent"].answer, 0)
			args := map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}
			if key != "" {
				args["idempotency_key"] = key
			}
			if _, errText := h.call(h.session(), "perform_action", args); errText != errLostAnswer {
				t.Errorf("call 1 = %q", errText)
			}
			_, errText := h.call(h.session(), "perform_action", args)
			sent := 2
			if key != "" {
				sent = 1
				if !strings.HasPrefix(errText, errLostAnswer+" (earlier result of ") || !strings.Contains(errText, "nothing was sent again") {
					t.Errorf("call 2 = %q", errText)
				}
			} else if errText != errLostAnswer {
				t.Errorf("call 2 = %q", errText)
			}
			if calls := h.ha.recorded(); len(calls) != sent {
				t.Errorf("Home Assistant calls = %d, want %d", len(calls), sent)
			}
		})
	}
}

// A confirmed action repeated after a lost answer: with the same key the earlier outcome
// (outcome_unknown) comes back, nobody is asked and nothing is sent; without a key the
// repeat is a new request, and the human asked again sees the device's state as it is
// now.
func TestRepeatingAConfirmedActionAfterALostAnswer(t *testing.T) {
	const key = "order-0001"
	for name, withKey := range map[string]bool{"without a key": false, "with the same key": true} {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.loseAnswers(lostAnswers["disconnected after the call was sent"].answer, 0)
			args := map[string]any{"entity_id": "lock.front_door", "action": "unlock"}
			if withKey {
				args["idempotency_key"] = key
			}
			first, errText := h.call(h.session(), "perform_action", args)
			if errText != "" || first["status"] != statusPending {
				t.Fatalf("perform_action = %v, %q", first, errText)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			if out, errText := settledStatus(t, h, first["approval_id"]); statusText(out, errText) != errLostAnswer {
				t.Fatalf("approval_status = %v, %q", out, errText)
			}

			again, errText := h.call(h.session(), "perform_action", args)
			if withKey {
				// The earlier outcome, as the journal has it.
				if !strings.HasPrefix(errText, errLostAnswer+" (earlier result of ") || !strings.Contains(errText, "nothing new was asked") {
					t.Errorf("repeat with the key = %v, %q", again, errText)
				}
				if n := len(f.requests()); n != 1 {
					t.Errorf("%d humans asked, want 1", n)
				}
				if calls := h.ha.recorded(); len(calls) != 1 {
					t.Errorf("Home Assistant calls = %d, want 1", len(calls))
				}
				return
			}
			if errText != "" || again["status"] != statusPending || again["approval_id"] == first["approval_id"] {
				t.Fatalf("repeat without a key = %v, %q", again, errText)
			}
			if n := len(f.requests()); n != 2 {
				t.Fatalf("%d humans asked, want 2", n)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			if out, errText := settledStatus(t, h, again["approval_id"]); statusText(out, errText) != errLostAnswer {
				t.Errorf("approval_status of the repeat = %v, %q", out, errText)
			}
			if calls := h.ha.recorded(); len(calls) != 2 {
				t.Errorf("Home Assistant calls = %d, want 2", len(calls))
			}
		})
	}
}

// The process ends while Home Assistant executes (SPEC-v0 sections 9 and 11.1 item 9).
// The intent of a direct action, or the journal row of a confirmed one, that the gateway
// left is recorded at the next start as failed/outcome_unknown, and nothing is sent
// again: neither by the recovery nor for a repeat with the same idempotency key. The e2e
// test TestRestartWhileAConfirmedRequestIsExecuting covers the confirmed case against a
// real Home Assistant; TestStatusAfterARestart and TestExecutionsEndedByARestartAreRecorded
// start from rows written by hand.
func TestAProcessEndingDuringTheCallLeavesOutcomeUnknown(t *testing.T) {
	t.Run("direct action", func(t *testing.T) {
		h := newHarness(t, nil)
		started, release := h.hang()
		defer release()
		done := h.turnOn("light.kitchen")
		within(t, "call to Home Assistant", started)
		if n := h.intentCount(); n != 1 {
			t.Fatalf("intents during the call = %d, want 1", n)
		}
		// The restart: the recovery runs on the same database, then a new gateway.
		if n, err := h.intents.Recover(context.Background(), h.log); err != nil || n != 1 {
			t.Fatalf("Recover = %d, %v", n, err)
		}
		h.url = h.serve(h.log)
		if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "outcome_unknown" ||
			path(e, "request", "resource", "entity_id") != "light.kitchen" {
			t.Errorf("audit entry after the restart = %s", mustJSON(e))
		}
		if n := h.intentCount(); n != 0 {
			t.Errorf("intents after the restart = %d", n)
		}
		if len(started) != 0 {
			t.Error("the call was sent again")
		}
		release()
		within(t, "the call of the ended process", done)
	})
	t.Run("confirmed action", func(t *testing.T) {
		const key = "order-restart-1"
		h, f := heldHarness(t, nil)
		started, release := h.hang()
		defer release()
		args := map[string]any{"entity_id": "lock.front_door", "action": "unlock", "idempotency_key": key}
		first, errText := h.call(h.session(), "perform_action", args)
		if errText != "" || first["status"] != statusPending {
			t.Fatalf("perform_action = %v, %q", first, errText)
		}
		id := f.heldIDs()[0]
		f.end(id, approvedNow(h))
		within(t, "call to Home Assistant", started)
		if state, _ := h.journalRow(id); state != "executing" {
			t.Fatalf("journal during the call = %s", state)
		}
		// The restart: the recovery runs on the same database, then a new gateway with a new
		// approval service.
		ended := h.gw
		if _, err := h.journal.Recover(context.Background(), h.log); err != nil {
			t.Fatal(err)
		}
		f2 := &fakeApprover{hold: true, journal: h.journal}
		h.approver = f2
		h.url = h.serve(h.log)
		if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != "failed" ||
			path(e, "result", "error") != "outcome_unknown" {
			t.Errorf("audit entry after the restart = %s", mustJSON(e))
		}
		if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": first["approval_id"]}); errText != "failed: outcome_unknown" {
			t.Errorf("approval_status after the restart = %q", errText)
		}
		_, errText = h.call(h.session(), "perform_action", args)
		if !strings.HasPrefix(errText, "failed: outcome_unknown (earlier result of ") {
			t.Errorf("repeat with the key = %q", errText)
		}
		if len(f2.requests()) != 0 || len(started) != 0 {
			t.Errorf("after the restart: %d asked, call sent again: %v", len(f2.requests()), len(started) != 0)
		}
		// The ended process must not run on after the test: its call returns, and it settles.
		release()
		if !ended.Close(promptly) {
			t.Error("the ended gateway did not settle")
		}
	})
}
