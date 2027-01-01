// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// The mandatory scenarios (docs/TESTING.md section 3) by their numbers. 9 and 11 to 13 are
// below or in restart_test.go, 15 in household_test.go; 14, the update of a released version,
// needs two release images.

// Scenario 1: an agent is paired by code with the voice assistant mandate and switches a
// light; it is executed and logged.
func TestScenario01VoiceAssistantSwitchesALight(t *testing.T) {
	a := newAgent(t, "Voice assistant")
	s := a.ready(t)
	action := toggle(stateOf(t, house.KitchenLamp))
	before := commandsTo(t, house.KitchenLamp)
	expectExecuted(t, s.perform(house.KitchenLamp, action))
	shows(t, house.KitchenLamp, strings.TrimPrefix(action, "turn_"))
	if now := commandsTo(t, house.KitchenLamp); !slices.Equal(now, append(before, action)) {
		t.Errorf("commands = %q, want one more %s than %q", now, action, before)
	}
	// The agent reads the new state once the house reported it.
	eventually(t, "the agent to read the new state", func() bool {
		r := s.call("get_state", map[string]any{"entity_id": house.KitchenLamp})
		return text(r.out, "state") == strings.TrimPrefix(action, "turn_")
	})
	expectLogged(t, field("entity_id", house.KitchenLamp), field("status", "executed"), field("action", action))
	expectLogged(t, field("event", "agent.registered"), field("display_name", a.name), field("id", env.ids[house.Approver]))
}

// lockedDoor puts the front door back to locked: no mandate of these tests allows that, so an
// agent of its own does it.
func lockedDoor(t *testing.T) {
	t.Helper()
	if stateOf(t, house.FrontDoor) == "locked" {
		return
	}
	expectExecuted(t, newAgent(t, "Caretaker "+randomHex(2), first(ruleFor(house.FrontDoor, "allow", "lock"))).ready(t).perform(house.FrontDoor, "lock"))
	shows(t, house.FrontDoor, "locked")
}

// Scenario 2: open the door => request => admin-approver confirms => executed, once.
func TestScenario02ApprovedDoorOpens(t *testing.T) {
	a := newAgent(t, "Door helper")
	s := a.ready(t)
	lockedDoor(t)
	before := commandsTo(t, house.FrontDoor)
	called := s.start(house.FrontDoor, "unlock")
	n := requestOf(t, a.name)
	if !strings.Contains(n.Message.Body, "not verified: The parcel service is at the door") || !strings.Contains(n.Message.Body, "Front door") {
		t.Errorf("body of the request = %q", n.Message.Body)
	}
	expectUntouched(t, house.FrontDoor, "locked", before)
	press(t, house.Approver, n.approve)
	expectExecuted(t, s.settled(t, await(t, called)))
	shows(t, house.FrontDoor, "unlocked")
	if now := commandsTo(t, house.FrontDoor); !slices.Equal(now, append(before, "unlock")) {
		t.Errorf("commands = %q, want one unlock after %q", now, before)
	}
	expectLogged(t, field("entity_id", house.FrontDoor), field("outcome", "approved"), field("by", env.ids[house.Approver]), field("status", "executed"))
}

// Scenario 3: no answer => the call returns the pending result after HM_APPROVAL_WAIT,
// approval_status then the denial after the timeout of the mandate; the door stays closed.
func TestScenario03NoAnswerKeepsTheDoorClosed(t *testing.T) {
	a := newAgent(t, "Impatient")
	s := a.ready(t)
	lockedDoor(t)
	before := commandsTo(t, house.FrontDoor)
	start := time.Now()
	r := s.perform(house.FrontDoor, "unlock")
	id := pending(t, r)
	if took := time.Since(start); took < 5*time.Second || took >= 10*time.Second {
		t.Errorf("pending after %s, want it after 5 s and before the timeout", took)
	}
	expectUntouched(t, house.FrontDoor, "locked", before)
	expectError(t, s.outcome(t, id), "denied: approval_timeout")
	if took := time.Since(start); took < 10*time.Second {
		t.Errorf("timed out after %s, want 10 s", took)
	}
	expectUntouched(t, house.FrontDoor, "locked", before)
	expectLogged(t, field("entity_id", house.FrontDoor), field("outcome", "timeout"), field("denied_by", "approval"))
}

// Scenario 4: an answer of admin-other, an administrator who is no approver => discarded and
// denied, an "invalid approval" in the log, and the approver is warned. Who is refused is
// named as the platform reports them: no person of the gateway stands for them.
func TestScenario04AnswerFromANonApprover(t *testing.T) {
	a := newAgent(t, "Forged answer")
	s := a.ready(t)
	lockedDoor(t)
	before := commandsTo(t, house.FrontDoor)
	called := s.start(house.FrontDoor, "unlock")
	n := requestOf(t, a.name)
	press(t, house.Other, n.approve)
	expectError(t, s.settled(t, await(t, called)), "denied: approval_invalid")
	warning := titled(t, "Warning: unauthorised answer")
	if len(warning.Message.Choices) != 0 || !strings.Contains(warning.Message.Body, house.Other) {
		t.Errorf("warning = %+v", warning.Message)
	}
	expectUntouched(t, house.FrontDoor, "locked", before)
	expectLogged(t, field("entity_id", house.FrontDoor), field("outcome", "invalid_response"), field("by", house.Other))
}

// Scenario 5: the camera is denied and looks like a device that does not exist.
func TestScenario05CameraIsDeniedAndHidden(t *testing.T) {
	s := newAgent(t, "Camera test").ready(t)
	camera := s.call("get_state", map[string]any{"entity_id": house.PorchCamera})
	missing := s.call("get_state", map[string]any{"entity_id": "porch/nothing"})
	if camera.err != "not_found" || missing.err != camera.err {
		t.Errorf("camera %q, missing device %q; want identical not_found", camera.err, missing.err)
	}
	listed, err := json.Marshal(s.call("list_devices", nil).out)
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(strings.ToLower(string(listed)), "camera") || !strings.Contains(string(listed), house.KitchenLamp) {
		t.Errorf("list_devices = %s", listed)
	}
}

// Scenario 6: an agent revoked in the UI is locked out with its next request.
func TestScenario06RevokedAgentIsLockedOut(t *testing.T) {
	a := newAgent(t, "Revoke me")
	s := a.ready(t)
	ui := uiSignIn(t, house.Approver)
	var revoked struct {
		Status  string                  `json:"status"`
		Mandate struct{ Status string } `json:"mandate"`
	}
	ui.ok(http.MethodPost, "agents/revoke", map[string]any{"client_id": a.id(t, ui)}, &revoked)
	if revoked.Status != "revoked" || revoked.Mandate.Status != "revoked" {
		t.Errorf("revoked = %+v", revoked)
	}
	before, state := commandsTo(t, house.KitchenLamp), stateOf(t, house.KitchenLamp)
	if status := a.status(t); status != http.StatusUnauthorized {
		t.Errorf("request after the revocation = %d", status)
	}
	if r := s.perform(house.KitchenLamp, toggle(state)); r.err == "" {
		t.Errorf("the open session still switches: %v", r.out)
	}
	expectUntouched(t, house.KitchenLamp, state, before)
}

// stop switches the emergency stop in the UI.
func stop(ui *browser, active, revokeTokens bool) {
	ui.t.Helper()
	ui.ok(http.MethodPut, "emergency-stop", map[string]any{"active": active, "revoke_tokens": revokeTokens}, nil)
}

// Scenario 7: the emergency stop blocks all agents at once and admits none; lifting it lets
// them carry on. With the tokens revoked only new tokens work after it: the administrator
// reconnects the agent to its entry, with the same client ID and mandate.
func TestScenario07EmergencyStop(t *testing.T) {
	a, b := newAgent(t, "Stop A"), newAgent(t, "Stop B")
	sa, sb := a.ready(t), b.ready(t)
	ui := uiSignIn(t, house.Approver)
	id := a.id(t, ui)
	mandate := template(t)
	t.Cleanup(func() { stop(ui, false, false) })

	stop(ui, true, false)
	before, state := commandsTo(t, house.KitchenLamp), stateOf(t, house.KitchenLamp)
	for name, s := range map[string]session{a.name: sa, b.name: sb} {
		if r := s.call("list_devices", nil); !strings.Contains(r.err, "emergency_stop") {
			t.Errorf("%s lists during the stop: %q", name, r.err)
		}
		expectError(t, s.perform(house.KitchenLamp, toggle(state)), "denied: emergency_stop")
	}
	expectUntouched(t, house.KitchenLamp, state, before)
	late := &agent{name: "During stop", c: newClient()}
	p := late.requestPairing(t)
	if res := decide(t, p, house.Approver, admission(t, late.name, mandate)); res.status != http.StatusBadRequest {
		t.Errorf("admission during the stop = %d", res.status)
	}
	if code := late.poll(t, p); code != "authorization_pending" {
		t.Errorf("tokens during the stop: %q", code)
	}
	if strings.Contains(cli(t, "", "agent", "list"), late.name) {
		t.Error("an agent was admitted during the stop")
	}

	stop(ui, false, false)
	expectExecuted(t, sa.perform(house.KitchenLamp, toggle(state)))

	stop(ui, true, true)
	if status := a.status(t); status != http.StatusUnauthorized {
		t.Errorf("revoked token during the stop = %d", status)
	}
	stop(ui, false, false)
	if status := a.status(t); status != http.StatusUnauthorized {
		t.Errorf("revoked token after the stop = %d", status)
	}
	p = a.requestPairing(t)
	res := decide(t, p, house.Approver, func(consent page) url.Values {
		if !strings.Contains(consent.body, id) {
			t.Fatalf("the consent page does not offer to reconnect %s", id)
		}
		return url.Values{"action": {"reconnect"}, "agent": {id}}
	})
	if res.status != http.StatusOK {
		t.Fatalf("reconnect = %d\n%s", res.status, res.body)
	}
	if code := a.poll(t, p); code != "" {
		t.Fatalf("tokens after the reconnect: %q", code)
	}
	expectExecuted(t, a.ready(t).perform(house.KitchenLamp, toggle(stateOf(t, house.KitchenLamp))))
	if now := a.id(t, ui); now != id {
		t.Errorf("client ID after the reconnect %s, want %s", now, id)
	}
	for _, event := range []string{"emergency_stop.activated", "emergency_stop.released", "agent.reconnected"} {
		expectLogged(t, field("event", event))
	}
}

// Scenario 8: above the rate limit of the mandate requests are refused from request n+1 on,
// and that is logged.
func TestScenario08RateLimit(t *testing.T) {
	newAgent(t, "Probe").ready(t) // with an agent of its own: list_devices counts too
	s := newAgent(t, "Limited", func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 3} }).connect(t)
	read := map[string]any{"entity_id": house.HallLamp}
	for i := range 3 {
		if r := s.call("get_state", read); r.err != "" {
			t.Fatalf("request %d: %q", i+1, r.err)
		}
	}
	expectError(t, s.call("get_state", read), "rate_limited")
	expectLogged(t, field("denied_by", "rate_limit"))
}

// Scenario 9: outside the mandate's time window a request is denied. No test clock: the window
// is set from the household's real time (the house is in Europe/Berlin).
func TestScenario09TimeWindow(t *testing.T) {
	berlin, err := time.LoadLocation("Europe/Berlin")
	if err != nil {
		t.Fatal(err)
	}
	window := func(from, to time.Duration) func(map[string]any) {
		now := time.Now().In(berlin)
		r := ruleFor(house.HallLamp, "allow", "turn_on", "turn_off")
		r["conditions"] = map[string]any{"time_window": now.Add(from).Format("15:04") + "-" + now.Add(to).Format("15:04")}
		return func(d map[string]any) { d["rules"] = []any{map[string]any(r)} }
	}
	closed, open := newAgent(t, "Later only", window(2*time.Hour, 3*time.Hour)), newAgent(t, "Now only", window(-time.Hour, time.Hour))
	newAgent(t, "Window probe").ready(t) // the two agents may not read anything
	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	if r := closed.connect(t).perform(house.HallLamp, toggle(state)); r.err == "" {
		t.Errorf("outside the window: %v", r.out)
	}
	expectUntouched(t, house.HallLamp, state, before)
	expectLogged(t, field("entity_id", house.HallLamp), field("reason", "no_match"), field("status", "denied"))
	// The same rule inside its window: it was the window that denied.
	expectExecuted(t, open.connect(t).perform(house.HallLamp, toggle(state)))
}

// Scenario 10: user-plain, no administrator, cannot admit an agent and not open the UI.
func TestScenario10PlainUserCannotAdmit(t *testing.T) {
	mandate := template(t)
	a := &agent{name: "Not allowed", c: newClient()}
	p := a.requestPairing(t)
	if res := decide(t, p, house.Plain, admission(t, a.name, mandate)); res.status != http.StatusForbidden || !strings.Contains(res.body, "administrators") {
		t.Errorf("sign-in of user-plain = %d\n%s", res.status, res.body)
	}
	if code := a.poll(t, p); code != "authorization_pending" {
		t.Errorf("tokens = %q", code)
	}
	expectLogged(t, field("event", "auth.rejected"), field("error", "not_admin"), field("id", house.Plain))
	b := newBrowser(t)
	if back := b.signIn(b.get("/ui/signin"), house.Plain); back.location != "/ui/#/signin?error=denied" {
		t.Errorf("user-plain sent to %q in the UI", back.location)
	}
	if r := b.api(http.MethodGet, "session", nil); r.status != http.StatusUnauthorized {
		t.Errorf("session of user-plain = %d", r.status)
	}
}

// Scenario 12: the platform is away => a clear error; nothing is queued and executed later.
func TestScenario12PlatformUnreachable(t *testing.T) {
	s := newAgent(t, "Outage").ready(t)
	state, before := stateOf(t, house.HallLamp), commandsTo(t, house.HallLamp)
	tell(t, "/disconnect", none{})
	t.Cleanup(func() {
		if t.Failed() { // the tests after this one need the house
			_, _ = control.Post("http://"+env.gw.control+"/reconnect", "application/json", strings.NewReader("{}"))
		}
	})
	eventually(t, "the gateway to notice the outage", func() bool { return s.perform(house.HallLamp, toggle(state)).err == "unavailable" })
	expectError(t, s.perform(house.HallLamp, toggle(state)), "unavailable")
	tell(t, "/reconnect", none{})
	s.ready(t)
	// Commands go out in order: after this one, one that had waited would be there.
	expectExecuted(t, s.perform(house.KitchenLamp, toggle(stateOf(t, house.KitchenLamp))))
	expectUntouched(t, house.HallLamp, state, before)
	log := auditLog(t)
	refused := lines(log, field("entity_id", house.HallLamp), field("status", "failed"), "unavailable")
	if len(refused) < 2 {
		t.Errorf("the refusals are not in the audit log: %q", refused)
	}
}

// Scenario 13: two agents ask to open the garage door, which shows that it is closed; both are
// confirmed: it opens once, the second finds it open.
func TestScenario13GarageDoorOpensOnce(t *testing.T) {
	garage := first(ruleFor(house.GarageDoor, "ask", "open", "close"))
	a, b := newAgent(t, "Garage A", garage, patient), newAgent(t, "Garage B", garage, patient)
	sa, sb := a.ready(t), b.ready(t)
	if state := stateOf(t, house.GarageDoor); state != "closed" {
		t.Fatalf("the garage door is %q before the test", state)
	}
	first, second := sa.start(house.GarageDoor, "open"), sb.start(house.GarageDoor, "open")
	na, nb := requestOf(t, a.name), requestOf(t, b.name)
	for _, n := range []request{na, nb} {
		if !strings.Contains(n.Message.Body, "(closed)") {
			t.Errorf("the request does not show the state: %q", n.Message.Body)
		}
	}
	press(t, house.Approver, na.approve)
	expectExecuted(t, sa.settled(t, await(t, first)))
	shows(t, house.GarageDoor, "open")
	eventually(t, "the gateway to know that it is open", func() bool {
		return text(sa.call("get_state", map[string]any{"entity_id": house.GarageDoor}).out, "state") == "open"
	})
	press(t, house.Approver, nb.approve)
	expectError(t, sb.settled(t, await(t, second)), "failed: already_in_state")
	if now := commandsTo(t, house.GarageDoor); !slices.Equal(now, []string{"open"}) {
		t.Errorf("commands = %q, want one open", now)
	}
	expectLogged(t, field("entity_id", house.GarageDoor), field("error", "already_in_state"), field("outcome", "approved"))
}

// A request answered in the UI by another approver, who has no phone: the door moves only
// after the answer, and the log names the person and the way.
func TestApprovalAnsweredInTheUI(t *testing.T) {
	household(t)
	ui := uiSignIn(t, house.Other)
	other := env.ids[house.Other]
	var list approvers
	ui.ok(http.MethodGet, "approvers", nil, &list)
	change := map[string]any{"devices": []any{}, "ui": true, "ui_critical": true, "base_version": list.Version}
	ui.ok(http.MethodPut, "approvers/"+other, change, nil)
	if p := ui.api(http.MethodPut, "approvers/"+other, change); p.status != http.StatusConflict {
		t.Errorf("a change based on the old list = %d %s", p.status, p.body)
	}
	a := newAgent(t, "Asks in the UI", func(d map[string]any) {
		settings := map[string]any{"timeout": "PT30S", "approvers": []any{other}}
		d["rules"] = []any{map[string]any{"id": "r-locks", "resource": map[string]any{"category": "lock"}, "actions": []any{"unlock", "read"},
			"decision": "ask", "approval": settings}}
	})
	lockedDoor(t)
	newAgent(t, "UI probe").ready(t)
	s := a.connect(t)
	before := commandsTo(t, house.FrontDoor)
	called := s.start(house.FrontDoor, "unlock")
	id := ""
	eventually(t, "the request in the UI", func() bool {
		id = openRequest(ui, house.FrontDoor)
		return id != ""
	})
	expectUntouched(t, house.FrontDoor, "locked", before)
	// admin-approver is no approver of this mandate, administrator or not.
	if p := uiSignIn(t, house.Approver).api(http.MethodPost, "approvals/"+id+"/answer", map[string]any{"approve": true}); p.status < http.StatusBadRequest {
		t.Errorf("answer of someone who may not answer = %d %s", p.status, p.body)
	}
	expectUntouched(t, house.FrontDoor, "locked", before)
	var entry struct{ Outcome, Via string }
	ui.ok(http.MethodPost, "approvals/"+id+"/answer", map[string]any{"approve": true}, &entry)
	if entry.Outcome != "approved" || entry.Via != "ui" {
		t.Errorf("answer = %+v", entry)
	}
	expectExecuted(t, s.settled(t, await(t, called)))
	shows(t, house.FrontDoor, "unlocked")
	expectLogged(t, field("entity_id", house.FrontDoor), field("via", "ui"), field("by", other), field("status", "executed"))
}

// openRequest is the ID of the open request for device that the person of ui may answer, empty
// without one. It is another ID than the agent's.
func openRequest(ui *browser, device string) string {
	ui.t.Helper()
	var approvals struct {
		Open []struct {
			ID        string `json:"id"`
			EntityID  string `json:"entity_id"`
			CanAnswer bool   `json:"can_answer"`
		} `json:"open"`
	}
	ui.ok(http.MethodGet, "approvals", nil, &approvals)
	for _, r := range approvals.Open {
		if r.EntityID == device && r.CanAnswer {
			return r.ID
		}
	}
	return ""
}
