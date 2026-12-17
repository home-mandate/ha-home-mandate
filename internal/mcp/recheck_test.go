// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"fmt"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/ha"
)

// Tests of the checks right before the call to Home Assistant (recheck, execute) and of
// one command per device at a time (deviceLock).

// executingHook runs after once a confirmed request was marked executing: the latest
// moment before the call, after every check of afterApproval.
type executingHook struct {
	Journal
	after func()
}

func (s executingHook) Executing(ctx context.Context, id string, a audit.Approval) error {
	err := s.Journal.Executing(ctx, id, a)
	s.after()
	return err
}

// What changes between the decision and the call stops the call, for a direct and for a
// confirmed action, with the codes the checks after a confirmation use.
func TestChangesRightBeforeTheCall(t *testing.T) {
	for name, tc := range map[string]struct {
		change   func(h *harness)
		errText  string
		status   string
		deniedBy any
		errCode  any
	}{
		"emergency stop": {change: func(h *harness) { h.stop() },
			errText: "denied: emergency_stop", status: "denied", deniedBy: "emergency_stop"},
		"token revoked": {change: func(h *harness) {
			if _, err := h.db.Exec(`UPDATE tokens SET revoked_at = '2026-10-13T12:00:00Z'`); err != nil {
				h.t.Error(err)
			}
		}, errText: "denied: unauthorized", status: "denied", deniedBy: "authentication"},
		"mandate changed": {change: func(h *harness) {
			if _, err := h.mandates.Put(context.Background(), mandateDoc(h.t, h.agent.ClientID, func(d map[string]any) {
				d["limits"] = map[string]any{"max_actions_per_hour": 61}
			}), admin); err != nil {
				h.t.Error(err)
			}
		}, errText: "denied: mandate_changed", status: "denied", deniedBy: "mandate"},
		"mandate revoked": {change: func(h *harness) { h.revokeMandate() },
			errText: "denied: mandate_changed", status: "denied", deniedBy: "mandate"},
		"clock wrong": {change: func(h *harness) { h.clock.set(true, nil) },
			errText: codeUnavailable, status: "failed", errCode: errClockBehind},
		"catalog not ready": {change: func(h *harness) { h.catalog.setReady(false) },
			errText: codeUnavailable, status: "failed", errCode: "ha_unavailable"},
		"Home Assistant gone": {change: func(h *harness) { h.ha.set(func(f *fakeHA) { f.connected = false }) },
			errText: codeUnavailable, status: "failed", errCode: "ha_unavailable"},
	} {
		check := func(t *testing.T, h *harness, errText string) {
			t.Helper()
			if errText != tc.errText {
				t.Errorf("answer = %q, want %q", errText, tc.errText)
			}
			if n := len(h.ha.recorded()); n != 0 {
				t.Errorf("%d calls reached Home Assistant", n)
			}
			if e := h.lastEntry(); path(e, "result", "status") != tc.status || path(e, "result", "denied_by") != tc.deniedBy ||
				path(e, "result", "error") != tc.errCode {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
		}
		t.Run("direct: "+name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.intentsOverride = hookedIntents{h.intents, func() { tc.change(h) }}
			h.url = h.serve(h.log)
			_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
			check(t, h, errText)
			if n := h.intentCount(); n != 0 {
				t.Errorf("intents = %d, want none", n)
			}
		})
		t.Run("confirmed: "+name, func(t *testing.T) {
			f := &fakeApprover{result: approval.Result{ID: requestID, Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
			h := newHarness(t, nil)
			f.journal, h.approver = h.journal, f
			h.journalOverride = executingHook{h.journal, func() { tc.change(h) }}
			h.url = h.serve(h.log)
			check(t, h, unlock(h, nil))
			if path(h.lastEntry(), "approval", "outcome") != "approved" {
				t.Errorf("audit entry = %s", mustJSON(h.lastEntry()))
			}
			if r := h.journalResult(requestID); r["status"] != tc.status {
				t.Errorf("journal result = %v", r)
			}
		})
	}
}

// A confirmation that expires while the call waits for its turn is not executed.
func TestAConfirmationExpiringRightBeforeTheCall(t *testing.T) {
	f := &fakeApprover{result: approval.Result{ID: requestID, Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, nil)
	f.journal, h.approver = h.journal, f
	h.journalOverride = executingHook{h.journal, func() { h.now.advance(time.Hour) }}
	h.url = h.serve(h.log)
	if errText := unlock(h, nil); errText != "denied: approval_expired" {
		t.Errorf("perform_action = %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant", n)
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "approval" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
}

// addLight adds a light the voice assistant may switch directly.
func (h *harness) addLight(entityID string) {
	h.addDevice(catalog.Device{EntityID: entityID, Category: "light", State: "off"})
}

// quiet fails the test if ch delivers within a short while: nothing is to happen.
func quiet[T any](t *testing.T, what string, ch <-chan T) {
	t.Helper()
	select {
	case <-ch:
		t.Fatalf("%s happened", what)
	case <-time.After(150 * time.Millisecond):
	}
}

// Two commands on one device do not reach Home Assistant at the same time; the second
// goes out when the first has returned.
func TestOneCommandPerDeviceAtATime(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	second := h.turnOn("light.kitchen")
	quiet(t, "a second call on the same device while the first runs", started)
	release()
	within(t, "second call to Home Assistant", started)
	for _, c := range []<-chan string{first, second} {
		if errText := within(t, "call", c); errText != "" {
			t.Errorf("call: %q", errText)
		}
	}
	if n := len(h.ha.recorded()); n != 2 {
		t.Errorf("%d calls, want 2", n)
	}
}

// A slow call on one device holds up no call on another, and no emergency stop.
func TestASlowDeviceHoldsUpNoOtherDevice(t *testing.T) {
	h := newHarness(t, nil)
	h.addLight("light.hallway")
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "call on the kitchen light", started)
	other := h.turnOn("light.hallway")
	within(t, "call on the hallway light", started)
	h.stop()
	if errText := within(t, "request after the stop", h.turnOn("light.hallway")); errText != "denied: emergency_stop" {
		t.Errorf("request after the stop: %q", errText)
	}
	release()
	for _, c := range []<-chan string{first, other} {
		if errText := within(t, "call", c); errText != "" {
			t.Errorf("call: %q", errText)
		}
	}
}

// A command that waited for its turn is checked again when it gets it: an emergency stop
// pressed meanwhile stops it.
func TestACommandThatWaitedSeesTheStop(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	second := h.turnOn("light.kitchen")
	waitFor(t, func() bool { return h.intentCount() == 2 }) // the second waits for its turn
	h.stop()
	release()
	if errText := within(t, "first call", first); errText != "" {
		t.Errorf("first call: %q", errText)
	}
	if errText := within(t, "second call", second); errText != "denied: emergency_stop" {
		t.Errorf("second call: %q", errText)
	}
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// A request given up while it waits for its turn ends without a call, and its intent ends
// with an entry.
func TestARequestGivenUpWhileWaitingForItsTurn(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang()
	defer release()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)

	ctx, cancel := context.WithCancel(context.Background())
	d, err := h.gw.enforce(ctx, h.agent, h.gw.lookUp("light.kitchen"), "turn_on", nil, nil)
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() {
		_, _, err := h.gw.execute(ctx, h.agent, d, ha.ServiceCall{Domain: "light", Service: "turn_on", EntityID: "light.kitchen"},
			approvalRef{}, guard{token: h.token})
		done <- err
	}()
	waitFor(t, func() bool { return h.intentCount() == 2 })
	cancel()
	if err := within(t, "the request given up", done); err == nil || err.Error() != codeFailed {
		t.Errorf("execute = %v", err)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "ha_unavailable" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	release()
	within(t, "first call", first)
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// Two agents' confirmations of opening one garage door at almost the same time: the
// second passed its check after the confirmation while the first was being sent, and
// waits for its turn; when it gets it, the door is opening, and it is not sent
// (already_in_state).
func TestTwoConfirmationsAtOnceOpenTheGarageOnce(t *testing.T) {
	f := &fakeApprover{hold: true}
	rule := func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-garage", "resource": map[string]any{"category": "cover"},
			"actions": []any{"open", "close"}, "decision": "ask"}}, d["rules"].([]any)...)
	}
	h := newHarness(t, rule)
	h.addDevice(catalog.Device{EntityID: "cover.garage_door", Category: "cover", State: "closed"})
	f.journal, h.approver, h.approvalWait = h.journal, f, 50*time.Millisecond
	h.url = h.serve(h.log)
	other, err := h.agents.Register(context.Background(), "Second assistant", admin)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.mandates.Put(context.Background(), mandateDoc(t, other.ClientID, func(d map[string]any) { d["id"] = "m-second"; rule(d) }), admin); err != nil {
		t.Fatal(err)
	}
	open := map[string]any{"entity_id": "cover.garage_door", "action": "open"}
	a, _ := h.call(h.session(), "perform_action", open)
	b, _ := h.call(h.sessionWith(h.issue(other.ClientID)), "perform_action", open)
	if a["status"] != "pending" || b["status"] != "pending" {
		t.Fatalf("a = %v, b = %v", a, b)
	}
	// The door reports opening once Home Assistant has carried the call out.
	ch, gate := make(chan struct{}, 4), make(chan struct{})
	h.ha.set(func(f *fakeHA) {
		f.onCall = func() {
			ch <- struct{}{}
			<-gate
			h.setState("cover.garage_door", "opening")
		}
	})
	defer func() {
		select {
		case <-gate:
		default:
			close(gate)
		}
	}()
	first, second := fmt.Sprintf("%032x", 1), fmt.Sprintf("%032x", 2)
	f.end(first, approvedNow(h))
	within(t, "first call to Home Assistant", ch)
	f.end(second, approvedNow(h))
	waitFor(t, func() bool { state, _ := h.journalRow(second); return state == "executing" })
	quiet(t, "a second call on the garage door", ch)
	close(gate)

	if out, errText := settledStatus(t, h, a["approval_id"]); statusText(out, errText) != statusExecuted {
		t.Errorf("first = %v, %q", out, errText)
	}
	out, errText := h.call(h.sessionWith(h.issue(other.ClientID)), "approval_status", map[string]any{"approval_id": b["approval_id"]})
	for i := 0; out["status"] == statusPending && i < 50; i++ {
		time.Sleep(20 * time.Millisecond)
		out, errText = h.call(h.sessionWith(h.issue(other.ClientID)), "approval_status", map[string]any{"approval_id": b["approval_id"]})
	}
	if statusText(out, errText) != codeFailed+": "+errAlreadyInState {
		t.Errorf("second = %v, %q", out, errText)
	}
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if r := h.journalResult(second); r["status"] != "failed" || r["error"] != errAlreadyInState {
		t.Errorf("journal result of the second = %v", r)
	}
}

// A command waits for its turn at most CallTimeout: then it is not sent (device_busy).
func TestTheWaitForATurnIsBounded(t *testing.T) {
	h := newHarness(t, nil)
	started, release := h.hang() // ignores the call's end: holds the turn until released
	defer release()
	h.gw.mu.Lock()
	h.gw.cfg.CallTimeout = 50 * time.Millisecond
	h.gw.mu.Unlock()
	first := h.turnOn("light.kitchen")
	within(t, "first call to Home Assistant", started)
	if errText := within(t, "second call", h.turnOn("light.kitchen")); errText != codeFailed+": "+errDeviceBusy {
		t.Errorf("second call = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errDeviceBusy {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	release()
	within(t, "first call", first)
	if n := len(h.ha.recorded()); n != 1 {
		t.Errorf("%d calls, want 1", n)
	}
	if h.intentCount() != 0 {
		t.Errorf("%d intents left", h.intentCount())
	}
}

// The turns are kept only while commands hold or wait for them.
func TestTurnsAreDroppedWhenNoCommandWaits(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	end, err := h.gw.deviceTurn(ctx, h.agent.ClientID, "light.kitchen")
	if err != nil {
		t.Fatal(err)
	}
	waiting, cancel := context.WithCancel(ctx)
	got := make(chan error, 1)
	go func() {
		_, err := h.gw.deviceTurn(waiting, h.agent.ClientID, "light.kitchen")
		got <- err
	}()
	waitFor(t, func() bool { return h.gw.gates.users("light.kitchen") == 2 })
	cancel()
	if err := within(t, "a wait given up", got); !errors.Is(err, context.Canceled) {
		t.Errorf("deviceTurn = %v", err)
	}
	other, err := h.gw.deviceTurn(ctx, h.agent.ClientID, "light.hallway")
	if err != nil {
		t.Fatal(err)
	}
	other()
	end()
	if n := h.gw.gates.size(); n != 0 {
		t.Errorf("%d turns left", n)
	}
}

// stopDuringTheTokenCheck presses the emergency stop right before the token is checked
// again, which then refuses as well.
type stopDuringTheTokenCheck struct {
	Authenticator
	stop func()
}

func (s stopDuringTheTokenCheck) StillAuthorized(ctx context.Context, token, resource string) (agent.Agent, error) {
	s.stop()
	return s.Authenticator.StillAuthorized(ctx, token, resource)
}

// A stop pressed between the stop's read and the token's check is named as the stop.
func TestAStopDuringTheTokenCheckIsTheStop(t *testing.T) {
	h := newHarness(t, nil)
	h.gw.cfg.Agents = stopDuringTheTokenCheck{Authenticator: h.agents, stop: h.stop}
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("perform_action = %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "emergency_stop" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
}

// tokenCheckWithoutStop checks the token again without looking at the emergency stop,
// which the interface does not promise.
type tokenCheckWithoutStop struct {
	Authenticator
	agent agent.Agent
}

func (s tokenCheckWithoutStop) StillAuthorized(context.Context, string, string) (agent.Agent, error) {
	return s.agent, nil
}

// The stop is read right before the call on its own, whatever the token check knows of it.
func TestTheStopIsReadRightBeforeTheCall(t *testing.T) {
	h := newHarness(t, nil)
	h.intentsOverride = hookedIntents{h.intents, h.stop}
	h.url = h.serve(h.log)
	h.gw.cfg.Agents = tokenCheckWithoutStop{Authenticator: h.agents, agent: h.agent}
	if errText := within(t, "perform_action", h.turnOn("light.kitchen")); errText != "denied: emergency_stop" {
		t.Errorf("perform_action = %q", errText)
	}
	if n := len(h.ha.recorded()); n != 0 {
		t.Errorf("%d calls reached Home Assistant", n)
	}
}

// A temperature confirmed in one unit is not sent in another, also when the household's
// unit changes while the confirmed command waits for its turn: the same result as after
// the confirmation (TestTemperatureUnitChangedWhileTheHumanDecides).
func TestTemperatureUnitChangedRightBeforeTheCall(t *testing.T) {
	f := &fakeApprover{result: approval.Result{ID: requestID, Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "ask"},
		}
	})
	f.journal, h.approver = h.journal, f
	h.journalOverride = executingHook{h.journal, func() { h.setUnit("°F") }}
	h.url = h.serve(h.log)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature": 21.0}})
	if errText != codeUnavailable || len(h.ha.recorded()) != 0 {
		t.Errorf("perform_action = %q, %d calls", errText, len(h.ha.recorded()))
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != errTemperatureUnitChanged ||
		path(e, "approval", "outcome") != "approved" {
		t.Errorf("audit entry = %s", mustJSON(e))
	}
	if r := h.journalResult(requestID); r["status"] != "failed" || r["error"] != errTemperatureUnitChanged {
		t.Errorf("journal result = %v", r)
	}
}
