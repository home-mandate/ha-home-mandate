// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"encoding/json"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// Scenario 15, what a household would check by hand after an update. The stop, the answers and
// the critical device; the restart of the platform is TestPlatformRestarts.
func TestScenario15SwitchesAroundAnEmergencyStop(t *testing.T) {
	s := newAgent(t, "Household switch", allows(house.HallLamp)).ready(t)
	ui := uiSignIn(t, house.Approver)
	t.Cleanup(func() { stop(ui, false, false) })
	for range 2 {
		action := toggle(stateOf(t, house.HallLamp))
		expectExecuted(t, s.perform(house.HallLamp, action))
		shows(t, house.HallLamp, strings.TrimPrefix(action, "turn_"))
	}
	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	stop(ui, true, false)
	expectError(t, s.perform(house.HallLamp, toggle(state)), "denied: emergency_stop")
	expectUntouched(t, house.HallLamp, state, before)
	stop(ui, false, false)
	expectExecuted(t, s.perform(house.HallLamp, toggle(state)))
	shows(t, house.HallLamp, strings.TrimPrefix(toggle(state), "turn_"))
}

func TestScenario15ApproverSaysYesThenNo(t *testing.T) {
	a := newAgent(t, "Household answers", asks(house.HallLamp))
	s := a.ready(t)
	state := stateOf(t, house.HallLamp)
	called := s.start(house.HallLamp, toggle(state))
	yes := requestOf(t, a.name)
	press(t, house.Approver, yes.approve)
	expectExecuted(t, s.settled(t, await(t, called)))
	shows(t, house.HallLamp, strings.TrimPrefix(toggle(state), "turn_"))
	eventually(t, "the answered request to leave the phone", func() bool { return !onPhone(t, yes) })

	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	called = s.start(house.HallLamp, toggle(state))
	press(t, house.Approver, requestOf(t, a.name).deny)
	expectError(t, s.settled(t, await(t, called)), "denied: approval_rejected")
	expectUntouched(t, house.HallLamp, state, before)
	expectLogged(t, field("entity_id", house.HallLamp), field("outcome", "rejected"), field("by", env.ids[house.Approver]), field("status", "denied"))
}

// onPhone tells whether the notification of r is still shown.
func onPhone(t *testing.T, r request) bool {
	t.Helper()
	return slices.ContainsFunc(theHouse(t).Notifications, func(n house.Notification) bool {
		return n.Shown && n.Phone == r.Phone && n.Message.Key == r.Message.Key
	})
}

// The lamp is marked critical while the request waits: the yes was given for something else.
// Nothing is executed, and the history of approvals and the log say so.
func TestScenario15DeviceBecomesCriticalWhileARequestWaits(t *testing.T) {
	a := newAgent(t, "Household critical", asks(house.HallLamp), patient)
	s := a.ready(t)
	ui := uiSignIn(t, house.Approver)
	mark := func(critical bool) {
		ui.ok(http.MethodPut, "devices/critical", map[string]any{"entity_id": house.HallLamp, "critical": critical}, nil)
	}
	t.Cleanup(func() { mark(false) })
	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	called := s.start(house.HallLamp, toggle(state))
	n := requestOf(t, a.name)
	mark(true)
	press(t, house.Approver, n.approve)
	if r := s.settled(t, await(t, called)); !strings.HasPrefix(r.err, "denied: approval_stale") {
		t.Errorf("after the yes: %v, %q", r.out, r.err)
	}
	expectUntouched(t, house.HallLamp, state, before)
	expectLogged(t, field("entity_id", house.HallLamp), field("outcome", "approved"), field("status", "denied"), field("error", "approval_stale"))
	var approvals struct {
		History []struct {
			EntityID string `json:"entity_id"`
			Outcome  string `json:"outcome"`
			Error    string `json:"error"`
		} `json:"history"`
	}
	ui.ok(http.MethodGet, "approvals", nil, &approvals)
	if h := approvals.History; len(h) == 0 || h[0].EntityID != house.HallLamp || h[0].Outcome != "approved" || h[0].Error != "approval_stale" {
		t.Errorf("history = %+v", h)
	}
}

// The platform goes away and comes back: the agent goes on without signing in again.
func TestScenario15PlatformRestarts(t *testing.T) {
	s := newAgent(t, "Household restart", allows(house.HallLamp)).ready(t)
	tell(t, "/disconnect", none{})
	tell(t, "/reconnect", none{})
	s.ready(t)
	action := toggle(stateOf(t, house.HallLamp))
	expectExecuted(t, s.perform(house.HallLamp, action))
	shows(t, house.HallLamp, strings.TrimPrefix(action, "turn_"))
}

// The platform goes away while a request waits, so an answer could get lost: once it is back,
// the request asks again with a note, and the answer counts, once.
func TestPlatformAwayAndBackAsksAgain(t *testing.T) {
	a := newAgent(t, "Asked again", asks(house.HallLamp), patient)
	s := a.ready(t)
	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	r := s.perform(house.HallLamp, toggle(state))
	id, n := pending(t, r), requestOf(t, a.name)
	tell(t, "/disconnect", none{})
	tell(t, "/reconnect", none{})
	again := notified(t, "the request again", func(m house.Notification) bool {
		return m.Message.Key == n.Message.Key && strings.Contains(m.Message.Body, "may not have arrived")
	})
	if c := again.Message.Choices; len(c) != 2 || c[0].ID != n.approve {
		t.Fatalf("choices of the request sent again = %+v", c)
	}
	expectUntouched(t, house.HallLamp, state, before)
	press(t, house.Approver, n.approve)
	expectExecuted(t, s.outcome(t, id))
	shows(t, house.HallLamp, strings.TrimPrefix(toggle(state), "turn_"))
	if now := commandsTo(t, house.HallLamp); len(now) != len(before)+1 {
		t.Errorf("commands = %q, want one after %q", now, before)
	}
}

// The approver removes the notification of an open request: it comes back once, and the answer
// counts.
func TestDismissedRequestComesBack(t *testing.T) {
	a := newAgent(t, "Dismissed request", asks(house.HallLamp), patient)
	s := a.ready(t)
	called := s.start(house.HallLamp, toggle(stateOf(t, house.HallLamp)))
	n := requestOf(t, a.name)
	tell(t, "/dismiss", map[string]string{"user": house.Approver, "key": n.Message.Key})
	if onPhone(t, n) {
		t.Fatal("still shown after the dismissal")
	}
	eventually(t, "the request to come back", func() bool { return onPhone(t, n) })
	press(t, house.Approver, n.approve)
	expectExecuted(t, s.settled(t, await(t, called)))
}

// What changes in the house reaches the agents: names, a device out of reach, and a device
// that refuses a command.
func TestTheHouseChanges(t *testing.T) {
	s := newAgent(t, "House watcher", allows(house.KitchenLamp)).ready(t)
	listed := func(text string) func() bool {
		return func() bool {
			data, err := json.Marshal(s.call("list_devices", nil).out)
			return err == nil && strings.Contains(string(data), text)
		}
	}
	tell(t, "/rename-device", map[string]string{"device": house.KitchenLamp, "name": "Counter lamp"})
	eventually(t, "the new name of the lamp", listed("Counter lamp"))
	tell(t, "/rename-area", map[string]string{"area": "kitchen", "name": "Pantry"})
	eventually(t, "the new name of the area", listed("Pantry"))
	tell(t, "/rename-device", map[string]string{"device": house.KitchenLamp, "name": "Kitchen lamp"})
	tell(t, "/rename-area", map[string]string{"area": "kitchen", "name": "Kitchen"})

	state := stateOf(t, house.KitchenLamp)
	tell(t, "/available", map[string]any{"device": house.KitchenLamp, "available": false})
	eventually(t, "the lamp to be unavailable", func() bool {
		return text(s.call("get_state", map[string]any{"entity_id": house.KitchenLamp}).out, "state") == "unavailable"
	})
	tell(t, "/available", map[string]any{"device": house.KitchenLamp, "available": true})
	eventually(t, "the lamp to be back", func() bool {
		return text(s.call("get_state", map[string]any{"entity_id": house.KitchenLamp}).out, "state") == state
	})

	tell(t, "/next", map[string]string{"fault": string(house.FaultFail)})
	if r := s.perform(house.KitchenLamp, toggle(state)); !strings.HasPrefix(r.err, "failed") {
		t.Errorf("a command the house refused: %v, %q", r.out, r.err)
	}
	expectLogged(t, field("entity_id", house.KitchenLamp), field("status", "failed"))
	expectExecuted(t, s.perform(house.KitchenLamp, toggle(state)))
}
