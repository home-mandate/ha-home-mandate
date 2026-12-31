// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"reflect"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/recorded"
)

// The golden house is the house as the Home Assistant adapter reports it (platform/fake/recorded):
// the golden files show what agents get of real states.
func TestTheGoldenHouseIsTheRecordedOne(t *testing.T) {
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
}
