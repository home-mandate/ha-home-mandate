// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// Tests of the idempotency key of a direct action (decision F1 of step 0c): the same key
// within 24 hours returns the outcome of the first call and sends nothing again, as for a
// confirmed request (SPEC-v0 section 11.1 item 12).

const directKey = "lights-0001"

// keyedTurnOn turns on entityID with key.
func keyedTurnOn(h *harness, entityID, key string) (map[string]any, string) {
	h.t.Helper()
	return h.call(h.session(), "perform_action", map[string]any{"entity_id": entityID, "action": "turn_on", "idempotency_key": key})
}

// repeatEntry checks the entry of a repeat: denied by the approval, without an approval
// object, with code.
func repeatEntry(t *testing.T, e map[string]any, code string) {
	t.Helper()
	if path(e, "result", "status") != "denied" || path(e, "result", "denied_by") != "approval" || path(e, "result", "error") != code ||
		e["approval"] != nil {
		t.Errorf("audit entry of the repeat = %s", mustJSON(e))
	}
}

func TestADirectActionWithAKeyIsExecutedOnce(t *testing.T) {
	h := newHarness(t, nil)
	out, errText := keyedTurnOn(h, "light.kitchen", directKey)
	if errText != "" || out["status"] != statusExecuted {
		t.Fatalf("first call = %v, %q", out, errText)
	}
	for _, when := range []string{"at once", "after a restart"} {
		if when == "after a restart" {
			h.now.advance(time.Hour)
			h.url = h.serve(h.log) // a new gateway on the same database
		}
		out, errText = keyedTurnOn(h, "light.kitchen", directKey)
		if errText != "" || out["status"] != statusAlreadyExecuted {
			t.Errorf("%s: repeat = %v, %q", when, out, errText)
		}
		repeatEntry(t, h.lastEntry(), errAlreadyExecuted)
	}
	if calls := h.ha.recorded(); len(calls) != 1 {
		t.Errorf("Home Assistant calls = %+v, want 1", calls)
	}
}

// A call that went out, or may have, keeps its key with the outcome: a refusal by Home
// Assistant (ha_error) and a lost answer (outcome_unknown).
func TestARepeatedKeyGivesTheEarlierFailure(t *testing.T) {
	for name, err := range map[string]error{
		"refused by Home Assistant": &hass.CommandError{Code: "home_assistant_error", Message: "secret detail"},
		"answer lost":               fmt.Errorf("%w: %w", hass.ErrOutcomeUnknown, hass.ErrDisconnected),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.loseAnswers(err, 0)
			first, errText := keyedTurnOn(h, "light.kitchen", directKey)
			if errText == "" {
				t.Fatalf("first call = %v", first)
			}
			_, again := keyedTurnOn(h, "light.kitchen", directKey)
			if !strings.HasPrefix(again, errText+" (earlier result of ") || !strings.Contains(again, "nothing was sent again") {
				t.Errorf("repeat = %q, first %q", again, errText)
			}
			repeatEntry(t, h.lastEntry(), errDuplicate)
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
		})
	}
}

// A call to Home Assistant that failed before it was sent (the hass client's contract: an
// error without hass.ErrOutcomeUnknown and no refusal by Home Assistant) releases its key:
// failed/ha_unavailable, and the same key executes once Home Assistant works.
func TestAKeyOfACallThatWasNotSentIsReleased(t *testing.T) {
	for name, err := range map[string]error{
		"disconnected":      hass.ErrDisconnected,
		"canceled":          context.Canceled,
		"deadline exceeded": context.DeadlineExceeded,
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.ha.set(func(f *fakeHA) { f.err = err })
			if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeFailed {
				t.Errorf("first call = %q", errText)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_unavailable" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if _, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now()); err != nil || kept {
				t.Errorf("key kept = %v, %v", kept, err)
			}
			h.ha.set(func(f *fakeHA) { f.err = nil })
			if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
				t.Errorf("same key once Home Assistant works = %v, %q", out, errText)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
		})
	}
}

// A call the hass client refuses itself (hass.ErrCommandNotAllowed, its allowlist) or cannot
// encode (hass.ErrNotEncodable) never left the process: nothing was sent, so its key is
// released and the same key executes once the call goes through. The entry keeps the code
// callFailure gives it (ha_error: refused, if by the client and not by Home Assistant).
func TestAKeyOfACallTheClientRefusedIsReleased(t *testing.T) {
	for name, refusal := range map[string]error{
		"not allowed":   fmt.Errorf("%w: service light.turn_on", hass.ErrCommandNotAllowed),
		"not encodable": fmt.Errorf("%w: call_service: json: unsupported value: NaN", hass.ErrNotEncodable),
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.ha.set(func(f *fakeHA) { f.err = refusal })
			if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeFailed {
				t.Errorf("first call = %q", errText)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_error" {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if _, kept, err := h.intents.Key(context.Background(), h.agent.ClientID, directKey, h.now.Now()); err != nil || kept {
				t.Errorf("key kept = %v, %v", kept, err)
			}
			if h.intentCount() != 0 {
				t.Errorf("%d intents left", h.intentCount())
			}
			h.ha.set(func(f *fakeHA) { f.err = nil })
			if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
				t.Errorf("same key once the call goes through = %v, %q", out, errText)
			}
			if calls := h.ha.recorded(); len(calls) != 1 {
				t.Errorf("Home Assistant calls = %+v, want 1", calls)
			}
		})
	}
}

func TestAKeyForAnotherDirectCallIsAConflict(t *testing.T) {
	h, f := pendingHarness(t)
	h.addDevice(catalog.Device{EntityID: "light.hall", Category: "light", Areas: []string{"hallway"}, State: "off"})
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" {
		t.Fatal(errText)
	}
	for name, args := range map[string]map[string]any{
		"another device":     {"entity_id": "light.hall", "action": "turn_on"},
		"another action":     {"entity_id": "light.kitchen", "action": "turn_off"},
		"an approval action": {"entity_id": "lock.front_door", "action": "unlock"},
	} {
		args["idempotency_key"] = directKey
		if _, errText := h.call(h.session(), "perform_action", args); !strings.HasPrefix(errText, "invalid_params: idempotency_conflict") {
			t.Errorf("%s: %q", name, errText)
		}
		repeatEntry(t, h.lastEntry(), errIdempotencyMismatch)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || len(f.requests()) != 0 {
		t.Errorf("Home Assistant calls = %+v, want 1; %d asked", calls, len(f.requests()))
	}
}

// Two calls with the same key at once: one reaches Home Assistant, the other waits for
// its outcome.
func TestConcurrentCallsWithTheSameKeySendOnce(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	var wg sync.WaitGroup
	answers := make(chan string, 2)
	for range 2 {
		s := h.session()
		wg.Go(func() {
			out, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "idempotency_key": directKey})
			answers <- statusText(out, errText)
		})
	}
	within(t, "call to Home Assistant", started)
	release()
	wg.Wait()
	close(answers)
	got := map[string]int{}
	for a := range answers {
		got[a]++
	}
	if got[statusExecuted] != 1 || got[statusAlreadyExecuted] != 1 {
		t.Errorf("answers = %v", got)
	}
	if calls := h.ha.recorded(); len(calls) != 1 {
		t.Errorf("Home Assistant calls = %+v, want 1", calls)
	}
}

// A key ties its call for 24 hours: then the same key is a new call.
func TestAKeyExpiresAfter24Hours(t *testing.T) {
	h := newHarness(t, nil)
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" {
		t.Fatal(errText)
	}
	h.now.advance(24*time.Hour - time.Minute)
	if out, _ := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusAlreadyExecuted {
		t.Errorf("within 24 hours = %v", out)
	}
	h.now.advance(2 * time.Minute)
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusExecuted {
		t.Errorf("after 24 hours = %v, %q", out, errText)
	}
	// The new call holds the key again.
	if out, _ := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusAlreadyExecuted {
		t.Errorf("repeat of the new call = %v", out)
	}
	if calls := h.ha.recorded(); len(calls) != 2 {
		t.Errorf("Home Assistant calls = %d, want 2", len(calls))
	}
}

// The process ends while Home Assistant executes a keyed direct action: the restart
// records it as outcome_unknown, and the key answers so, sending nothing.
func TestAKeyOfAnExecutionEndedByARestartIsOutcomeUnknown(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	s, done := h.session(), make(chan string, 1)
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "idempotency_key": directKey})
		done <- errText
	}()
	within(t, "call to Home Assistant", started)
	ended := h.gw
	if _, err := h.intents.Recover(context.Background(), h.log); err != nil {
		t.Fatal(err)
	}
	h.url = h.serve(h.log)
	_, errText := keyedTurnOn(h, "light.kitchen", directKey)
	if !strings.HasPrefix(errText, "failed: outcome_unknown (earlier result of ") {
		t.Errorf("repeat after the restart = %q", errText)
	}
	if len(started) != 0 {
		t.Error("the call was sent again")
	}
	release()
	within(t, "the call of the ended process", done)
	if !ended.Close(promptly) {
		t.Error("the ended gateway did not settle")
	}
}

// A key used for an approval request ties the direct call too, and the other way round:
// one key, one call, whichever way it was decided.
func TestAKeyIsSharedWithApprovalRequests(t *testing.T) {
	t.Run("direct first", func(t *testing.T) {
		h, f := pendingHarness(t)
		if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" {
			t.Fatal(errText)
		}
		h.putMandate(kitchenLightAsk)
		if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusAlreadyExecuted {
			t.Errorf("same call, now asked = %v, %q", out, errText)
		}
		repeatEntry(t, h.lastEntry(), errAlreadyExecuted)
		if n := len(f.requests()); n != 0 || len(h.ha.recorded()) != 1 {
			t.Errorf("%d asked, %d executed", n, len(h.ha.recorded()))
		}
	})
	t.Run("approval request first", func(t *testing.T) {
		h, f := pendingHarness(t)
		h.putMandate(kitchenLightAsk)
		first, errText := keyedTurnOn(h, "light.kitchen", directKey)
		if errText != "" || first["status"] != statusPending {
			t.Fatalf("first = %v, %q", first, errText)
		}
		f.end(f.heldIDs()[0], approvedNow(h))
		waitFor(t, func() bool { state, _ := h.journalRow(fmt.Sprintf("%032x", 1)); return state == "ended" })
		h.putMandate(nil) // now allowed without asking
		if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusAlreadyExecuted || out["approval_id"] != first["approval_id"] {
			t.Errorf("same call, now allowed = %v, %q", out, errText)
		}
		if _, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off",
			"idempotency_key": directKey}); !strings.HasPrefix(errText, "invalid_params: idempotency_conflict") {
			t.Errorf("another direct call = %q", errText)
		}
		if n := len(f.requests()); n != 1 || len(h.ha.recorded()) != 1 {
			t.Errorf("%d asked, %d executed", n, len(h.ha.recorded()))
		}
	})
	// A direct call with the key of a request that still waits attaches to it; the
	// request then ends as the mandate changed.
	t.Run("approval request open", func(t *testing.T) {
		h, f := pendingHarness(t)
		h.putMandate(kitchenLightAsk)
		first, errText := keyedTurnOn(h, "light.kitchen", directKey)
		if errText != "" || first["status"] != statusPending {
			t.Fatalf("first = %v, %q", first, errText)
		}
		h.putMandate(nil)
		if out, _ := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusPending || out["approval_id"] != first["approval_id"] {
			t.Errorf("while open = %v", out)
		}
		repeatEntry(t, h.lastEntry(), errDuplicate)
		f.end(f.heldIDs()[0], approvedNow(h))
		waitFor(t, func() bool { state, _ := h.journalRow(fmt.Sprintf("%032x", 1)); return state == "ended" })
		if _, errText := keyedTurnOn(h, "light.kitchen", directKey); !strings.HasPrefix(errText, "denied: mandate_changed (earlier result of ") {
			t.Errorf("after the end = %q", errText)
		}
		if n := len(f.requests()); n != 1 || len(h.ha.recorded()) != 0 {
			t.Errorf("%d asked, %d executed", n, len(h.ha.recorded()))
		}
	})
}

// putMandate replaces the agent's mandate by the voice assistant example edited by edit.
func (h *harness) putMandate(edit func(map[string]any)) {
	h.t.Helper()
	if _, err := h.mandates.Put(context.Background(), mandateDoc(h.t, h.agent.ClientID, edit), admin); err != nil {
		h.t.Fatal(err)
	}
}

// keys is the key store of the harness's gateway: its intent store.
func (h *harness) keys() Keys {
	return h.intents
}
