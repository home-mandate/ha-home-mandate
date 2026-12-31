// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"slices"
	"strconv"
)

// oldName is how a parameter as agents named it before (#238 step 4) is named and counted
// now: the vocabulary's name, in a household that uses degrees Fahrenheit, and how many of
// the vocabulary's steps make one unit of the old value.
type oldName struct {
	name, fahrenheit string
	steps            int64
}

// oldNames are the renamed parameters: category => action => old name.
var oldNames = map[string]map[string]map[string]oldName{
	"light": {"set": {"brightness_pct": {name: "brightness", steps: 1}, "color_temp_kelvin": {name: "color_temp_kelvin", steps: 1}}},
	"climate": {
		"set_temperature": {
			"temperature":      {name: "temperature", fahrenheit: "temperature_f", steps: 100},
			"target_temp_low":  {name: "temperature_low", fahrenheit: "temperature_low_f", steps: 100},
			"target_temp_high": {name: "temperature_high", fahrenheit: "temperature_high_f", steps: 100},
		},
		"set_mode": {"hvac_mode": {name: "mode"}},
	},
	"media": {"set_volume": {"volume_level": {name: "volume", steps: 100}}},
}

// newOnlyNames are the parameters agents name now that were no parameter of the action
// before: a request with one of them was refused before and may be taken now.
var newOnlyNames = map[string]map[string][]string{
	"light": {"set": {"brightness"}},
	"climate": {
		"set_temperature": {"temperature_f", "temperature_low", "temperature_high", "temperature_low_f", "temperature_high_f"},
		"set_mode":        {"mode"},
	},
	"media": {"set_volume": {"volume"}},
}

// newModes are the HVAC modes the vocabulary has and Home Assistant has not: refused
// before, taken by the core now and refused by the adapter.
var newModes = []string{"emergency_heat", "precooling", "sleep"}

// asNew is a request as an agent names it before, by the names and in the units agents
// send now, on a thermostat with modes (nil: unknown); false if it has no counterpart: it
// names a parameter that is new, or an HVAC mode whose meaning changed (S4-F2). A value
// that is no whole number of the new steps stays as it is; both refuse it. A copy of
// asNew in the package server, whose FuzzVocabularyParams holds it against the adapter.
func asNew(category, action string, params map[string]any, unit string, modes []string) (map[string]any, bool) {
	if params == nil {
		return nil, true
	}
	out := make(map[string]any, len(params))
	for name, value := range params {
		if slices.Contains(newOnlyNames[category][action], name) {
			return nil, false
		}
		n, renamed := oldNames[category][action][name]
		if !renamed {
			out[name] = value
			continue
		}
		newName := n.name
		if unit == fahrenheit && n.fahrenheit != "" {
			newName = n.fahrenheit
		}
		if n.steps == 0 {
			mode, ok := asNewMode(value, modes)
			if !ok {
				return nil, false
			}
			out[newName] = mode
			continue
		}
		out[newName] = inSteps(value, n.steps)
	}
	return out, true
}

// asNewMode is an HVAC mode of Home Assistant as the vocabulary's mode the adapter maps
// back to it on a thermostat with modes. heat_cool is auto only where the adapter sends
// heat_cool for auto; auto has no counterpart where it does (S4-F2, pinned in
// TestAutoOnAThermostatWithHeatCool of the package server).
func asNewMode(value any, modes []string) (any, bool) {
	s, ok := value.(string)
	switch {
	case !ok:
		return value, true
	case slices.Contains(newModes, s):
		return nil, false
	case s == "heat_cool":
		return "auto", slices.Contains(modes, "heat_cool")
	case s == "auto":
		return s, !slices.Contains(modes, "heat_cool")
	}
	return s, true
}

// inSteps is value as the whole number of steps it is, or value itself if it is none.
func inSteps(value any, steps int64) any {
	if steps == 1 {
		return value
	}
	n, ok := oldExactSteps(value, steps)
	if !ok {
		return value
	}
	return json.Number(strconv.FormatInt(n, 10))
}
