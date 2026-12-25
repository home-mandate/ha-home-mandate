// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"context"
	"net/http"
	"strings"
	"testing"
	"time"
)

// What a household would check by hand after an update: switching, an answer of either
// kind, the emergency stop, a device that becomes critical while a request waits, and a
// restart of Home Assistant. householdLight belongs to this file only.
const householdLight = "light.living_room_rgbww_lights"

// allowRule lets the agent switch entityID without asking.
func allowRule(entityID string) func(map[string]any) {
	return func(d map[string]any) {
		askRule(entityID)(d)
		d["rules"].([]any)[0].(map[string]any)["decision"] = "allow"
	}
}

// shows waits until entityID has the state that action leads to.
func shows(t *testing.T, entityID, action string) {
	t.Helper()
	want := strings.TrimPrefix(action, "turn_")
	eventually(t, entityID+" "+want, 15*time.Second, func() bool { return haState(t, entityID) == want })
}

// On and off as allowed; during the emergency stop nothing moves; once it is lifted the
// same agent switches again.
func TestHouseholdSwitchesAroundAnEmergencyStop(t *testing.T) {
	s := session(t, newAgent(t, "Household switch", allowRule(householdLight)))
	ready(t, s)
	perform := func(action string) (map[string]any, string) {
		return call(t, s, "perform_action", map[string]any{"entity_id": householdLight, "action": action})
	}
	for range 2 {
		action := toggle(haState(t, householdLight))
		if out, errText := perform(action); errText != "" || out["status"] != "executed" {
			t.Fatalf("%s = %v, %q", action, out, errText)
		}
		shows(t, householdLight, action)
	}

	before := haState(t, householdLight)
	t.Cleanup(func() { cli(t, "", "emergency-stop", "off") })
	cli(t, "", "emergency-stop", "on")
	if _, errText := perform(toggle(before)); errText != "denied: emergency_stop" {
		t.Errorf("during the stop: %q", errText)
	}
	time.Sleep(2 * time.Second) // time for a command that should not exist to arrive
	if state := haState(t, householdLight); state != before {
		t.Errorf("%s went from %q to %q during the stop", householdLight, before, state)
	}

	cli(t, "", "emergency-stop", "off")
	if out, errText := perform(toggle(before)); errText != "" || out["status"] != "executed" {
		t.Fatalf("after the stop: %v, %q", out, errText)
	}
	shows(t, householdLight, toggle(before))
}

// The approver answers yes, then no: the first is executed, the second changes nothing.
func TestHouseholdApproverSaysYesThenNo(t *testing.T) {
	notes := watchNotifications(t)
	s := session(t, newAgent(t, "Household answers", askRule(householdLight)))
	ready(t, s)

	yes := toggle(haState(t, householdLight))
	id, n := pendingRequest(t, s, notes, householdLight, yes)
	answer(t, adminApprover, n.Actions[0])
	if r := settled(t, s, pendingResult(id)); r.errText != "" || r.out["status"] != "executed" {
		t.Fatalf("after yes: %v, %q", r.out, r.errText)
	}
	shows(t, householdLight, yes)

	before := haState(t, householdLight)
	id, n = pendingRequest(t, s, notes, householdLight, toggle(before))
	if !strings.HasPrefix(n.Actions[1], "HM_DENY_") {
		t.Fatalf("second button = %q", n.Actions[1])
	}
	answer(t, adminApprover, n.Actions[1])
	if r := settled(t, s, pendingResult(id)); r.errText != "denied: approval_rejected" {
		t.Errorf("after no: %v, %q", r.out, r.errText)
	}
	if state := haState(t, householdLight); state != before {
		t.Errorf("%s went from %q to %q after a no", householdLight, before, state)
	}
	if !hasLine(auditLog(t), `"entity_id":"`+householdLight+`"`, `"outcome":"rejected"`, `"by":"`+env.users[adminApprover].id+`"`, `"status":"denied"`) {
		t.Error("the no is not in the audit log")
	}
}

// The light is marked critical while the request waits: the yes was given for something
// else, so nothing is executed, and the history says so instead of "approved" (issue #263).
func TestHouseholdDeviceBecomesCriticalWhileARequestWaits(t *testing.T) {
	notes := watchNotifications(t)
	s := session(t, newAgent(t, "Household critical", askRule(householdLight)))
	ready(t, s)
	ui := uiLogin(t, adminApprover)
	mark := func(critical bool) {
		ui.ok(http.MethodPut, "api/devices/critical", map[string]any{"entity_id": householdLight, "critical": critical}, nil)
	}
	before := haState(t, householdLight)
	id, n := pendingRequest(t, s, notes, householdLight, toggle(before))
	var approvals struct {
		History []struct {
			EntityID string `json:"entity_id"`
			Outcome  string `json:"outcome"`
			Error    string `json:"error"`
		} `json:"history"`
		Open []struct {
			ID       string `json:"id"`
			EntityID string `json:"entity_id"`
		} `json:"open"`
	}
	ui.ok(http.MethodGet, "api/approvals", nil, &approvals)
	request := "" // its ID in the UI, another than the agent's
	for _, r := range approvals.Open {
		if r.EntityID == householdLight {
			request = r.ID
		}
	}
	if request == "" {
		t.Fatalf("no open request in the UI: %+v", approvals.Open)
	}
	t.Cleanup(func() { mark(false) })
	mark(true)
	answer(t, adminApprover, n.Actions[0])
	if r := settled(t, s, pendingResult(id)); !strings.HasPrefix(r.errText, "denied: approval_stale") {
		t.Errorf("after the yes: %v, %q", r.out, r.errText)
	}
	if state := haState(t, householdLight); state != before {
		t.Errorf("%s went from %q to %q", householdLight, before, state)
	}
	if !hasLine(auditLog(t), `"entity_id":"`+householdLight+`"`, `"outcome":"approved"`, `"status":"denied"`, `"error":"approval_stale"`) {
		t.Error("no denied/approval_stale entry in the audit log")
	}
	ui.ok(http.MethodGet, "api/approvals", nil, &approvals)
	if len(approvals.History) == 0 || approvals.History[0].EntityID != householdLight ||
		approvals.History[0].Outcome != "approved" || approvals.History[0].Error != "approval_stale" {
		t.Errorf("history = %+v", approvals.History)
	}
	var page struct{ Status, Outcome, Error string }
	ui.ok(http.MethodGet, "api/approvals/"+request, nil, &page)
	if page.Status != "closed" || page.Outcome != "approved" || page.Error != "approval_stale" {
		t.Errorf("page of the request = %+v", page)
	}
}

// Home Assistant restarts: the gateway connects again by itself, and the agent, still
// signed in, switches as before.
func TestHouseholdSwitchesAfterHomeAssistantRestarts(t *testing.T) {
	s := session(t, newAgent(t, "Household restart", allowRule(householdLight)))
	ready(t, s)
	if _, err := run("stop", "-t", "10", env.ha); err != nil {
		t.Fatal(err)
	}
	startHAAgain(t)
	ready(t, s)
	action := toggle(haState(t, householdLight))
	if out, errText := call(t, s, "perform_action", map[string]any{"entity_id": householdLight, "action": action}); errText != "" || out["status"] != "executed" {
		t.Fatalf("%s after the restart = %v, %q", action, out, errText)
	}
	shows(t, householdLight, action)
	// The gateway takes the directory only once Home Assistant says so (get_config state).
	if state := haCoreState(t); state != "RUNNING" {
		t.Errorf("Home Assistant's state = %q, want RUNNING", state)
	}
}

// haCoreState returns the state get_config gives: whether Home Assistant has started.
func haCoreState(t *testing.T) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.CloseNow()
	cfg, err := c.command(ctx, map[string]any{"type": "get_config"})
	if err != nil {
		t.Fatal(err)
	}
	state, _ := cfg.(map[string]any)["state"].(string)
	return state
}

// pendingResult is the pending answer for the request id, to wait for its end (settled).
func pendingResult(id string) toolResult {
	return toolResult{map[string]any{"status": "pending", "approval_id": id}, ""}
}
