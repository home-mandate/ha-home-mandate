// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/ha"
)

// Tests of a call that Home Assistant executes while its answer is lost: the connection
// drops or the call times out after the request went out. They pin what the gateway does
// today, before its core moves out of this repository (step 0b).
//
// Known gap (0c): today every ha.ErrDisconnected and context.DeadlineExceeded of the call
// is recorded as failed/ha_unavailable (execute, gateway.go), whether or not the call
// reached Home Assistant, and the agent is told "failed"; a timeout or disconnect after
// the call was sent should be recorded and reported as outcome_unknown, as the restart
// recovery does.

// lostAnswerHA lets every call reach Home Assistant (it is recorded) and then loses the
// answer: it returns err, or with err nil waits for the end of the call's context and
// returns its error (the CallTimeout of the gateway).
type lostAnswerHA struct {
	*fakeHA
	err error
}

func (l *lostAnswerHA) CallService(ctx context.Context, call ha.ServiceCall) error {
	if err := l.fakeHA.CallService(ctx, call); err != nil {
		return err
	}
	if l.err != nil {
		return l.err
	}
	<-ctx.Done()
	return ctx.Err()
}

// loseAnswers makes the gateway's calls to Home Assistant lose their answers (lostAnswerHA)
// and sets its CallTimeout; before the first call.
func (h *harness) loseAnswers(err error, callTimeout time.Duration) {
	h.t.Helper()
	h.gw.mu.Lock()
	defer h.gw.mu.Unlock()
	h.gw.cfg.HA = &lostAnswerHA{fakeHA: h.ha, err: err}
	if callTimeout > 0 {
		h.gw.cfg.CallTimeout = callTimeout
	}
}

// shortCallTimeout bounds a call to Home Assistant that never answers.
const shortCallTimeout = 50 * time.Millisecond

// The ways an answer gets lost after the call went out.
var lostAnswers = map[string]struct {
	err     error
	timeout time.Duration
}{
	"disconnected after the call was sent":      {err: ha.ErrDisconnected},
	"deadline exceeded after the call was sent": {err: context.DeadlineExceeded},
	"no answer within the CallTimeout":          {timeout: shortCallTimeout},
}

// A direct action whose answer is lost: Home Assistant got the call once, the agent hears
// "failed", the audit log says failed/ha_unavailable and no intent is left behind.
func TestALostAnswerToADirectActionIsRecordedAsFailed(t *testing.T) {
	for name, tc := range lostAnswers {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.loseAnswers(tc.err, tc.timeout)
			_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			// Known gap (0c): today "failed" and failed/ha_unavailable; it should be
			// outcome_unknown, since the call reached Home Assistant.
			if errText != codeFailed {
				t.Errorf("perform_action = %q", errText)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_unavailable" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if n := h.intentCount(); n != 0 {
				t.Errorf("intents = %d, want none", n)
			}
		})
	}
}

// A confirmed action whose answer is lost: executed once, the journal ends with
// failed/ha_unavailable, approval_status says "failed" while the result is kept and
// "unavailable" from the journal.
func TestALostAnswerToAConfirmedActionIsRecordedAsFailed(t *testing.T) {
	for name, tc := range lostAnswers {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.loseAnswers(tc.err, tc.timeout)
			ref, _ := pendingUnlock(t, h, f)
			id := f.heldIDs()[0]
			f.end(id, approvedNow(h))
			out, errText := settledStatus(t, h, ref)
			// Known gap (0c): today "failed", the journal and the audit log say
			// failed/ha_unavailable, and from the journal the agent hears "unavailable" as if
			// nothing had been sent (journalResult); all three should say outcome_unknown.
			if answer := statusText(out, errText); answer != codeFailed {
				t.Errorf("approval_status = %q", answer)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
			if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != "failed" ||
				path(e, "result", "error") != "ha_unavailable" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if r := h.journalResult(id); r["status"] != "failed" || r["error"] != "ha_unavailable" {
				t.Errorf("journal result = %v", r)
			}
			h.now.advance(resultKeep + time.Minute) // from the journal now
			if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref}); errText != codeUnavailable {
				t.Errorf("approval_status from the journal = %q", errText)
			}
		})
	}
}

// An agent that hears "failed" after a lost answer may call again. Without a key a direct
// action is sent again; with the same key the repeat gets the earlier outcome and is not
// sent again.
func TestRepeatingADirectActionAfterALostAnswer(t *testing.T) {
	for name, key := range map[string]string{"without a key": "", "with the same key": "lights-0001"} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.loseAnswers(ha.ErrDisconnected, 0)
			args := map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}
			if key != "" {
				args["idempotency_key"] = key
			}
			if _, errText := h.call(h.session(), "perform_action", args); errText != codeFailed {
				t.Errorf("call 1 = %q", errText)
			}
			_, errText := h.call(h.session(), "perform_action", args)
			sent := 2
			if key != "" {
				// The earlier outcome, as the first call answered it.
				sent = 1
				if !strings.HasPrefix(errText, codeFailed+" (earlier result of ") || !strings.Contains(errText, "nothing was sent again") {
					t.Errorf("call 2 = %q", errText)
				}
			} else if errText != codeFailed {
				t.Errorf("call 2 = %q", errText)
			}
			// Known gap (0c): without a key the repeat reaches Home Assistant again, because
			// the first call was reported as failed.
			if calls := h.ha.recorded(); len(calls) != sent {
				t.Errorf("Home Assistant calls = %d, want %d", len(calls), sent)
			}
		})
	}
}

// A confirmed action repeated after a lost answer: without a key the human is asked
// again and a second confirmation sends it again; with the same key the earlier outcome
// comes back, nobody is asked and nothing is sent.
func TestRepeatingAConfirmedActionAfterALostAnswer(t *testing.T) {
	const key = "order-0001"
	for name, withKey := range map[string]bool{"without a key": false, "with the same key": true} {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, nil)
			h.loseAnswers(ha.ErrDisconnected, 0)
			args := map[string]any{"entity_id": "lock.front_door", "action": "unlock"}
			if withKey {
				args["idempotency_key"] = key
			}
			first, errText := h.call(h.session(), "perform_action", args)
			if errText != "" || first["status"] != statusPending {
				t.Fatalf("perform_action = %v, %q", first, errText)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			if out, errText := settledStatus(t, h, first["approval_id"]); statusText(out, errText) != codeFailed {
				t.Fatalf("approval_status = %v, %q", out, errText)
			}

			again, errText := h.call(h.session(), "perform_action", args)
			if withKey {
				// The earlier outcome, as the journal has it. Known gap (0c): today it is
				// "unavailable" (from failed/ha_unavailable); it should be outcome_unknown.
				if !strings.HasPrefix(errText, codeUnavailable+" (earlier result of ") || !strings.Contains(errText, "nothing new was asked") {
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
			// Known gap (0c): today the repeat is a new request, and its confirmation sends the
			// call a second time; the human is not told that the first may have been
			// executed. After an unknown outcome the repeat should say so instead.
			if errText != "" || again["status"] != statusPending || again["approval_id"] == first["approval_id"] {
				t.Fatalf("repeat without a key = %v, %q", again, errText)
			}
			if n := len(f.requests()); n != 2 {
				t.Fatalf("%d humans asked, want 2", n)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			if out, errText := settledStatus(t, h, again["approval_id"]); statusText(out, errText) != codeFailed {
				t.Errorf("approval_status of the repeat = %v, %q", out, errText)
			}
			if calls := h.ha.recorded(); len(calls) != 2 {
				t.Errorf("Home Assistant calls = %d, want 2 (today's behaviour)", len(calls))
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
