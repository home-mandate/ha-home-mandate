// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// many returns n distinct valid resources without areas.
func many(n int) []Resource {
	out := make([]Resource, n)
	for i := range out {
		id := fmt.Sprintf("light.l%d", i)
		out[i] = Resource{ID: id, Identity: "r" + id, Category: "light"}
	}
	return out
}

func TestCheckAndApplyTakeTheMostTheyAllow(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 50 000 resources")
	}
	full := snapshot(many(MaxResources)...)
	full.Areas = make([]Area, MaxAreas)
	for i := range full.Areas {
		full.Areas[i] = Area{ID: fmt.Sprintf("a%d", i)}
	}
	got, rejected, err := Check(full, known)
	if err != nil || len(rejected) != 0 || len(got.Resources) != MaxResources || len(got.Areas) != MaxAreas {
		t.Fatalf("Check of %d resources and %d areas = %d, %d, %v", MaxResources, MaxAreas, len(got.Resources), len(rejected), err)
	}
	later := started.Add(time.Minute)
	removed := make([]string, MaxResources)
	for i, r := range full.Resources {
		removed[i] = r.ID
	}
	if out, err := Apply(full, Update{From: 7, To: 8, Started: later, Removed: removed}); err != nil || len(out.Resources) != 0 {
		t.Fatalf("Apply removing %d = %d left, %v", MaxResources, len(out.Resources), err)
	}
	if out, err := Apply(snapshot(), Update{From: 7, To: 8, Started: later, Changed: many(MaxResources)}); err != nil || len(out.Resources) != MaxResources {
		t.Fatalf("Apply changing %d = %d, %v", MaxResources, len(out.Resources), err)
	}
}

func TestCheckAndCheckStatesTakeTheMostStatesTheyAllow(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 50 000 states")
	}
	resources := many(MaxResources)
	states := make([]State, MaxResources)
	for i, r := range resources {
		states[i] = State{ID: r.ID, Available: true, Readings: map[string]Reading{"brightness": num(float64(i))}}
	}
	got, rejected, err := Check(withStates(snapshot(resources...), states...), known)
	if err != nil || len(rejected) != 0 || len(got.States) != MaxResources {
		t.Fatalf("Check of %d states = %d, %d, %v", MaxResources, len(got.States), len(rejected), err)
	}
	out, rejected, err := CheckStates(StateUpdate{States: states}, categoryOf(resources[0]), known)
	if err != nil || len(out.States) != 1 || len(rejected) != MaxResources-1 {
		t.Fatalf("CheckStates of %d states = %d kept, %d rejected, %v", MaxResources, len(out.States), len(rejected), err)
	}
}

func TestCheckCommandTakesTheMostItAllows(t *testing.T) {
	params := make(map[string]Value, MaxCommandParams)
	for i := range MaxCommandParams {
		n := fmt.Sprintf("%02d%s", i, strings.Repeat("n", MaxTermLength-2))
		params[n] = word(strings.Repeat("ü", MaxTextBytes/2))
	}
	c := Command{ID: strings.Repeat("i", MaxCommandIDLength),
		Target: Target{ID: strings.Repeat("l", MaxIDLength), Identity: strings.Repeat("r", MaxIDLength), Category: "light"},
		Action: "set", Params: params, Deadline: deadline}
	if err := CheckCommand(c, known, started); err != nil {
		t.Fatalf("CheckCommand of a command at every limit = %v", err)
	}
	detail := strings.Repeat("€", MaxDetailBytes/3) + "ab"
	if got := Interpret(Result{Outcome: OutcomeDone, Detail: detail}); got.Detail != detail || len(detail) != MaxDetailBytes {
		t.Fatalf("Interpret of a detail of %d bytes kept %d", len(detail), len(got.Detail))
	}
}
