// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// promptly bounds what must not wait for a call to Home Assistant that is under way. It is
// far above a write to the database and far below the time such a call may take.
const promptly = 3 * time.Second

// hang makes every call to Home Assistant wait until release is called; started receives
// one value for each call that reached Home Assistant. Defer release: a session waits for
// its calls when the test's cleanup closes it.
func (h *harness) hang() (started <-chan struct{}, release func()) {
	h.t.Helper()
	ch, gate := make(chan struct{}, 100), make(chan struct{})
	var once sync.Once
	release = func() { once.Do(func() { close(gate) }) }
	h.ha.set(func(f *fakeHA) {
		f.onCall = func() {
			ch <- struct{}{}
			<-gate
		}
	})
	return ch, release
}

// turnOn calls perform_action in the background and delivers the error text.
func (h *harness) turnOn(entityID string) <-chan string {
	s, done := h.session(), make(chan string, 1)
	go func() {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": entityID, "action": "turn_on"})
		done <- errText
	}()
	return done
}

func within[T any](t *testing.T, what string, ch <-chan T) T {
	t.Helper()
	select {
	case v := <-ch:
		return v
	case <-time.After(promptly):
		t.Fatalf("%s: nothing after %s", what, promptly)
		panic("unreachable")
	}
}

// stop activates the emergency stop and fails the test if that takes long.
func (h *harness) stop() {
	h.t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), promptly)
	defer cancel()
	if _, err := h.agents.SetEmergencyStop(ctx, true, admin); err != nil {
		h.t.Fatalf("emergency stop while Home Assistant is slow: %v", err)
	}
}

// The emergency stop takes effect while calls to Home Assistant are under way, however
// long they take, and nothing is sent after it. The calls are on three devices: on one
// device, one command goes out at a time (recheck_test.go).
func TestEmergencyStopDoesNotWaitForHomeAssistant(t *testing.T) {
	h := newHarness(t, nil)
	h.addLight("light.hallway")
	h.addLight("light.porch")
	started, release := h.hang()
	defer release()
	var calls []<-chan string
	for _, light := range []string{"light.kitchen", "light.hallway", "light.porch"} {
		calls = append(calls, h.turnOn(light))
		within(t, "call to Home Assistant", started)
	}

	h.stop()

	if errText := within(t, "request after the stop", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("request after the stop: %q", errText)
	}
	release()
	for _, c := range calls {
		if errText := within(t, "call under way", c); errText != "" {
			t.Errorf("call that was under way: %q", errText)
		}
	}
	if n := len(h.ha.recorded()); n != 3 {
		t.Errorf("%d calls reached Home Assistant, want the 3 from before the stop", n)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
	if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
		t.Errorf("audit log = %+v, %v", r, err)
	}
}

// A slow device does not hold up the other requests of the agents: reads of it, and
// actions on other devices (one on the same device waits for its turn, recheck_test.go).
func TestASlowCallHoldsUpNoOtherRequest(t *testing.T) {
	h := newHarness(t, nil)
	h.addLight("light.hallway")
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "call to Home Assistant", started)

	read, s := make(chan string, 1), h.session()
	go func() {
		_, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"})
		read <- errText
	}()
	if errText := within(t, "get_state", read); errText != "" {
		t.Errorf("get_state: %q", errText)
	}
	second := h.turnOn("light.hallway")
	within(t, "second call to Home Assistant", started)
	release()
	for _, c := range []<-chan string{first, second} {
		if errText := within(t, "slow call", c); errText != "" {
			t.Errorf("slow call: %q", errText)
		}
	}
}

// A request that passed every check before the stop is refused right before it is sent.
func TestEmergencyStopRightBeforeTheCall(t *testing.T) {
	h := newHarness(t, nil)
	h.intentsOverride = hookedIntents{h.intents, h.stop} // the latest moment before the call
	h.url = h.serve(h.log)
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("perform_action: %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant after the stop", n)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "denied" || path(e, "result", "denied_by") != "emergency_stop" {
		t.Errorf("audit entry = %v", e)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// stoppingJournal does the same for a confirmed action, whose journal row is its intent.
type stoppingJournal struct {
	Journal
	stop func()
}

func (s stoppingJournal) Executing(ctx context.Context, id string, a audit.Approval) error {
	err := s.Journal.Executing(ctx, id, a)
	s.stop()
	return err
}

func TestEmergencyStopRightBeforeAConfirmedCall(t *testing.T) {
	f := &fakeApprover{result: approval.Result{ID: requestID, Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, nil)
	f.journal, h.approver, h.journalOverride = h.journal, f, stoppingJournal{h.journal, h.stop}
	h.url = h.serve(h.log)
	if errText := unlock(h, nil); errText != "denied: emergency_stop" {
		t.Errorf("perform_action: %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant after the stop", n)
	}
	if e := h.lastEntry(); path(e, "approval", "outcome") != "approved" || path(e, "result", "denied_by") != "emergency_stop" {
		t.Errorf("audit entry = %v", e)
	}
	if state, _ := h.journalRow(requestID); state != "ended" {
		t.Errorf("journal row = %s", state)
	}
}

// unreadableBeforeTheCall answers the stop once, then fails.
type unreadableBeforeTheCall struct {
	Authenticator
	reads atomic.Int32
}

func (u *unreadableBeforeTheCall) EmergencyStopActive(ctx context.Context) (bool, error) {
	if u.reads.Add(1) > 1 {
		return false, context.DeadlineExceeded
	}
	return u.Authenticator.EmergencyStopActive(ctx)
}

// A stop that cannot be read right before the call counts as active.
func TestUnreadableStopRightBeforeTheCall(t *testing.T) {
	h := newHarness(t, nil)
	h.gw.cfg.Agents = &unreadableBeforeTheCall{Authenticator: h.agents}
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("perform_action: %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant", n)
	}
}

// The log fails while Home Assistant executes: the agent learns the truth, and the intent
// stays, so that the next start records the execution as outcome_unknown.
func TestAnExecutionTheLogCannotRecordKeepsItsIntent(t *testing.T) {
	h := newHarness(t, nil)
	var logs safeBuffer
	h.logger = slog.New(slog.NewTextHandler(&logs, nil))
	auditor := &flakyAuditor{log: h.log}
	h.url = h.serve(auditor)
	h.ha.set(func(f *fakeHA) { f.onCall = func() { auditor.down.Store(true) } })
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "" || out["status"] != "executed" {
		t.Errorf("perform_action = %v, %q", out, errText)
	}
	if h.intentCount() != 1 {
		t.Errorf("intents = %d, want the one of the execution", h.intentCount())
	}
	if !strings.Contains(logs.String(), "action executed but its audit entry was lost") {
		t.Errorf("log = %s", logs.String())
	}
	if n, err := h.intents.Recover(context.Background(), h.log); err != nil || n != 1 {
		t.Fatalf("Recover = %d, %v", n, err)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "outcome_unknown" {
		t.Errorf("audit entry after the restart = %v", e)
	}
}

// Many requests and the stop at once: every request is either executed and recorded as
// such, denied, or busy (one waiting command per agent and device; nothing sent), and once
// the stop has returned no new request is sent.
func TestEmergencyStopAmongManyRequests(t *testing.T) {
	h := newHarness(t, nil)
	const requests = 24
	results := make(chan string, requests)
	for range requests {
		s := h.session()
		go func() {
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			results <- errText
		}()
	}
	h.stop()
	after := within(t, "request after the stop", h.turnOn("light.kitchen"))
	if after != "denied: emergency_stop" {
		t.Errorf("request after the stop: %q", after)
	}
	executed := 0
	for range requests {
		switch errText := within(t, "request", results); errText {
		case "":
			executed++
		case "denied: emergency_stop", codeFailed + ": " + errDeviceBusy:
		default:
			t.Errorf("request: %q", errText)
		}
	}
	if n := len(h.ha.recorded()); n != executed {
		t.Errorf("%d calls reached Home Assistant, %d answered as executed", n, executed)
	}
	if n := strings.Count(h.auditLog(), `"status":"executed"`); n != executed {
		t.Errorf("%d entries executed, want %d", n, executed)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// hookedIntents runs after once an intent was stored.
type hookedIntents struct {
	Intents
	after func()
}

func (s hookedIntents) Begin(ctx context.Context, e audit.Entry) (string, error) {
	id, err := s.Intents.Begin(ctx, e)
	s.after()
	return id, err
}

// A request that its agent gives up right before the call is no emergency stop: the audit
// log does not claim one, nor Home Assistant unavailable (failed/abandoned).
func TestAnAbandonedRequestIsNoEmergencyStop(t *testing.T) {
	h := newHarness(t, nil)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	h.gw.cfg.Intents = hookedIntents{h.intents, cancel}
	h.ha.set(func(f *fakeHA) { f.err = context.Canceled }) // as the client does with a cancelled request
	dev, _ := h.catalog.Lookup("light.kitchen")
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp(dev.EntityID), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	_, _, err = h.gw.execute(ctx, h.agent, d, hass.ServiceCall{Domain: "light", Service: "turn_on", EntityID: dev.EntityID}, approvalRef{}, guard{token: h.token})
	if err == nil || strings.Contains(err.Error(), "emergency_stop") {
		t.Errorf("execute = %v", err)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errAbandoned || path(e, "result", "denied_by") != nil {
		t.Errorf("audit entry = %v", e)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// stopThenFail is the real log that fails from the moment the entry was checked.
type stopThenFail struct{ *flakyAuditor }

func (s stopThenFail) Recordable(ctx context.Context, e audit.Entry) error {
	err := s.flakyAuditor.Recordable(ctx, e)
	s.down.Store(true)
	return err
}

// A refusal by the stop that the log cannot take is kept like any other denial: nothing was
// sent, so the intent must not turn into an execution with an unknown outcome.
func TestAStopTheLogCannotRecordIsWrittenLater(t *testing.T) {
	h := newHarness(t, nil)
	auditor := &flakyAuditor{log: h.log}
	h.intentsOverride = hookedIntents{h.intents, h.stop}
	h.url = h.serve(stopThenFail{auditor})
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("perform_action: %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant after the stop", n)
	}

	auditor.down.Store(false)
	h.gw.flushDeferred(context.Background())
	if e := h.lastEntry(); path(e, "result", "status") != "denied" || path(e, "result", "denied_by") != "emergency_stop" {
		t.Errorf("audit entry = %v", e)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left; the next start would record an execution", h.intentCount())
	}
}
