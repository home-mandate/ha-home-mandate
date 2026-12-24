// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"testing"

	"github.com/home-mandate/spec/evaluator"
)

// limitsMandate allows reading everything and heating within 16 to 23 °C.
func limitsMandate(d map[string]any) {
	d["rules"] = []any{
		map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "allow",
			"constraints": map[string]any{"temperature": map[string]any{"min": 1600, "max": 2300}}},
	}
}

// The agent learns its limits by the names and in the units it sends (#238 step 4): in
// list_my_permissions, where an action with limits used to be missing altogether, and with
// a refusal by them.
func TestAgentLearnsItsLimits(t *testing.T) {
	h := newHarness(t, limitsMandate)
	s := h.session()
	perms, errText := h.call(s, "list_my_permissions", map[string]any{"category": "climate"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"read":"allow","set_temperature":"allow"},"category":"climate","entity_ids":["climate.living_room"],`+
		`"limits":{"set_temperature":[{"temperature":{"max":2300,"min":1600,"unit":"0.01 °C"}}]}}]` {
		t.Errorf("groups = %s", got)
	}
	_, errText = h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature": 2500}})
	if errText != "denied: no_match: allowed only with temperature 1600 to 2300 (0.01 °C)" {
		t.Errorf("refusal = %q", errText)
	}
	// In a °F household the limit in °C never applies: the action is not offered.
	h.setUnit("°F")
	perms, _ = h.call(s, "list_my_permissions", map[string]any{"category": "climate"})
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"read":"allow"},"category":"climate","entity_ids":["climate.living_room"]}]` {
		t.Errorf("groups in °F = %s", got)
	}
}

// get_state names the unit of a climate device's temperatures; Home Assistant gives the
// household's unit nowhere in the attributes.
func TestGetStateNamesTheTemperatureUnit(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	climate, _ := h.call(s, "get_state", map[string]any{"entity_id": "climate.living_room"})
	light, _ := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"})
	if climate["temperature_unit"] != "°C" || light["temperature_unit"] != nil {
		t.Errorf("climate %v, light %v", climate, light)
	}
	// The household's unit, also while the readings still carry the one before a switch
	// (they come in °C here): agents are told the unit the gateway executes in.
	h.catalog.put(haDevice{EntityID: "climate.living_room", Category: "climate", State: "heat",
		Attributes: map[string]any{"current_temperature": 20.5, "temperature": 21.0}})
	h.setUnit("°F")
	if climate, _ := h.call(s, "get_state", map[string]any{"entity_id": "climate.living_room"}); climate["temperature_unit"] != "°F" {
		t.Errorf("after the switch to °F: climate %v", climate)
	}
}

// The limit is listed also when the probe's sample value happens to be permitted: a
// home-only rule on arming lists arm with its limit, not as unlimited.
func TestLimitIsListedWhenTheSampleValueIsPermitted(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-arm", "resource": map[string]any{"category": "alarm"}, "actions": []any{"arm"}, "decision": "allow",
				"constraints": map[string]any{"mode": map[string]any{"one_of": []any{"home"}}}},
		}
	})
	s := h.session()
	perms, errText := h.call(s, "list_my_permissions", map[string]any{"category": "alarm"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"arm":"allow","read":"allow"},"category":"alarm","entity_ids":["alarm_control_panel.home"],`+
		`"limits":{"arm":[{"mode":{"one_of":["home"]}}]}}]` {
		t.Errorf("groups = %s", got)
	}
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "alarm_control_panel.home", "action": "arm",
		"params": map[string]any{"mode": "away"}}); errText != "denied: no_match: allowed only with mode one of home" {
		t.Errorf("arm away = %q", errText)
	}
}

// A list of permitted modes is told as the agent gives them, the vocabulary's: auto, which
// stands for heat_cool and auto of Home Assistant (Home Assistant profile), and also a mode
// Home Assistant has none for (sleep); a refused mode names the allowed ones.
func TestAgentLearnsItsModes(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-modes", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_mode"}, "decision": "allow",
				"constraints": map[string]any{"mode": map[string]any{"one_of": []any{"heat", "auto", "sleep"}}}},
		}
	})
	s := h.session()
	perms, errText := h.call(s, "list_my_permissions", map[string]any{"category": "climate"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"read":"allow","set_mode":"allow"},"category":"climate","entity_ids":["climate.living_room"],`+
		`"limits":{"set_mode":[{"mode":{"one_of":["auto","heat","sleep"]}}]}}]` {
		t.Errorf("groups = %s", got)
	}
	for mode, want := range map[string]string{"heat": "", "off": "denied: no_match: allowed only with mode one of auto, heat, sleep"} {
		if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_mode",
			"params": map[string]any{"mode": mode}}); errText != want {
			t.Errorf("%s: %q, want %q", mode, errText, want)
		}
	}
}

// Excluded values (none_of, spec v0.2) are told as such: in list_my_permissions and in a
// refusal, never as a parameter without a limit.
func TestAgentLearnsItsExcludedValues(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "allow",
				"constraints": map[string]any{"temperature": map[string]any{"none_of": []any{2500, 2600}}}},
			map[string]any{"id": "r-modes", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_mode"}, "decision": "allow",
				"constraints": map[string]any{"mode": map[string]any{"none_of": []any{"off"}}}},
		}
	})
	s := h.session()
	perms, errText := h.call(s, "list_my_permissions", map[string]any{"category": "climate"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"read":"allow","set_mode":"allow","set_temperature":"allow"},"category":"climate","entity_ids":["climate.living_room"],`+
		`"limits":{"set_mode":[{"mode":{"none_of":["off"]}}],"set_temperature":[{"temperature":{"none_of":[2500,2600],"unit":"0.01 °C"}}]}}]` {
		t.Errorf("groups = %s", got)
	}
	for _, c := range []struct {
		action string
		params map[string]any
		want   string
	}{
		{"set_temperature", map[string]any{"temperature": 2500}, "denied: no_match: allowed only with temperature except 2500, 2600 (0.01 °C)"},
		{"set_temperature", map[string]any{"temperature": 2100}, ""},
		{"set_mode", map[string]any{"mode": "off"}, "denied: no_match: allowed only with mode except off"},
		{"set_mode", map[string]any{"mode": "heat"}, ""},
	} {
		if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": c.action, "params": c.params}); errText != c.want {
			t.Errorf("%s %v: %q, want %q", c.action, c.params, errText, c.want)
		}
	}
}

// The agent can give every value of the vocabulary since #238 step 4, also sleep, which no
// mode of Home Assistant maps to (the device or the adapter refuses it): excluding it is a
// limit the agent is told.
func TestExcludedValuesOfTheVocabularyAreTold(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-modes", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_mode"}, "decision": "allow",
				"constraints": map[string]any{"mode": map[string]any{"none_of": []any{"sleep"}}}},
		}
	})
	s := h.session()
	perms, errText := h.call(s, "list_my_permissions", map[string]any{"category": "climate"})
	if errText != "" {
		t.Fatal(errText)
	}
	if got := mustJSON(perms["groups"]); got != `[{"actions":{"read":"allow","set_mode":"allow"},"category":"climate","entity_ids":["climate.living_room"],`+
		`"limits":{"set_mode":[{"mode":{"none_of":["sleep"]}}]}}]` {
		t.Errorf("groups = %s", got)
	}
}

// Values of a limit the agent cannot give are left out: a number for a text, a text for a
// number, a text that is no permitted value; a rule with none of its one_of never applies,
// a none_of without one excludes nothing. Limits on a parameter the household cannot take
// leave the rule out.
func TestAgentLimitsLeaveOutWhatTheAgentCannotGive(t *testing.T) {
	low, high := int64(1600), int64(2300)
	rules := []map[string]evaluator.Limit{
		{"mode": {OneOf: []evaluator.Value{evaluator.IntegerValue(4), evaluator.StringValue("heat_cool")}}},
		{"mode": {NoneOf: []evaluator.Value{evaluator.IntegerValue(4)}}},
		{"mode": {OneOf: []evaluator.Value{evaluator.StringValue("heat"), evaluator.StringValue("auto"), evaluator.StringValue("x")}}},
	}
	got := agentLimits(rules, "climate", "set_mode", celsius)
	if want := `[{},{"mode":{"one_of":["auto","heat"]}}]`; mustJSON(got) != want {
		t.Errorf("modes: %s, want %s", mustJSON(got), want)
	}
	temperature := []map[string]evaluator.Limit{
		{"temperature": {Min: &low, Max: &high}},
		{"temperature": {OneOf: []evaluator.Value{evaluator.StringValue("x")}}},
		{"temperature_f": {Max: &high}},
		{"temperature": {NoneOf: []evaluator.Value{evaluator.IntegerValue(2500)}}},
	}
	for unit, want := range map[string]string{
		celsius:    `[{"temperature":{"min":1600,"max":2300,"unit":"0.01 °C"}},{"temperature":{"none_of":[2500],"unit":"0.01 °C"}}]`,
		fahrenheit: `[{"temperature_f":{"max":2300,"unit":"0.01 °F"}}]`,
		"":         `null`,
		"K":        `null`,
	} {
		if got := agentLimits(temperature, "climate", "set_temperature", unit); mustJSON(got) != want {
			t.Errorf("temperatures in %q: %s, want %s", unit, mustJSON(got), want)
		}
	}
	volume := []map[string]evaluator.Limit{{"volume": {OneOf: []evaluator.Value{evaluator.IntegerValue(10), evaluator.IntegerValue(5)}}}}
	if got := limitsText(agentLimits(volume, "media", "set_volume", celsius)); got != "volume one of 10, 5 %" {
		t.Errorf("volume: %q", got)
	}
	kelvin := []map[string]evaluator.Limit{{"color_temp_kelvin": {Min: &low}}, {"brightness": {Max: &high}}}
	if got := limitsText(agentLimits(kelvin, "light", "set", celsius)); got != "color_temp_kelvin from 1600 K or brightness up to 2300 %" {
		t.Errorf("light: %q", got)
	}
}
