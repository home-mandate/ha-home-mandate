// SPDX-License-Identifier: AGPL-3.0-or-later

package recorded

import (
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// anything is a vocabulary with every category and every action.
type anything struct{}

func (anything) Category(string) bool       { return true }
func (anything) Action(string, string) bool { return true }

// The platform's checks take the whole house, and every recorded command is one on a
// device of it and is found again by itself, whatever its ID and deadline.
func TestTheRecordFitsTheContract(t *testing.T) {
	house := House()
	house.Rev, house.Started = 1, time.Now()
	if _, rejected, err := platform.Check(house, anything{}); err != nil || len(rejected) != 0 {
		t.Fatalf("the house: %v, %v", rejected, err)
	}
	resources := map[string]platform.Resource{}
	for _, r := range house.Resources {
		resources[r.ID] = r
	}
	if len(Calls()) == 0 {
		t.Fatal("no calls")
	}
	for _, c := range Calls() {
		r := resources[c.Target.ID]
		command := platform.Command{ID: "cmd-1", Target: c.Target, Action: c.Action, Params: c.Params, Deadline: time.Now().Add(time.Minute)}
		if err := platform.CheckCommand(command, anything{}, time.Now()); err != nil || c.Target != (platform.Target{ID: r.ID, Identity: r.Identity, Category: r.Category}) {
			t.Errorf("%+v: %v", c.Target, err)
		}
		if call, ok := ServiceCall(command); !ok || string(call) != string(c.ServiceCall) {
			t.Errorf("%s %s: %s, %v", c.Target.ID, c.Action, call, ok)
		}
		command.Action = "explode"
		if _, ok := ServiceCall(command); ok {
			t.Errorf("%s: a call of a command nobody recorded", c.Target.ID)
		}
	}
}

func TestABrokenRecordPanics(t *testing.T) {
	defer func() {
		if recover() == nil {
			t.Error("no panic")
		}
	}()
	decode([]byte("{"), &platform.Snapshot{})
}
