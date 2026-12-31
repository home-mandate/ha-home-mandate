// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"math"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// What a command sets comes back as the reading of its parameter, for every brightness,
// volume and position and for temperatures in both units: Home Assistant stores what the
// adapter sent (a brightness_pct as 0 to 255, rounded half to even as Python does, or half
// up; everything else as it is), and the adapter makes a reading of it. The core's half,
// that an agent then reads what it set, is TestWhatAnAgentSetsItReadsBack in internal/mcp.
func TestWhatACommandSetsComesBackAsAReading(t *testing.T) {
	asSent := func(v float64) []float64 { return []float64{v} }
	in255 := func(v float64) []float64 {
		return []float64{math.RoundToEven(v * 255 / 100), math.Round(v * 255 / 100)}
	}
	for _, tc := range []struct {
		id, action, param, unit string
		from, to, step          int
		sent, stored, reading   string
		stores                  func(float64) []float64
		// off is how far the reading may be from the parameter: half a step of 255 for a
		// brightness, nothing but the last bits of a float64 otherwise.
		steps, off float64
	}{
		{"light.kitchen", "set", "brightness", "", 0, 100, 1, "brightness_pct", "brightness", "brightness", in255, 1, 50.0 / 255},
		{"media_player.radio", "set_volume", "volume", "", 0, 100, 1, "volume_level", "volume_level", "volume", asSent, 1, 0},
		{"cover.blinds", "set_position", "position", "", 0, 100, 1, "position", "current_position", "position", asSent, 1, 0},
		{"climate.hall", "set_temperature", "temperature", "°C", 700, 3500, 5, "temperature", "temperature", "setpoint", asSent, 100, 0},
		{"climate.hall", "set_temperature", "temperature_f", "°F", 700, 3500, 5, "temperature", "temperature", "setpoint", asSent, 100, 0},
	} {
		for p := tc.from; p <= tc.to; p += tc.step {
			e, caller := newTestExecutor(tc.unit)
			c := cmd(tc.id, tc.action, map[string]platform.Value{tc.param: cnum(float64(p))})
			if r := e.Execute(t.Context(), c); r.Outcome != platform.OutcomeDone || len(caller.recorded()) != 1 {
				t.Fatalf("%s %d: %+v", tc.param, p, r)
			}
			sent, ok := number(caller.recorded()[0].Data[tc.sent])
			if !ok {
				t.Fatalf("%s %d: sent %v", tc.param, p, caller.recorded()[0].Data)
			}
			for _, stored := range tc.stores(sent) {
				st := StateOf(State{EntityID: tc.id, State: "on", Attributes: map[string]any{tc.stored: stored}}, c.Target.Category, "", tc.unit)
				r := st.Readings[tc.reading]
				if got := r.Value.Number * tc.steps; r.Value.Kind != platform.KindNumber || math.Abs(got-float64(p)) > tc.off+1e-9 || r.Unit != tc.unit {
					t.Errorf("%s %d => %v => %v => reading %+v", tc.param, p, sent, stored, r)
				}
			}
		}
	}
}

// The numbers of a service call are exactly the decimal the agent meant, to the last bit:
// 29 % is the level 0.29, 19.99 degrees are 19.99.
func TestTheNumbersOfAServiceCallAreExact(t *testing.T) {
	for _, tc := range []struct {
		id, action, param, unit, sent string
		value, want                   float64
	}{
		{"media_player.radio", "set_volume", "volume", "", "volume_level", 29, 0.29},
		{"media_player.radio", "set_volume", "volume", "", "volume_level", 100, 1},
		{"media_player.radio", "set_volume", "volume", "", "volume_level", 0, 0},
		{"climate.hall", "set_temperature", "temperature", "°C", "temperature", 2150, 21.5},
		{"climate.hall", "set_temperature", "temperature", "°C", "temperature", 1999, 19.99},
		{"climate.hall", "set_temperature", "temperature_f", "°F", "temperature", 7000, 70},
		{"climate.hall", "set_temperature", "temperature_f", "°F", "temperature", 10100, 101},
	} {
		e, caller := newTestExecutor(tc.unit)
		if r := e.Execute(t.Context(), cmd(tc.id, tc.action, map[string]platform.Value{tc.param: cnum(tc.value)})); r.Outcome != platform.OutcomeDone {
			t.Fatalf("%s %v: %+v", tc.param, tc.value, r)
		}
		data := caller.recorded()[0].Data
		if got, ok := data[tc.sent].(float64); !ok || len(data) != 1 || math.Float64bits(got) != math.Float64bits(tc.want) {
			t.Errorf("%s %v: sent %v, want %s %v", tc.param, tc.value, data, tc.sent, tc.want)
		}
	}
}
