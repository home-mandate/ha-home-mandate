// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// SPEC-v0 section 11.1 item 10 (issue #27, layer 3): the state the request started from
// decides at the execution, per the target-state table.
func TestStateAtExecution(t *testing.T) {
	dev := func(state string, attrs map[string]any) haDevice {
		return haDevice{State: state, Attributes: attrs}
	}
	// inFahrenheit is dev in a household that uses degrees Fahrenheit.
	inFahrenheit := func(d haDevice) haDevice {
		d.Unit = fahrenheit
		return d
	}
	call := func(data map[string]any) plannedCall { return plannedCall{Params: data} }
	for _, tc := range []struct {
		name             string
		category, action string
		call             plannedCall
		recorded         string
		now              haDevice
		want             string
	}{
		{"unchanged", "cover", "open", call(nil), "closed", dev("closed", nil), ""},
		{"opened meanwhile", "cover", "open", call(nil), "closed", dev("open", nil), errAlreadyInState},
		{"opening meanwhile", "gate", "open", call(nil), "closed", dev("opening", nil), errAlreadyInState},
		// Partly open is not open: open_cover would open it fully.
		{"partly open", "cover", "open", call(nil), "open", dev("open", map[string]any{"current_position": 50}), ""},
		{"fully open", "cover", "open", call(nil), "closed", dev("open", map[string]any{"current_position": 100}), errAlreadyInState},
		{"closing meanwhile", "cover", "open", call(nil), "open", dev("closing", nil), errStateChanged},
		{"other state", "cover", "close", call(nil), "open", dev("opening", nil), errStateChanged},
		{"recorded already reached", "cover", "close", call(nil), "closed", dev("closed", nil), errAlreadyInState},
		{"light on", "light", "turn_on", call(nil), "off", dev("on", nil), ""},
		{"light reported off", "light", "turn_off", call(nil), "on", dev("off", nil), ""},
		{"light off unchanged", "light", "turn_off", call(nil), "on", dev("on", nil), ""},
		{"switch", "switch", "turn_off", call(nil), "on", dev("off", nil), errAlreadyInState},
		{"locked", "lock", "lock", call(nil), "unlocked", dev("locking", nil), errAlreadyInState},
		{"unlock jammed", "lock", "unlock", call(nil), "locked", dev("jammed", nil), errStateChanged},
		{"alarm armed", "alarm", "arm", call(map[string]any{"mode": "night"}), "disarmed", dev("armed_night", nil), errAlreadyInState},
		{"alarm armed otherwise", "alarm", "arm", call(map[string]any{"mode": "night"}), "disarmed", dev("armed_away", nil), errStateChanged},
		{"disarm", "alarm", "disarm", call(nil), "armed_away", dev("disarmed", nil), errAlreadyInState},
		{"media play", "media", "play", call(nil), "paused", dev("playing", nil), errAlreadyInState},
		{"media on", "media", "turn_on", call(nil), "off", dev("idle", nil), errAlreadyInState},
		{"mode", "climate", "set_mode", call(map[string]any{"mode": "heat"}), "off", dev("heat", nil), errAlreadyInState},
		// auto is reached in Home Assistant's heat_cool and auto alike (S4-F2).
		{"auto as heat_cool", "climate", "set_mode", call(map[string]any{"mode": "auto"}), "off", dev("heat_cool", nil), errAlreadyInState},
		{"auto as auto", "climate", "set_mode", call(map[string]any{"mode": "auto"}), "off", dev("auto", nil), errAlreadyInState},
		{"auto, now heating", "climate", "set_mode", call(map[string]any{"mode": "auto"}), "off", dev("heat", nil), errStateChanged},
		{"temperature reached", "climate", "set_temperature", call(map[string]any{"temperature": int64(2150)}), "heat",
			dev("heat", map[string]any{"temperature": 21.5}), errAlreadyInState},
		{"temperature reached, hundredths", "climate", "set_temperature", call(map[string]any{"temperature": int64(1999)}), "heat",
			dev("heat", map[string]any{"temperature": 19.99}), errAlreadyInState},
		{"temperature in Fahrenheit reached", "climate", "set_temperature", call(map[string]any{"temperature_f": int64(7050)}), "heat",
			inFahrenheit(dev("heat", map[string]any{"temperature": 70.5})), errAlreadyInState},
		{"temperature in Fahrenheit on a reading in Celsius", "climate", "set_temperature", call(map[string]any{"temperature_f": int64(7050)}), "heat",
			dev("heat", map[string]any{"temperature": 70.5}), ""},
		{"temperature not reached", "climate", "set_temperature", call(map[string]any{"temperature": int64(2150)}), "heat",
			dev("heat", map[string]any{"temperature": 20.0}), ""},
		{"temperature, mode changed", "climate", "set_temperature", call(map[string]any{"temperature": int64(2150)}), "heat",
			dev("off", map[string]any{"temperature": 20.0}), errStateChanged},
		{"range reached", "climate", "set_temperature", call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), "heat_cool",
			dev("heat_cool", map[string]any{"target_temp_low": 18.0, "target_temp_high": 22.0}), errAlreadyInState},
		{"range in Fahrenheit reached", "climate", "set_temperature", call(map[string]any{"temperature_low_f": int64(6400), "temperature_high_f": int64(7250)}), "heat_cool",
			inFahrenheit(dev("heat_cool", map[string]any{"target_temp_low": 64.0, "target_temp_high": 72.5})), errAlreadyInState},
		{"range half reached", "climate", "set_temperature", call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), "heat_cool",
			dev("heat_cool", map[string]any{"target_temp_low": 18.0, "target_temp_high": 21.0}), ""},
		{"range without attributes", "climate", "set_temperature", call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), "heat_cool",
			dev("heat_cool", map[string]any{"temperature": 18.0}), ""},
		{"position reached", "cover", "set_position", call(map[string]any{"position": int64(40)}), "open",
			dev("open", map[string]any{"current_position": 40}), errAlreadyInState},
		{"position without attribute", "cover", "set_position", call(map[string]any{"position": int64(40)}), "open", dev("open", nil), ""},
		{"volume reached", "media", "set_volume", call(map[string]any{"volume": int64(50)}), "playing",
			dev("playing", map[string]any{"volume_level": 0.5}), errAlreadyInState},
		{"volume reached, odd percent", "media", "set_volume", call(map[string]any{"volume": int64(29)}), "playing",
			dev("playing", map[string]any{"volume_level": 0.29}), errAlreadyInState},
		{"volume not reached", "media", "set_volume", call(map[string]any{"volume": int64(30)}), "playing",
			dev("playing", map[string]any{"volume_level": 0.29}), ""},
		{"volume unchecked", "media", "set_volume", call(map[string]any{"volume": 0.5}), "playing",
			dev("playing", map[string]any{"volume_level": 0.5}), ""},
		// No layer 3: stateless actions and unreliable values.
		{"script", "script", "run", call(nil), "off", dev("on", nil), ""},
		{"scene", "scene", "activate", call(nil), "2026-10-10T12:00:00", dev("2026-10-10T12:05:00", nil), ""},
		{"lock open", "lock", "open", call(nil), "locked", dev("open", nil), ""},
		{"cover stop", "cover", "stop", call(nil), "opening", dev("open", nil), ""},
		{"light set", "light", "set", call(map[string]any{"brightness": int64(50)}), "on", dev("off", nil), ""},
		// A state-only rule says nothing about a call with data: no layer 3.
		{"turn_on with data", "light", "turn_on", call(map[string]any{"brightness": int64(50)}), "on", dev("on", nil), ""},
		// No state known when the request was made: no layer 3.
		{"unknown before", "cover", "open", call(nil), "", dev("open", nil), ""},
		// The device is gone or unavailable now: changed.
		{"unavailable now", "cover", "open", call(nil), "closed", dev("unavailable", nil), errStateChanged},
	} {
		now := tc.now
		now.EntityID, now.Category = "test.device", tc.category
		if got := stateCheck(tc.category, tc.action, tc.call, tc.recorded, now.device(), true); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
	if got := stateCheck("cover", "open", plannedCall{}, "closed", catalog.Device{}, false); got != errStateChanged {
		t.Errorf("device gone: %q", got)
	}
	// Only states of the category's known set are recorded and shown.
	for _, tc := range []struct{ category, state, want string }{
		{"cover", "closed", "closed"}, {"gate", "opening", "opening"}, {"lock", "jammed", "jammed"}, {"alarm", "armed_night", "armed_night"},
		{"light", "on", "on"}, {"climate", "heat", "heat"}, {"media", "playing", "playing"},
		{"cover", "", ""}, {"cover", "unknown", ""}, {"cover", "unavailable", ""}, {"light", "<b>on</b>", ""},
		{"cover", "on", ""}, {"scene", "2026-10-10T12:00:00", ""}, {"script", "on", ""}, {"other", "16", ""}, {"alarm", "armed_", ""},
	} {
		if got := shownState(tc.category, tc.state); got != tc.want {
			t.Errorf("shownState(%s, %q) = %q", tc.category, tc.state, got)
		}
	}
}

// The device locks of the checks are a fixed set: agents cannot make them grow, and the
// same agent and device always get the same lock. Key locks are per exact key and bounded
// by the requests under way (lockMap).
func TestStripedLocks(t *testing.T) {
	g := New(Config{})
	first, again := g.deviceLock("a"), g.deviceLock("a")
	if first != again {
		t.Error("the same key, another lock")
	}
	if len(g.deviceLocks) != lockStripes {
		t.Errorf("%d locks", len(g.deviceLocks))
	}
}

// Home Assistant can report a light wrongly (KNX: "off" after a restart until the actuator
// answers). A confirmed command for it is sent even if the light is reported in the target
// state by then, and an agent that may read it is not refused beforehand either.
func TestLightReportedInItsTargetStateIsSent(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-light", "resource": map[string]any{"category": "light"}, "actions": []any{"turn_on", "turn_off"}, "decision": "ask"},
		}
	})
	f.journal, h.approver = h.journal, f
	h.url = h.serve(h.log)
	s := h.session()
	turnOn := map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}

	f.during = func() { h.setState("light.kitchen", "on") }
	if out, errText := h.call(s, "perform_action", turnOn); errText != "" || out["status"] != "executed" {
		t.Fatalf("reported on after the question: %v, %q", out, errText)
	}

	f.during = nil
	if out, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "idempotency_key": "second-time"}); errText != "" || out["status"] != "executed" {
		t.Fatalf("reported on before the question: %v, %q", out, errText)
	}
	if calls := h.ha.recorded(); len(calls) != 2 {
		t.Errorf("calls = %v", calls)
	}
	if asked := f.requests(); len(asked) != 2 {
		t.Errorf("asked %d times", len(asked))
	}
}

// A reading counts as the requested value only closer than the tolerance of its rule: a
// volume (percent) within 0.0001, a position within 0.000001, a temperature (degrees, the
// request in hundredths) within 0.000001 degree; exactly the tolerance away from 0, or twice
// it away from another value, is not reached. Most requests are not 0, so that a wrong scale
// fails too.
func TestTheToleranceOfAValue(t *testing.T) {
	with := func(category, reading, unit string, n float64) catalog.Device {
		return catalog.Device{Category: category, Available: true, Readings: map[string]platform.Reading{
			"state": {Value: platform.Value{Kind: platform.KindText, Text: "on"}, Quality: platform.QualityReported},
			reading: {Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported, Unit: unit}}}
	}
	for _, tc := range []struct {
		category, action, reading, param, unit string
		request                                int64
		have                                   float64
		want                                   bool
	}{
		{"media", "set_volume", "volume", "volume", "", 0, volumeTolerance / 2, true},
		{"media", "set_volume", "volume", "volume", "", 0, volumeTolerance, false},
		{"media", "set_volume", "volume", "volume", "", 0, 2 * volumeTolerance, false},
		{"media", "set_volume", "volume", "volume", "", 35, 35, true},
		{"media", "set_volume", "volume", "volume", "", 35, 35.00001, true},
		{"media", "set_volume", "volume", "volume", "", 35, 35 - volumeTolerance/2, true},
		{"media", "set_volume", "volume", "volume", "", 35, 35 + 2*volumeTolerance, false},
		{"media", "set_volume", "volume", "volume", "", 35, 0.35, false},
		{"media", "set_volume", "volume", "volume", "", 35, 36, false},
		{"cover", "set_position", "position", "position", "", 0, valueTolerance / 2, true},
		{"cover", "set_position", "position", "position", "", 0, valueTolerance, false},
		{"cover", "set_position", "position", "position", "", 0, 2 * valueTolerance, false},
		{"cover", "set_position", "position", "position", "", 35, 35 + valueTolerance/2, true},
		{"cover", "set_position", "position", "position", "", 35, 35 + 2*valueTolerance, false},
		{"cover", "set_position", "position", "position", "", 35, 34, false},
		{"climate", "set_temperature", "setpoint", "temperature", celsius, 2150, 21.5, true},
		{"climate", "set_temperature", "setpoint", "temperature", celsius, 2150, 21.5 + valueTolerance/2, true},
		{"climate", "set_temperature", "setpoint", "temperature", celsius, 2150, 21.5 + 2*valueTolerance, false},
		{"climate", "set_temperature", "setpoint", "temperature", celsius, 2150, 2150, false},
		{"climate", "set_temperature", "setpoint", "temperature_f", fahrenheit, 7050, 70.5, true},
		{"climate", "set_temperature", "setpoint", "temperature_f", fahrenheit, 7050, 70.51, false},
	} {
		rule := targetStates[tc.category][tc.action]
		call := plannedCall{Params: map[string]any{tc.param: tc.request}}
		if got := reached(tc.category, tc.action, rule, call, with(tc.category, tc.reading, tc.unit, tc.have)); got != tc.want {
			t.Errorf("%s %s %d with %s %v: reached %v, want %v", tc.category, tc.action, tc.request, tc.reading, tc.have, got, tc.want)
		}
	}
}

// A temperature counts as the requested one only in the unit of its parameter: degrees
// Celsius for temperature, temperature_low and temperature_high, degrees Fahrenheit for the
// _f names. A reading in another unit or none counts as not reached, as one nobody knows,
// also where the household changed its unit and the reading is still the old one.
func TestATemperatureCountsOnlyInItsUnit(t *testing.T) {
	thermostat := func(unit string, readings map[string]float64) catalog.Device {
		dev := catalog.Device{Category: "climate", Available: true, Readings: map[string]platform.Reading{
			"state": {Value: platform.Value{Kind: platform.KindText, Text: "heat"}, Quality: platform.QualityReported}}}
		for name, n := range readings {
			dev.Readings[name] = platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported, Unit: unit}
		}
		return dev
	}
	single := map[string]float64{"setpoint": 21.5}
	both := map[string]float64{"setpoint_low": 18, "setpoint_high": 22}
	call := func(params map[string]any) plannedCall {
		return plannedCall{Category: "climate", Action: "set_temperature", Params: params}
	}
	for _, tc := range []struct {
		name string
		dev  catalog.Device
		call plannedCall
		want bool
	}{
		{"°C reading, °C request", thermostat(celsius, single), call(map[string]any{"temperature": int64(2150)}), true},
		{"°C reading, °F request of the same number", thermostat(celsius, single), call(map[string]any{"temperature_f": int64(2150)}), false},
		{"°F reading, °F request", thermostat(fahrenheit, single), call(map[string]any{"temperature_f": int64(2150)}), true},
		{"°F reading, °C request of the same number", thermostat(fahrenheit, single), call(map[string]any{"temperature": int64(2150)}), false},
		{"reading without a unit", thermostat("", single), call(map[string]any{"temperature": int64(2150)}), false},
		{"reading without a unit, °F", thermostat("", single), call(map[string]any{"temperature_f": int64(2150)}), false},
		{"reading in kelvin", thermostat("K", single), call(map[string]any{"temperature": int64(2150)}), false},
		{"°C range, °C request", thermostat(celsius, both), call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), true},
		{"°C range, °F request", thermostat(celsius, both), call(map[string]any{"temperature_low_f": int64(1800), "temperature_high_f": int64(2200)}), false},
		{"°F range, °F request", thermostat(fahrenheit, both), call(map[string]any{"temperature_low_f": int64(1800), "temperature_high_f": int64(2200)}), true},
		{"°F range, °C request", thermostat(fahrenheit, both), call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), false},
		{"range without a unit", thermostat("", both), call(map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := reachedNow("climate", "set_temperature", tc.call, tc.dev); got != tc.want {
				t.Errorf("reached = %v, want %v", got, tc.want)
			}
		})
	}
	// The household changed from °C to °F; the catalog still has the setpoint of before,
	// 70 °C. A request for 70 °F has not reached it: executed, not already_in_state.
	stale := thermostat(celsius, map[string]float64{"setpoint": 70})
	if got := stateCheck("climate", "set_temperature", call(map[string]any{"temperature_f": int64(7000)}), "heat", stale, true); got != "" {
		t.Errorf("70 °F on a stale 70 °C: state check %q, want none", got)
	}
	if got := stateCheck("climate", "set_temperature", call(map[string]any{"temperature": int64(7000)}), "heat", stale, true); got != errAlreadyInState {
		t.Errorf("70 °C on 70 °C: state check %q, want %s", got, errAlreadyInState)
	}
}
