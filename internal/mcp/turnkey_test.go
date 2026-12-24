// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
)

// Tests of the idempotency key of a direct action and the device's turn around the call
// to Home Assistant: what a key keeps, the lock per key, and what a command that gets no
// turn records.

// liftStop ends the emergency stop.
func (h *harness) liftStop() {
	h.t.Helper()
	if _, err := h.agents.SetEmergencyStop(context.Background(), false, admin); err != nil {
		h.t.Fatal(err)
	}
}

// A call refused before anything was sent keeps no outcome under its key: the same key
// is a new call once the cause is gone.
func TestAKeyOfACallThatSentNothingIsReleased(t *testing.T) {
	t.Run("emergency stop right before the call", func(t *testing.T) {
		h := newHarness(t, nil)
		var once sync.Once
		h.intentsOverride = hookedIntents{h.intents, func() { once.Do(h.stop) }}
		h.url = h.serve(h.log)
		if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "denied: emergency_stop" {
			t.Fatalf("first call = %q", errText)
		}
		h.liftStop()
		if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
			t.Errorf("same key after the stop = %v, %q", out, errText)
		}
		if calls := h.ha.recorded(); len(calls) != 1 {
			t.Errorf("Home Assistant calls = %+v, want 1", calls)
		}
	})
	t.Run("intent not stored", func(t *testing.T) {
		h := newHarness(t, nil)
		h.intentsOverride = failingIntents{}
		h.url = h.serve(h.log)
		if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeUnavailable {
			t.Fatalf("first call = %q", errText)
		}
		h.intentsOverride = nil
		h.url = h.serve(h.log)
		if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
			t.Errorf("same key once the intent is stored = %v, %q", out, errText)
		}
		if calls := h.ha.recorded(); len(calls) != 1 {
			t.Errorf("Home Assistant calls = %+v, want 1", calls)
		}
	})
}

// A call that went out keeps its outcome under the key, whatever Home Assistant answered:
// the same key sends nothing again.
func TestAKeyOfACallThatWentOutKeepsItsOutcome(t *testing.T) {
	for name, tc := range map[string]struct {
		fail  func(h *harness)
		first string
	}{
		"Home Assistant refused": {fail: func(h *harness) { h.ha.set(func(f *fakeHA) { f.err = errors.New("service refused") }) },
			first: codeFailed},
		"answer lost": {fail: func(h *harness) { h.loseAnswers(fmt.Errorf("%w: %w", hass.ErrOutcomeUnknown, hass.ErrDisconnected), 0) },
			first: errLostAnswer},
	} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			var sent atomic.Int32
			h.ha.set(func(f *fakeHA) { f.onCall = func() { sent.Add(1) } })
			tc.fail(h)
			if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != tc.first {
				t.Fatalf("first call = %q", errText)
			}
			h.ha.set(func(f *fakeHA) { f.err = nil })
			if _, errText := keyedTurnOn(h, "light.kitchen", directKey); !strings.HasPrefix(errText, tc.first+" (earlier result of ") {
				t.Errorf("repeat = %q", errText)
			}
			if n := sent.Load(); n != 1 {
				t.Errorf("%d calls reached Home Assistant, want 1", n)
			}
		})
	}
}

// collidingKey is a key that shared a lock with directKey for clientID when key locks
// were striped (fnv32a modulo 256).
func collidingKey(clientID string) string {
	stripeOf := func(key string) uint32 {
		f := fnv.New32a()
		_, _ = f.Write([]byte(clientID + "\x00" + key))
		return f.Sum32() % 256
	}
	for i := 0; ; i++ {
		if key := fmt.Sprintf("other-key-%04d", i); stripeOf(key) == stripeOf(directKey) {
			return key
		}
	}
}

// keyedTurnOnAsync is keyedTurnOn in the background.
func keyedTurnOnAsync(h *harness, entityID, key string) <-chan string {
	s, done := h.session(), make(chan string, 1)
	go func() {
		out, errText := h.call(s, "perform_action", map[string]any{"entity_id": entityID, "action": "turn_on", "idempotency_key": key})
		done <- statusText(out, errText)
	}()
	return done
}

// Calls with different keys never wait for each other, not even keys that shared a lock
// before: one key held during a slow call holds up no other.
func TestDifferentKeysNeverWaitForEachOther(t *testing.T) {
	h := newHarness(t, nil)
	h.addLight("light.hallway")
	started, release := h.hang()
	defer release()
	first := keyedTurnOnAsync(h, "light.kitchen", directKey)
	within(t, "call on the kitchen light", started)
	other := keyedTurnOnAsync(h, "light.hallway", collidingKey(h.agent.ClientID))
	within(t, "call on the hallway light with another key", started)
	release()
	for _, c := range []<-chan string{first, other} {
		if answer := within(t, "call", c); answer != statusExecuted {
			t.Errorf("call = %q", answer)
		}
	}
	if n := h.gw.keyLocks.size(); n != 0 {
		t.Errorf("%d key locks left", n)
	}
}

// A call that waits for its key while the agent gives up returns without sending: recorded
// as a request given up, and the call holding the key goes on.
func TestACallGivenUpWhileWaitingForItsKey(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := keyedTurnOnAsync(h, "light.kitchen", directKey)
	within(t, "first call to Home Assistant", started)

	ctx, cancel := context.WithCancel(context.Background())
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := h.gw.executeOnce(ctx, h.agent, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"},
			directKey, guard{token: h.token})
		done <- err
	}()
	waitFor(t, func() bool { return h.gw.keyLocks.users(h.agent.ClientID+"\x00"+directKey) == 2 })
	cancel()
	if err := within(t, "the call given up", done); err == nil || err.Error() != codeFailed {
		t.Errorf("executeOnce = %v", err)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "abandoned" ||
		path(e, "result", "denied_by") != nil {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	release()
	if answer := within(t, "first call", first); answer != statusExecuted {
		t.Errorf("first call = %q", answer)
	}
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if n := h.gw.keyLocks.size(); n != 0 {
		t.Errorf("%d key locks left", n)
	}
}

// The lock of a key: the same name waits, another does not, a wait given up returns, and
// nothing is left once nobody holds or waits.
func TestTheLockOfAKey(t *testing.T) {
	var locks lockMap
	ctx := context.Background()
	unlock, err := locks.lock(ctx, "a", "")
	if err != nil {
		t.Fatal(err)
	}
	other, err := locks.lock(ctx, "b", "")
	if err != nil {
		t.Fatalf("another name waited: %v", err)
	}
	waiting, cancel := context.WithCancel(ctx)
	gaveUp := make(chan error, 1)
	go func() {
		_, err := locks.lock(waiting, "a", "")
		gaveUp <- err
	}()
	same := make(chan func(), 1)
	go func() {
		next, err := locks.lock(ctx, "a", "")
		if err != nil {
			t.Error(err)
		}
		same <- next
	}()
	waitFor(t, func() bool { return locks.users("a") == 3 })
	quiet(t, "the same name while it is held", same)
	cancel()
	if err := within(t, "a wait given up", gaveUp); !errors.Is(err, context.Canceled) {
		t.Errorf("lock = %v", err)
	}
	unlock()
	unlock() // a second call does nothing
	next := within(t, "the same name once it is free", same)
	next()
	other()
	if n := locks.size(); n != 0 {
		t.Errorf("%d locks left", n)
	}
}

// A request already given up still takes a free lock, every time: it records its own
// outcome (as a call it gave up), never a wait it did not have.
func TestAFreeLockIsTakenAlsoAfterTheEnd(t *testing.T) {
	var locks lockMap
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	for range 100 {
		unlock, err := locks.lock(ctx, "a", "agent")
		if err != nil {
			t.Fatalf("lock = %v", err)
		}
		unlock()
	}
}

// A confirmation that gets no turn is device_busy, also from the journal.
func TestABusyConfirmationFromTheJournal(t *testing.T) {
	h, f := heldHarness(t, kitchenLightAsk)
	started, release := h.hang()
	defer release()
	off := make(chan string, 1)
	s := h.session()
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
		off <- errText
	}()
	within(t, "the slow command", started)
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "" || out["status"] != statusPending {
		t.Fatalf("perform_action = %v, %q", out, errText)
	}
	h.gw.mu.Lock()
	h.gw.cfg.CallTimeout = 50 * time.Millisecond
	h.gw.mu.Unlock()
	f.end(f.heldIDs()[0], approvedNow(h))
	want := codeFailed + ": " + errDeviceBusy
	if got, errText := settledStatus(t, h, out["approval_id"]); statusText(got, errText) != want {
		t.Errorf("approval_status = %v, %q", got, errText)
	}
	h.now.advance(resultKeep + time.Minute) // from the journal now
	if got, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": out["approval_id"]}); statusText(got, errText) != want {
		t.Errorf("approval_status from the journal = %v, %q", got, errText)
	}
	release()
	within(t, "the slow command", off)
}

// An agent that may not read the device learns nothing of it from a busy device: a
// confirmation that gets no turn is the generic not_executed, also from the journal; the
// audit entry keeps device_busy. A direct command answers alike (TestNoDeviceOracleFromABusyDeviceDirect).
func TestNoDeviceOracleFromABusyDevice(t *testing.T) {
	h, f := heldHarness(t, func(d map[string]any) {
		kitchenLightAsk(d)
		d["rules"] = append([]any{map[string]any{"id": "r-read-light", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"read"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	started, release := h.hang()
	defer release()
	off := make(chan string, 1)
	s := h.session()
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
		off <- errText
	}()
	within(t, "the slow command", started)
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "" || out["status"] != statusPending {
		t.Fatalf("perform_action = %v, %q", out, errText)
	}
	h.gw.mu.Lock()
	h.gw.cfg.CallTimeout = 50 * time.Millisecond
	h.gw.mu.Unlock()
	f.end(f.heldIDs()[0], approvedNow(h))
	want := codeFailed + ": " + errNotExecuted
	if got, errText := settledStatus(t, h, out["approval_id"]); statusText(got, errText) != want {
		t.Errorf("approval_status = %v, %q", got, errText)
	}
	if e := h.lastEntryOf("turn_on"); path(e, "result", "error") != errDeviceBusy {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	h.now.advance(resultKeep + time.Minute) // from the journal now
	if got, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": out["approval_id"]}); statusText(got, errText) != want {
		t.Errorf("approval_status from the journal = %v, %q", got, errText)
	}
	release()
	within(t, "the slow command", off)
}

// A direct command of an agent that may act on the device but not read it learns nothing
// of the device from a busy turn either: the generic not_executed; the audit entry keeps
// device_busy.
func TestNoDeviceOracleFromABusyDeviceDirect(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{map[string]any{"id": "r-kitchen", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"turn_on"}, "decision": "allow"}}
	})
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	second := h.turnOn("light.kitchen")
	waitFor(t, func() bool { return h.intentCount() == 2 })
	if _, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != codeFailed+": "+errNotExecuted {
		t.Errorf("third call = %q, want %q", errText, codeFailed+": "+errNotExecuted)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errDeviceBusy {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	release()
	for _, c := range []<-chan string{first, second} {
		if errText := within(t, "call", c); errText != "" {
			t.Errorf("call = %q", errText)
		}
	}
}

// One agent waits for one device's turn with one command at a time: a second command while
// it waits is busy at once, nothing is sent, and its key is free afterwards. Another
// agent's command waits as before.
func TestOneWaitingCommandPerAgentAndDevice(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	second := h.turnOn("light.kitchen")
	waitFor(t, func() bool { return h.intentCount() == 2 })
	if _, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != codeFailed+": "+errDeviceBusy {
		t.Errorf("third call = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errDeviceBusy {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	other, err := h.agents.Register(context.Background(), "Second assistant", admin)
	if err != nil {
		t.Fatal(err)
	}
	h.putMandateOf(other.ClientID)
	s, otherDone := h.sessionWith(h.issue(other.ClientID)), make(chan string, 1)
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
		otherDone <- errText
	}()
	waitFor(t, func() bool { return h.intentCount() == 3 })
	release()
	for _, c := range []<-chan string{first, second, otherDone} {
		if errText := within(t, "call", c); errText != "" {
			t.Errorf("call = %q", errText)
		}
	}
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); errText != "" || out["status"] != statusExecuted {
		t.Errorf("the busy call's key afterwards = %v, %q", out, errText)
	}
	if n := len(h.ha.recorded()); n != 4 {
		t.Errorf("%d calls, want 4", n)
	}
}

// putMandateOf stores the voice assistant example for clientID.
func (h *harness) putMandateOf(clientID string) {
	h.t.Helper()
	if _, err := h.mandates.Put(context.Background(), mandateDoc(h.t, clientID, func(d map[string]any) { d["id"] = "m-" + clientID[len(clientID)-6:] }), admin); err != nil {
		h.t.Fatal(err)
	}
}

// A command that gets no turn while the log cannot be written is kept and recorded later,
// as busy, with its intent ended.
func TestABusyDeviceTheLogCannotRecordIsWrittenLater(t *testing.T) {
	h := newHarness(t, nil)
	auditor := &flakyAuditor{log: h.log}
	h.url = h.serve(auditor)
	h.gw.mu.Lock()
	h.gw.cfg.CallTimeout = 50 * time.Millisecond
	h.gw.mu.Unlock()
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	h.gw.mu.Lock()
	h.gw.cfg.Audit = stopThenFail{auditor}
	h.gw.mu.Unlock()
	if errText := within(t, "second call", h.turnOn("light.kitchen")); errText != codeFailed+": "+errDeviceBusy {
		t.Errorf("second call = %q", errText)
	}
	auditor.down.Store(false)
	release()
	within(t, "first call", first)
	h.gw.flushDeferred(context.Background())
	found := false
	for _, e := range h.entries() {
		found = found || path(e, "result", "error") == errDeviceBusy
	}
	if !found {
		t.Errorf("no entry with device_busy: %s", h.auditLog())
	}
	if n := h.intentCount(); n != 0 {
		t.Errorf("%d intents left; the next start would record an execution", n)
	}
}

// A call Home Assistant refused while the log cannot be written is kept and recorded
// later as refused (ha_error), not left to the next start as outcome_unknown.
func TestARefusedCallTheLogCannotRecordIsWrittenLater(t *testing.T) {
	h := newHarness(t, nil)
	auditor := &flakyAuditor{log: h.log}
	h.url = h.serve(stopThenFail{auditor})
	h.ha.set(func(f *fakeHA) { f.err = errors.New("service refused") })
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != codeFailed {
		t.Errorf("perform_action = %q", errText)
	}
	auditor.down.Store(false)
	h.gw.flushDeferred(context.Background())
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_error" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := h.intentCount(); n != 0 {
		t.Errorf("%d intents left", n)
	}
}

// A kept entry of a call that went out and is dropped beyond the bound leaves its intent:
// the next start records it as outcome_unknown instead of losing it.
func TestADroppedEntryOfACallThatWentOutLeavesItsIntent(t *testing.T) {
	h := newHarness(t, nil)
	auditor := &flakyAuditor{log: h.log}
	h.url = h.serve(auditor)
	ctx := context.Background()
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	keep := func(result audit.Result, sent bool) string {
		appr := approvalRef{}
		if err := h.gw.intend(ctx, h.agent, d, &appr); err != nil {
			t.Fatal(err)
		}
		h.gw.recordOrKeep(ctx, h.agent, d, appr, result, sent)
		return appr.intent
	}
	auditor.down.Store(true)
	denial := audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}
	keep(audit.Result{Status: audit.StatusFailed, Error: "outcome_unknown"}, true)
	for range maxDeferred {
		keep(denial, false) // the last drops the call that went out
	}
	if n := h.intentCount(); n != maxDeferred+1 {
		t.Errorf("%d intents, want %d: the dropped call that went out keeps its intent", n, maxDeferred+1)
	}
	keep(denial, false) // drops the oldest denial, which ends its intent
	if n := h.intentCount(); n != maxDeferred+1 {
		t.Errorf("%d intents, want %d: a dropped denial ends its intent", n, maxDeferred+1)
	}
}

// A kept entry of a call that failed before it was sent (ha_unavailable) and is dropped
// beyond the bound ends its intent: nothing went out, so the next start must not record it
// as outcome_unknown.
func TestADroppedEntryOfACallNotSentEndsItsIntent(t *testing.T) {
	h := newHarness(t, nil)
	auditor := &flakyAuditor{log: h.log}
	h.url = h.serve(stopThenFail{auditor})
	h.ha.set(func(f *fakeHA) { f.err = hass.ErrDisconnected })
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != codeFailed {
		t.Errorf("perform_action = %q", errText)
	}
	if n := h.intentCount(); n != 1 {
		t.Fatalf("%d intents, want the one of the kept entry", n)
	}
	ctx := context.Background()
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	denial := audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop}
	for range maxDeferred { // the last drops the call that was not sent
		appr := approvalRef{}
		if err := h.gw.intend(ctx, h.agent, d, &appr); err != nil {
			t.Fatal(err)
		}
		h.gw.recordOrKeep(ctx, h.agent, d, appr, denial, false)
	}
	if n := h.intentCount(); n != maxDeferred {
		t.Errorf("%d intents, want %d: the dropped call that was not sent ends its intent", n, maxDeferred)
	}
}

// panickingHA panics in the call to Home Assistant once.
type panickingHA struct {
	*fakeHA
	panicked atomic.Bool
}

func (p *panickingHA) CallService(ctx context.Context, call hass.ServiceCall) error {
	if p.panicked.CompareAndSwap(false, true) {
		panic("integration bug")
	}
	return p.fakeHA.CallService(ctx, call)
}

// A panic during the call gives the device's turn back. platform.Dispatch catches it: the
// command may have been sent, so it is outcome_unknown, and the panic goes no further.
func TestAPanicGivesTheTurnBack(t *testing.T) {
	h := newHarness(t, nil)
	h.gw.mu.Lock()
	h.gw.cfg.HA = h.adapter(&panickingHA{fakeHA: h.ha})
	h.gw.mu.Unlock()
	ctx := context.Background()
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	type answer struct {
		recovered any
		err       error
	}
	done := make(chan answer, 1)
	go func() {
		var err error
		defer func() { done <- answer{recover(), err} }()
		_, _, err = h.gw.execute(ctx, h.agent, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"},
			approvalRef{}, guard{token: h.token})
	}()
	if a := within(t, "the call", done); a.recovered != nil || a.err == nil || a.err.Error() != errLostAnswer {
		t.Fatalf("execute = %v, panic %v; want %s and no panic", a.err, a.recovered, errLostAnswer)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "outcome_unknown" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := h.gw.gates.size(); n != 0 {
		t.Errorf("%d turns held after the panic", n)
	}
	if errText := within(t, "the next call", h.turnOn("light.kitchen")); errText != "" {
		t.Errorf("next call = %q", errText)
	}
}

// failingTokenCheck cannot read the agent's tokens when the token is checked again.
type failingTokenCheck struct{ Authenticator }

func (failingTokenCheck) StillAuthorized(context.Context, string, string) (agent.Agent, error) {
	return agent.Agent{}, errors.New("agent: database is locked")
}

// A token check right before the call that fails in the store is no revocation: failed,
// unavailable to the agent.
func TestATokenCheckThatFailsIsNoRevocation(t *testing.T) {
	h := newHarness(t, nil)
	h.gw.mu.Lock()
	h.gw.cfg.Agents = failingTokenCheck{h.agents}
	h.gw.mu.Unlock()
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != codeUnavailable {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "denied_by") != nil ||
		path(e, "result", "error") != errTokenUnchecked {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
}

// stuckDecider loads the mandate once; every later load hangs until its context ends or
// the test does.
type stuckDecider struct {
	Decider
	calls atomic.Int32
	end   chan struct{}
}

func (s *stuckDecider) Snapshot(ctx context.Context, clientID string) (*pdp.Snapshot, error) {
	if s.calls.Add(1) == 1 {
		return s.Decider.Snapshot(ctx, clientID)
	}
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-s.end:
		return nil, errors.New("test ended")
	}
}

// The reads right before the call are bounded: a database that hangs holds the device's
// turn only that long, and nothing is sent.
func TestTheChecksRightBeforeTheCallAreBounded(t *testing.T) {
	defer func(old time.Duration) { recheckTimeout = old }(recheckTimeout)
	recheckTimeout = 50 * time.Millisecond
	h := newHarness(t, nil)
	stuck := &stuckDecider{Decider: h.pdp, end: make(chan struct{})}
	h.decider = stuck
	h.url = h.serve(h.log)
	done := h.turnOn("light.kitchen")
	t.Cleanup(func() { close(stuck.end) })
	if errText := within(t, "perform_action", done); errText != codeUnavailable {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != errMandateUnavailable {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
}

// unsettledKeysGone finds the key gone when its outcome is stored.
type unsettledKeysGone struct{ Keys }

func (unsettledKeysGone) Settle(context.Context, string, string, string, string, time.Time) error {
	return intent.ErrKeyNotRunning
}

// A key removed while its call ran (agent removal, expiry) is logged as a warning.
func TestAKeyGoneBeforeItsOutcomeIsAWarning(t *testing.T) {
	h := newHarness(t, nil)
	var logs safeBuffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	h.url = h.serve(h.log)
	h.gw.mu.Lock()
	h.gw.cfg.Keys = unsettledKeysGone{h.intents}
	h.gw.mu.Unlock()
	if out, errText := keyedTurnOn(h, "light.kitchen", directKey); out["status"] != statusExecuted {
		t.Fatalf("call = %v, %q", out, errText)
	}
	if text := logs.String(); !strings.Contains(text, "level=WARN") || !strings.Contains(text, "idempotency key no longer running") ||
		strings.Contains(text, "level=ERROR") {
		t.Errorf("log = %s", text)
	}
}

// A request whose agent gave up before its key was read is no fault of the key store:
// recorded as a request given up, nothing sent.
func TestAKeyReadAfterTheAgentGaveUpIsNoStoreFault(t *testing.T) {
	h := newHarness(t, nil)
	d, err := h.gw.enforce(context.Background(), h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, err = h.gw.executeOnce(ctx, h.agent, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"},
		directKey, guard{token: h.token})
	if err == nil || err.Error() != codeFailed {
		t.Errorf("executeOnce = %v", err)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "abandoned" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
}

// A confirmation waiting for its turn behind a slow command on the same device is checked
// against the device as it is when it gets the turn.
func TestAConfirmationWaitingForItsTurnSeesTheDeviceChange(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(h *harness)
		answer   string
		status   string
		deniedBy any
		errCode  any
	}{
		"marked critical": {change: func(h *harness) { h.changeDevice("light.kitchen", func(d *haDevice) { d.Critical = true }) },
			answer: "denied: approval_stale", status: "denied", deniedBy: "approval", errCode: errApprovalStale},
		"another category": {change: func(h *harness) { h.changeDevice("light.kitchen", func(d *haDevice) { d.Category = "switch" }) },
			answer: "denied: approval_stale", status: "denied", deniedBy: "approval", errCode: errApprovalStale},
		"removed": {change: func(h *harness) { h.removeDevice("light.kitchen") },
			answer: "failed: not_found", status: "failed", errCode: codeNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, func(d map[string]any) {
				kitchenLightAsk(d)
				// Also as a switch, so that the change of category alone stops it.
				d["rules"] = append([]any{map[string]any{"id": "r-ask-switch", "resource": map[string]any{"entity_id": "light.kitchen"},
					"actions": []any{"turn_on"}, "decision": "ask"}}, d["rules"].([]any)...)
			})
			started, release := h.hang()
			defer release()
			off := make(chan string, 1)
			s := h.session()
			go func() {
				_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
				off <- errText
			}()
			within(t, "the slow command", started)
			out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			if errText != "" || out["status"] != statusPending {
				t.Fatalf("perform_action = %v, %q", out, errText)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			waitFor(t, func() bool { state, _ := h.journalRow(fmt.Sprintf("%032x", 1)); return state == "executing" })
			tc.change(h)
			release()
			if errText := within(t, "the slow command", off); errText != "" {
				t.Errorf("slow command = %q", errText)
			}
			got, errText := settledStatus(t, h, out["approval_id"])
			if answer := statusText(got, errText); answer != tc.answer {
				t.Errorf("approval_status = %q, want %q", answer, tc.answer)
			}
			if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Service != "turn_off" {
				t.Errorf("Home Assistant calls = %+v, want the slow turn_off only", calls)
			}
			// The slow command gives the turn back before it records its result, so its entry
			// may come after the confirmation's.
			if e := h.lastEntryOf("turn_on"); path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != tc.status ||
				path(e, "result", "denied_by") != tc.deniedBy || path(e, "result", "error") != tc.errCode {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
		})
	}
}

// A confirmation whose device became critical while the human decided is refused right
// after the confirmation (afterApproval), before it is marked executing and takes the
// device's turn: a command holding the turn does not delay the refusal. The check right
// before the call (recheck) would refuse it too, but only once the turn is free.
func TestAStaleConfirmationIsRefusedBeforeTheDevicesTurn(t *testing.T) {
	h, f := heldHarness(t, kitchenLightAsk)
	started, release := h.hang()
	defer release()
	off := make(chan string, 1)
	s := h.session()
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
		off <- errText
	}()
	within(t, "the slow command", started)
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "" || out["status"] != statusPending {
		t.Fatalf("perform_action = %v, %q", out, errText)
	}
	h.changeDevice("light.kitchen", func(d *haDevice) { d.Critical = true }) // while the human decides
	f.end(f.heldIDs()[0], approvedNow(h))
	got, errText := settledStatus(t, h, out["approval_id"])
	if answer := statusText(got, errText); answer != "denied: "+errApprovalStale {
		t.Errorf("approval_status = %q, want %q", answer, "denied: "+errApprovalStale)
	}
	select {
	case errText := <-off:
		t.Fatalf("the slow command ended before the refusal (%q): the test proves nothing", errText)
	default:
	}
	if h.intentCount() != 1 {
		t.Errorf("%d intents, want the slow command's only", h.intentCount())
	}
	release()
	within(t, "the slow command", off)
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Service != "turn_off" {
		t.Errorf("Home Assistant calls = %+v, want the slow turn_off only", calls)
	}
}

// lastEntryOf is the last entry of the audit log for action; nil if there is none.
func (h *harness) lastEntryOf(action string) map[string]any {
	h.t.Helper()
	entries := h.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if path(entries[i], "request", "action") == action {
			return entries[i]
		}
	}
	return nil
}

// A direct command whose device changes category while it waits for its turn is not sent
// under the category it was decided on, also if the mandate allows it on the new one.
func TestADirectCommandWaitingForItsTurnSeesTheCategoryChange(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-porch", "resource": map[string]any{"area": "porch"},
			"actions": []any{"stop", "close"}, "decision": "allow"}}, d["rules"].([]any)...)
	})
	h.addDevice(porchShutter)
	started, release := h.hang()
	defer release()
	cover := func(action string) <-chan string {
		s, done := h.session(), make(chan string, 1)
		go func() {
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "cover.porch", "action": action})
			done <- errText
		}()
		return done
	}
	stop := cover("stop")
	within(t, "the slow command", started)
	closing := cover("close")
	waitFor(t, func() bool { return h.intentCount() == 2 })
	becomesGarageDoor(h)
	release()
	if errText := within(t, "the slow command", stop); errText != "" {
		t.Errorf("slow command = %q", errText)
	}
	if errText := within(t, "close", closing); errText != "denied: mandate_changed" {
		t.Errorf("close = %q", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Service != "stop_cover" {
		t.Errorf("Home Assistant calls = %+v, want the slow stop only", calls)
	}
}

// A direct set_temperature waiting for its turn while the household's unit changes is not
// sent: its number was decided in the old unit (21 °C is no 21 °F). Nothing is sent, the
// agent hears unavailable, the entry is failed/temperature_unit_changed.
func TestADirectCommandWaitingForItsTurnSeesTheUnitChange(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"},
			"actions": []any{"set_temperature"}, "decision": "allow"}}
	})
	started, release := h.hang()
	defer release()
	setTemperature := func(degrees float64) <-chan string {
		s, done := h.session(), make(chan string, 1)
		go func() {
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
				"params": map[string]any{"temperature": degrees}})
			done <- errText
		}()
		return done
	}
	first := setTemperature(20)
	within(t, "the slow command", started)
	second := setTemperature(21)
	waitFor(t, func() bool { return h.intentCount() == 2 })
	h.setUnit("°F")
	release()
	if errText := within(t, "the slow command", first); errText != "" {
		t.Errorf("slow command = %q", errText)
	}
	if errText := within(t, "the second command", second); errText != codeUnavailable {
		t.Errorf("second command = %q, want %q", errText, codeUnavailable)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Data["temperature"] != 20.0 {
		t.Errorf("Home Assistant calls = %+v, want the slow one at 20 only", calls)
	}
	// The slow command gives the turn back before it records its result: its entry may come last.
	if e := h.lastRefusal(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errTemperatureUnitChanged ||
		path(e, "request", "parameters", "temperature") != 2100.0 {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// A direct command whose device is removed (or renamed) while it waits for its turn is
// failed/not_found, as a confirmed one is: the device is gone, the mandate did not change.
func TestADirectCommandWaitingForItsTurnSeesTheDeviceGone(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "the slow command", started)
	second := h.turnOn("light.kitchen")
	waitFor(t, func() bool { return h.intentCount() == 2 })
	h.removeDevice("light.kitchen")
	release()
	if errText := within(t, "the slow command", first); errText != "" {
		t.Errorf("slow command = %q", errText)
	}
	if errText := within(t, "the second command", second); errText != codeFailed+": "+codeNotFound {
		t.Errorf("second command = %q, want %q", errText, codeFailed+": "+codeNotFound)
	}
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want the slow one only", n)
	}
	if e := h.lastRefusal(); path(e, "result", "status") != "failed" || path(e, "result", "error") != codeNotFound ||
		path(e, "result", "denied_by") != nil {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
}

// lastRefusal is the last entry of the audit log that is no execution; nil if there is none.
func (h *harness) lastRefusal() map[string]any {
	h.t.Helper()
	entries := h.entries()
	for i := len(entries) - 1; i >= 0; i-- {
		if path(entries[i], "result", "status") != "executed" {
			return entries[i]
		}
	}
	return nil
}

// An agent that may not read the device learns nothing of it from a stale confirmation:
// the generic not_executed, also from the journal; the audit entry keeps approval_stale.
// A removed device is not_found, which is what such an agent hears for any device it may
// not read.
func TestNoDeviceOracleFromAStaleConfirmation(t *testing.T) {
	for name, tc := range map[string]struct {
		change func(h *harness)
		answer string
		code   string
	}{
		"marked critical": {change: func(h *harness) { h.changeDevice("light.kitchen", func(d *haDevice) { d.Critical = true }) },
			answer: codeFailed + ": " + errNotExecuted, code: errApprovalStale},
		"removed": {change: func(h *harness) { h.removeDevice("light.kitchen") },
			answer: codeFailed + ": " + codeNotFound, code: codeNotFound},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, func(d map[string]any) {
				kitchenLightAsk(d)
				d["rules"] = append([]any{map[string]any{"id": "r-read-light", "resource": map[string]any{"entity_id": "light.kitchen"},
					"actions": []any{"read"}, "decision": "ask"}}, d["rules"].([]any)...)
			})
			f.during = func() { tc.change(h) }
			out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			if errText != "" || out["status"] != statusPending {
				t.Fatalf("perform_action = %v, %q", out, errText)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			got, errText := settledStatus(t, h, out["approval_id"])
			if answer := statusText(got, errText); answer != tc.answer {
				t.Errorf("approval_status = %q, want %q", answer, tc.answer)
			}
			if e := h.lastEntry(); path(e, "result", "error") != tc.code {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			h.now.advance(resultKeep + time.Minute) // from the journal now
			got, errText = h.call(h.session(), "approval_status", map[string]any{"approval_id": out["approval_id"]})
			if answer := statusText(got, errText); answer != tc.answer {
				t.Errorf("approval_status from the journal = %q, want %q", answer, tc.answer)
			}
		})
	}
}

// A request to a human that waits for its key while the agent gives up returns without
// asking anyone, recorded as a request given up.
func TestARequestGivenUpWhileWaitingForItsKey(t *testing.T) {
	h, f := pendingHarness(t)
	h.putMandate(kitchenLightAsk)
	ctx, cancel := context.WithCancel(context.Background())
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if !errors.Is(err, errAsk) {
		t.Fatal(err)
	}
	unlock, err := h.gw.lockKey(context.Background(), h.agent.ClientID, directKey)
	if err != nil {
		t.Fatal(err)
	}
	defer unlock()
	done := make(chan error, 1)
	go func() {
		_, _, err := h.gw.askHuman(ctx, h.agent, h.token, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"}, "", directKey)
		done <- err
	}()
	waitFor(t, func() bool { return h.gw.keyLocks.users(h.agent.ClientID+"\x00"+directKey) == 2 })
	cancel()
	if err := within(t, "the request given up", done); err == nil || err.Error() != codeFailed {
		t.Errorf("askHuman = %v", err)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "abandoned" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if n := len(f.requests()); n != 0 {
		t.Errorf("%d asked", n)
	}
}

// keyReadFails is a key store whose read of a key fails: the store with err, or, with err
// nil, the agent gives up meanwhile (giveUp) and the read ends with its context.
type keyReadFails struct {
	Keys
	err    error
	giveUp func()
}

func (k keyReadFails) Key(ctx context.Context, _, _ string, _ time.Time) (intent.Keyed, bool, error) {
	if k.err != nil {
		return intent.Keyed{}, false, k.err
	}
	k.giveUp()
	return intent.Keyed{}, false, fmt.Errorf("%w: %w", intent.ErrStore, ctx.Err())
}

// A request to a human whose idempotency key cannot be read tells the causes apart as a
// direct action does (keyFailed): a fault of the key store is idempotency_store, one of
// the approval journal journal_unavailable, also when the store's own bound ended the
// read while the agent still waited; only an agent that gave up meanwhile is abandoned;
// nobody is asked.
func TestARequestWhoseKeyCannotBeReadSaysWhy(t *testing.T) {
	for name, tc := range map[string]struct {
		err    error
		answer string
		code   string
	}{
		"key store fault": {errors.New("disk I/O error"), codeUnavailable, errIdempotencyStore},
		"agent gave up":   {nil, codeFailed, errAbandoned},
		// The store's own bound, while the agent still waits, is no request given up.
		"key store timed out":        {fmt.Errorf("%w: %w", intent.ErrStore, context.DeadlineExceeded), codeUnavailable, errIdempotencyStore},
		"approval journal timed out": {fmt.Errorf("%w: %w", approval.ErrJournal, context.DeadlineExceeded), codeUnavailable, errJournal},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := pendingHarness(t)
			h.putMandate(kitchenLightAsk)
			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
			if !errors.Is(err, errAsk) {
				t.Fatal(err)
			}
			h.gw.mu.Lock()
			h.gw.cfg.Keys = keyReadFails{Keys: h.intents, err: tc.err, giveUp: cancel}
			h.gw.mu.Unlock()
			_, _, err = h.gw.askHuman(ctx, h.agent, h.token, d, plannedCall{EntityID: "light.kitchen", Category: "light", Action: "turn_on"}, "", directKey)
			if err == nil || err.Error() != tc.answer {
				t.Errorf("askHuman = %v", err)
			}
			if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != tc.code {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			if n := len(f.requests()); n != 0 {
				t.Errorf("%d asked", n)
			}
		})
	}
}

// The same after an approval: a token check that fails in the store ends the confirmed
// request as failed/token_unchecked, not as a revocation, and nothing is sent.
func TestATokenCheckAfterAnApprovalThatFailsIsNoRevocation(t *testing.T) {
	h, f := heldHarness(t, nil)
	ref, _ := pendingUnlock(t, h, f)
	h.gw.mu.Lock()
	h.gw.cfg.Agents = failingTokenCheck{h.agents}
	h.gw.mu.Unlock()
	id := f.heldIDs()[0]
	f.end(id, approvedNow(h))
	if out, errText := settledStatus(t, h, ref); statusText(out, errText) != codeUnavailable {
		t.Errorf("approval_status = %v, %q", out, errText)
	}
	if r := h.journalResult(id); r["status"] != "failed" || r["error"] != errTokenUnchecked || r["denied_by"] != nil {
		t.Errorf("journal result = %v", r)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls", n)
	}
}
