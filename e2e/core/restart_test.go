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

// The gateway stops, or dies, and starts again on its data. The house is a new one after each
// start: a command it then gets is one the gateway sent after the start.

// Scenario 11: after a restart agents, mandates and the audit log are unchanged, the chain is
// valid and the agents' tokens work.
func TestScenario11RestartKeepsTheData(t *testing.T) {
	a := newAgent(t, "Survivor")
	a.ready(t)
	type content struct {
		agents, mandates string
		log              []string
	}
	snapshot := func() content {
		ui := uiSignIn(t, house.Approver)
		agents, mandates := ui.api(http.MethodGet, "agents", nil), ui.api(http.MethodGet, "mandates", nil)
		if agents.status != http.StatusOK || mandates.status != http.StatusOK {
			t.Fatalf("agents = %d, mandates = %d", agents.status, mandates.status)
		}
		return content{withoutActivity(t, agents.body), mandates.body, lines(auditLog(t), `"`)}
	}
	before := snapshot()
	restart(t, stopped)
	s := a.ready(t)
	after := snapshot()
	if after.agents != before.agents {
		t.Errorf("agents changed:\n%s\n%s", before.agents, after.agents)
	}
	if after.mandates != before.mandates {
		t.Errorf("mandates changed:\n%s\n%s", before.mandates, after.mandates)
	}
	if len(after.log) < len(before.log) || !slices.Equal(after.log[:len(before.log)], before.log) {
		t.Fatalf("%d entries before the restart are not the first of %d after it", len(before.log), len(after.log))
	}
	expectExecuted(t, s.perform(house.KitchenLamp, toggle(stateOf(t, house.KitchenLamp))))
}

// withoutActivity is the list of agents without the counters, which depend on the hour.
func withoutActivity(t *testing.T, agents string) string {
	t.Helper()
	var list []map[string]any
	if err := json.Unmarshal([]byte(agents), &list); err != nil {
		t.Fatal(err)
	}
	for _, a := range list {
		delete(a, "requests_today")
		delete(a, "actions_last_hour")
	}
	out, err := json.Marshal(list)
	if err != nil {
		t.Fatal(err)
	}
	return string(out)
}

// ends are the two ways the gateway ends while something is under way.
var ends = []way{stopped, killed}

// A request waits for its answer when the gateway ends: nothing is executed after the start,
// the old choices do nothing, and the agent, the log and the phone say that it has ended.
func TestRestartWhileARequestIsOpen(t *testing.T) {
	for _, way := range ends {
		signal := way.signal
		t.Run(signal, func(t *testing.T) {
			a := newAgent(t, "Open at "+signal, asks(house.HallLamp), patient)
			s := a.ready(t)
			id := pending(t, s.perform(house.HallLamp, toggle(stateOf(t, house.HallLamp))))
			n := requestOf(t, a.name)
			commands := commandsTo(t, house.HallLamp)
			interrupted := func() int {
				return len(lines(auditLog(t), field("entity_id", house.HallLamp), field("outcome", "cancelled"), field("cause", "interrupted")))
			}
			before := interrupted()
			old := restart(t, way)
			if now := old.commandsTo(house.HallLamp); !slices.Equal(now, commands) {
				t.Errorf("commands up to the end = %q, want %q", now, commands)
			}
			s = a.ready(t)
			expectError(t, s.outcome(t, id), "denied: approval_interrupted")
			// Also a gateway that stops in order leaves an open request to the next start, which
			// then can say that nobody's answer was taken (docs/ARCHITECTURE.md, Shutdown).
			expectToldOfTheEnd(t, n, "Approval request ended")
			// The old choice does nothing, also not for the same request made again.
			again := s.start(house.HallLamp, "turn_on")
			open := requestOf(t, a.name)
			answerAnyway(t, house.Approver, n.approve)
			expectNothingSent(t, house.HallLamp)
			press(t, house.Approver, open.deny)
			expectError(t, s.settled(t, await(t, again)), "denied: approval_rejected")
			expectUntouched(t, house.HallLamp, "off", []string{})
			expectError(t, s.outcome(t, id), "denied: approval_interrupted")
			if now := interrupted(); now != before+1 {
				t.Errorf("%d interrupted entries, want one more than %d", now, before)
			}
		})
	}
}

// expectToldOfTheEnd waits until the phone heard what became of r, from the gateway that
// started again. The message replaces the request on the phone: it has the same key.
func expectToldOfTheEnd(t *testing.T, r request, title string) {
	t.Helper()
	n := notified(t, title, func(n house.Notification) bool { return n.Phone == r.Phone && n.Message.Key == r.Message.Key })
	if !strings.HasPrefix(n.Message.Title, title) || len(n.Message.Choices) != 0 {
		t.Errorf("the message in place of the request = %+v, want %q without choices", n.Message, title)
	}
}

// The gateway ends in the middle of a confirmed command, which the house got but did not
// answer. Whether it was executed is unknown: the agent and the log say that, after
// a kill the approver is asked to check, and the command is not sent again.
func TestRestartInTheMiddleOfACommand(t *testing.T) {
	for _, way := range ends {
		signal := way.signal
		t.Run(signal, func(t *testing.T) {
			a := newAgent(t, "Executing at "+signal, asks(house.HallLamp), patient)
			s := a.ready(t)
			before := commandsTo(t, house.HallLamp)
			action := toggle(stateOf(t, house.HallLamp))
			id := pending(t, s.perform(house.HallLamp, action))
			n := requestOf(t, a.name)
			tell(t, "/next", map[string]string{"fault": string(house.FaultHang)})
			press(t, house.Approver, n.approve)
			underWay(t, house.HallLamp, len(before))
			if now := commandsTo(t, house.HallLamp); !slices.Equal(now, append(before, action)) {
				t.Fatalf("commands = %q, want one %s after %q", now, action, before)
			}
			unknown := func(log string) int {
				return len(lines(log, field("entity_id", house.HallLamp), field("status", "failed"), field("error", "outcome_unknown"), field("outcome", "approved")))
			}
			log := auditLog(t)
			unknownBefore, executed := unknown(log), len(lines(log, field("entity_id", house.HallLamp), field("status", "executed")))

			old := restart(t, way)
			if now := old.commandsTo(house.HallLamp); !slices.Equal(now, append(before, action)) {
				t.Errorf("commands up to the end = %q, want one %s after %q", now, action, before)
			}
			s = a.ready(t)
			expectError(t, s.outcome(t, id), "failed: outcome_unknown")
			if signal == stopped.signal { // it settled the command itself: the request had left the phone
				if old.onPhone(n) {
					t.Errorf("the phone still shows the request at the end: %+v", old.Notifications)
				}
			} else {
				expectToldOfTheEnd(t, n, "Please check")
			}
			answerAnyway(t, house.Approver, n.approve) // answered already, before the start
			expectNothingSent(t, house.HallLamp)
			log = auditLog(t)
			if now := unknown(log); now != unknownBefore+1 {
				t.Errorf("%d entries with an unknown outcome, want one more than %d", now, unknownBefore)
			}
			if now := len(lines(log, field("entity_id", house.HallLamp), field("status", "executed"))); now != executed {
				t.Errorf("%d executed entries, want %d", now, executed)
			}
		})
	}
}

// The gateway dies after the command, before the agent fetched the result: the agent still
// gets it, and nothing is sent again.
func TestRestartAfterACommandTheAgentHasNotHeardOf(t *testing.T) {
	a := newAgent(t, "Killed before fetching", asks(house.HallLamp), patient)
	s := a.ready(t)
	executed := func() int {
		return len(lines(cli(t, "", "audit", "export"), field("entity_id", house.HallLamp), field("status", "executed")))
	}
	before, commands := executed(), len(commandsTo(t, house.HallLamp))
	id := pending(t, s.perform(house.HallLamp, toggle(stateOf(t, house.HallLamp))))
	n := requestOf(t, a.name)
	press(t, house.Approver, n.approve)
	eventually(t, "the execution in the log", func() bool { return executed() == before+1 })
	old := restart(t, killed)
	if now := old.commandsTo(house.HallLamp); len(now) != commands+1 {
		t.Errorf("commands = %q, want one after the first %d", now, commands)
	}
	s = a.ready(t)
	expectExecuted(t, s.outcome(t, id))
	answerAnyway(t, house.Approver, n.approve)
	expectNothingSent(t, house.HallLamp)
	auditLog(t)
	if now := executed(); now != before+1 {
		t.Errorf("%d executed entries, want %d", now, before+1)
	}
}

// The same for a command that needs no confirmation. Stopped in order, the gateway still
// answers the agent; killed, it writes the entry after the start.
func TestRestartInTheMiddleOfADirectCommand(t *testing.T) {
	unknown := func(log string) int {
		return len(lines(log, field("entity_id", house.HallLamp), field("status", "failed"), field("error", "outcome_unknown"), field("decision", "allow")))
	}
	for _, way := range ends {
		signal := way.signal
		t.Run(signal, func(t *testing.T) {
			a := newAgent(t, "Direct at "+signal, allows(house.HallLamp))
			s := a.ready(t)
			before := commandsTo(t, house.HallLamp)
			tell(t, "/next", map[string]string{"fault": string(house.FaultHang)})
			action := toggle(stateOf(t, house.HallLamp))
			called := s.start(house.HallLamp, action)
			underWay(t, house.HallLamp, len(before))
			unknownBefore := unknown(auditLog(t))
			old := restart(t, way)
			if now := old.commandsTo(house.HallLamp); !slices.Equal(now, append(before, action)) {
				t.Errorf("commands up to the end = %q, want one %s after %q", now, action, before)
			}
			if r := await(t, called); r.err == "" || (signal == "SIGTERM" && r.err != "failed: outcome_unknown") {
				t.Errorf("result = %v, %q", r.out, r.err)
			}
			a.ready(t)
			expectNothingSent(t, house.HallLamp)
			if now := unknown(auditLog(t)); now != unknownBefore+1 {
				t.Errorf("%d entries with an unknown outcome, want one more than %d", now, unknownBefore)
			}
		})
	}
}
