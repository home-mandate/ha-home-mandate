// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"fmt"
	"math"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// HostileStates returns scripts of an adapter that sends invalid states, by name, built
// on b (a valid snapshot with at least one resource). The states are those of b's first
// light, or of its first resource if it has no light; number readings are brightness,
// which only a light has. Each script starts with b and then sends the bad state inside
// a snapshot and as a state update, or, for a removed resource, after the update that
// removes it; a bad Gone comes after a snapshot with the good state. The core must stay safe with each: refuse and ask for a snapshot, leave the
// state or the reading out, or drop the caps. NaN and infinity have no JSON form: these
// scripts do not go through JSON.
func HostileStates(b platform.Snapshot) map[string][]Step {
	target := b.Resources[0]
	for _, r := range b.Resources {
		if r.Category == "light" {
			target = r
			break
		}
	}
	snap := func(s platform.Snapshot) Step { return Step{Snapshot: &s} }
	sts := func(u platform.StateUpdate) Step { return Step{States: &u} }
	withStates := func(states ...platform.State) platform.Snapshot {
		s := b
		s.States = states
		return s
	}
	both := func(states ...platform.State) []Step {
		return []Step{snap(b), snap(withStates(states...)), sts(platform.StateUpdate{States: states})}
	}
	good := func() platform.State {
		return platform.State{ID: target.ID, Available: true, Readings: map[string]platform.Reading{"state": text("on")}}
	}
	reading := func(name string, r platform.Reading) []Step {
		st := good()
		st.Readings[name] = r
		return both(st)
	}
	caps := func(c map[string]platform.ActionCap) []Step {
		st := good()
		st.Caps = c
		return both(st)
	}
	tooMany := good()
	for i := range platform.MaxReadings + 1 {
		tooMany.Readings[fmt.Sprintf("r%d", i)] = text("x")
	}
	removed := withStates(good())
	gone := func(u platform.StateUpdate) []Step { return []Step{snap(withStates(good())), sts(u)} }
	return map[string][]Step{
		"unknown resource": both(platform.State{ID: "\x00unknown"}),
		"state twice":      both(good(), good()),
		"too many states":  both(manyStates(platform.MaxResources + 1)...),
		"not a number":     reading("brightness", number(math.NaN())),
		"infinite":         reading("brightness", number(math.Inf(1))),
		"wrong kind":       reading("state", number(1)),
		"unknown reading":  reading("no_such_reading", text("x")),
		"text too long":    reading("state", text(strings.Repeat("a", platform.MaxTextBytes+1))),
		"invalid unit": reading("state", platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "on"},
			Quality: platform.QualityReported, Unit: "%\n"}),
		"unknown quality": reading("state", platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "on"},
			Quality: "fresh"}),
		"unknown with a value": reading("state", platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "on"},
			Quality: platform.QualityUnknown}),
		"too many readings":    both(tooMany),
		"caps unknown action":  caps(map[string]platform.ActionCap{"no_such_action": {}}),
		"caps too many modes":  caps(map[string]platform.ActionCap{"read": {Modes: modes(platform.MaxModes + 1)}}),
		"gone unknown":         gone(platform.StateUpdate{Gone: []string{"\x00unknown"}}),
		"gone twice":           gone(platform.StateUpdate{Gone: []string{target.ID, target.ID}}),
		"gone with its state":  gone(platform.StateUpdate{States: []platform.State{good()}, Gone: []string{target.ID}}),
		"too many gone":        gone(platform.StateUpdate{Gone: manyIDs(platform.MaxResources + 1)}),
		"state of removed one": {snap(removed), Step{Update: &platform.Update{From: b.Rev, To: b.Rev + 1, Started: b.Started.Add(time.Second), Removed: []string{target.ID}}}, sts(platform.StateUpdate{States: []platform.State{good()}})},
	}
}

// text is a reported text reading.
func text(s string) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: s}, Quality: platform.QualityReported}
}

// number is a reported number reading.
func number(n float64) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported}
}

// manyStates returns n states of distinct IDs.
func manyStates(n int) []platform.State {
	out := make([]platform.State, n)
	for i := range out {
		out[i].ID = fmt.Sprintf("s%d", i)
	}
	return out
}

// manyIDs returns n distinct IDs.
func manyIDs(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("s%d", i)
	}
	return out
}

// modes returns n distinct modes.
func modes(n int) []string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("m%d", i)
	}
	return out
}
