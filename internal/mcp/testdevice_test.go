// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"cmp"
	"fmt"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// testUnit is the temperature unit of the household in the tests.
const testUnit = "°C"

// readings are the readings of a device by name, apart from its state: a number, a text or
// a bool, nil for one nobody knows.
type readings map[string]any

// testDevice is a device of the tests: what an adapter tells of it, written short.
type testDevice struct {
	EntityID string
	Name     string
	Category string
	Identity string
	Areas    []string
	Critical bool
	Formers  []string
	// State is the reading "state", in the unit StateUnit; Assumed: the platform assumes it.
	// "unavailable" is a device that is not available, "unknown" a state nobody knows, both
	// without a text; NoState is a device without this reading.
	State     string
	StateUnit string
	Assumed   bool
	NoState   bool
	Readings  readings
	// Caps is what the device can do (can); nil: it reports nothing.
	Caps map[string]platform.ActionCap
	// Unit is the household's temperature unit; empty: testUnit.
	Unit string
}

// can are the caps of a device that can do actions, each "action" or "action:mode,mode"
// with only these modes ("action:" with none).
func can(actions ...string) map[string]platform.ActionCap {
	out := map[string]platform.ActionCap{}
	for _, a := range actions {
		action, modes, some := strings.Cut(a, ":")
		var c platform.ActionCap
		if some {
			c.Modes = []string{}
		}
		if modes != "" {
			c.Modes = strings.Split(modes, ",")
		}
		out[action] = c
	}
	return out
}

// device is d as the catalog holds it.
func (d testDevice) device() catalog.Device { return deviceIn(d, cmp.Or(d.Unit, testUnit)) }

// deviceIn is d as the catalog holds it in a household of unit ("" while it is unknown): its
// state as the platform's checks leave it, none if they refuse it.
func deviceIn(d testDevice, unit string) catalog.Device {
	out, _, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{d.state(unit)}},
		func(string) (string, bool) { return d.Category, true }, coreVocabulary{})
	var st platform.State
	if err == nil && len(out.States) == 1 {
		st = out.States[0]
	}
	return catalog.Device{EntityID: d.EntityID, Name: d.Name, Category: d.Category, Identity: d.Identity, Areas: slices.Clone(d.Areas),
		Critical: d.Critical, Formers: slices.Clone(d.Formers), Available: st.Available, Readings: st.Readings, Caps: st.Caps}
}

// state is d as an adapter sends it in a household of unit.
func (d testDevice) state(unit string) platform.State {
	st := platform.State{ID: d.EntityID, Available: d.State != "unavailable", Readings: map[string]platform.Reading{}, Caps: d.Caps}
	if !d.NoState {
		r := reading(d.State)
		if d.State == "unavailable" || d.State == "unknown" {
			r = reading(nil)
		} else if d.Assumed {
			r.Quality = platform.QualityAssumed
		}
		r.Unit = d.StateUnit
		st.Readings["state"] = r
	}
	for name, v := range d.Readings {
		r := reading(v)
		if d.Category == "climate" && name != "action" {
			r.Unit = unit
		}
		st.Readings[name] = r
	}
	return st
}

// reading is v as a reading: a bool, a number, a text, or nil for one nobody knows.
func reading(v any) platform.Reading {
	r := platform.Reading{Quality: platform.QualityReported}
	switch x := v.(type) {
	case nil:
		r.Quality = platform.QualityUnknown
	case bool:
		r.Value = platform.Value{Kind: platform.KindBool, Bool: x}
	case int:
		r.Value = platform.Value{Kind: platform.KindNumber, Number: float64(x)}
	case float64:
		r.Value = platform.Value{Kind: platform.KindNumber, Number: x}
	case string:
		r.Value = platform.Value{Kind: platform.KindText, Text: x}
	default:
		panic(fmt.Sprintf("reading: %T", v))
	}
	return r
}
