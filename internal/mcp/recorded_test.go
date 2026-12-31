// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"reflect"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/recorded"
)

// The recorded house and calls are the golden house and what the adapter makes of its
// commands: the golden files can come from the record instead of the adapter.
func TestTheRecordIsTheGoldenHouse(t *testing.T) {
	house := recorded.House()
	states := map[string]platform.State{}
	for _, s := range house.States {
		states[s.ID] = s
	}
	devices := goldenDevices()
	if len(house.Resources) != len(devices) || len(states) != len(devices) {
		t.Errorf("%d resources, %d states, want %d", len(house.Resources), len(states), len(devices))
	}
	for _, r := range house.Resources {
		want := devices[r.ID].device()
		s := states[r.ID]
		got := catalog.Device{EntityID: r.ID, Name: r.Name, Category: r.Category, Identity: r.Identity, Areas: r.Areas,
			Available: s.Available, Readings: s.Readings, Caps: s.Caps}
		if r.ID == "cover.blinds" {
			// The registry names its class, without which a cover is a gate; agents never see it.
			delete(got.Readings, "class")
		}
		if mustJSON(got) != mustJSON(want) || !reflect.DeepEqual(got.Caps, want.Caps) {
			t.Errorf("%s: recorded %s\nwant %s", r.ID, mustJSON(got), mustJSON(want))
		}
	}
	h := goldenHouse(t, nil)
	for _, c := range recorded.Calls() {
		before := len(h.ha.recorded())
		r := h.adapter(h.ha).Execute(t.Context(), platform.Command{ID: "cmd-1", Target: c.Target, Action: c.Action, Params: c.Params, Deadline: time.Now().Add(time.Minute)})
		calls := h.ha.recorded()[before:]
		if want := []any{c.ServiceCall}; r.Outcome != platform.OutcomeDone || !reflect.DeepEqual(generic(t, calls), generic(t, want)) {
			t.Errorf("%s %s: %+v %s, recorded %s", c.Target.ID, c.Action, r, mustJSON(calls), c.ServiceCall)
		}
	}
}
