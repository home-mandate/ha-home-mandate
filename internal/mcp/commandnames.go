// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"maps"
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The names of the parameters in a command, until #238 step 4: agents still name the
// parameters as the Home Assistant profile does (vocabulary), and a command carries them
// with the names and units of the Specification's vocabulary (platform.Command). This file
// is the one translation table, as agentnames.go is for what read shows; step 4 deletes it.

// commandName is the name of an agent's parameter in a command, and how its value is
// counted there.
type commandName struct {
	name string
	// fahrenheit is the name in a household that uses degrees Fahrenheit; empty: the same
	// in every unit.
	fahrenheit string
	// steps is how many steps of the vocabulary's unit make one unit of the agent's value
	// (100 for hundredths of a degree); zero for a text.
	steps int64
}

// commandNames maps the parameters of the actions that have any: category, action, agent's
// name. A temperature in a household whose unit is unknown counts as degrees Celsius, as
// specFor checks it.
var commandNames = map[string]map[string]map[string]commandName{
	"light": {"set": {
		"brightness_pct":    {name: "brightness", steps: 1},
		"color_temp_kelvin": {name: "color_temp_kelvin", steps: 1},
	}},
	"climate": {
		"set_temperature": {
			"temperature":      {name: "temperature", fahrenheit: "temperature_f", steps: 100},
			"target_temp_low":  {name: "temperature_low", fahrenheit: "temperature_low_f", steps: 100},
			"target_temp_high": {name: "temperature_high", fahrenheit: "temperature_high_f", steps: 100},
		},
		// The HVAC mode as the agent gave it: heat_cool stays heat_cool, which the evaluation
		// takes for auto (hvacModes), so that the adapter executes the requested mode.
		"set_mode": {"hvac_mode": {name: "mode"}},
	},
	"cover": {"set_position": {"position": {name: "position", steps: 1}}},
	"alarm": {"arm": {"mode": {name: "mode"}}},
	"media": {"set_volume": {"volume_level": {name: "volume", steps: 100}}},
}

// commandParams returns the parameters of call by the names of the vocabulary, each number
// as the whole number of its steps (exactSteps, never float arithmetic), each enum as text;
// nil for none. A parameter the table does not have, or a value that is not a whole step,
// is an error: buildCall has checked them, so it is a bug, and nothing is sent.
func commandParams(call plannedCall) (map[string]platform.Value, error) {
	if len(call.Params) == 0 {
		return nil, nil
	}
	names := commandNames[call.Category][call.Action]
	out := make(map[string]platform.Value, len(call.Params))
	for _, agentName := range slices.Sorted(maps.Keys(call.Params)) {
		n, ok := names[agentName]
		if !ok {
			return nil, fmt.Errorf("parameter %q of %s %s has no name in the vocabulary", agentName, call.Category, call.Action)
		}
		v, ok := n.value(call.Params[agentName])
		if !ok {
			return nil, fmt.Errorf("parameter %q of %s %s is no value of the vocabulary", agentName, call.Category, call.Action)
		}
		out[n.nameIn(call.Unit)] = v
	}
	return out, nil
}

// nameIn is the name in a household with unit.
func (n commandName) nameIn(unit string) string {
	if unit == fahrenheit && n.fahrenheit != "" {
		return n.fahrenheit
	}
	return n.name
}

// value is the agent's value in the command: a text, or the whole number of its steps.
func (n commandName) value(value any) (platform.Value, bool) {
	if n.steps == 0 {
		s, ok := value.(string)
		return platform.Value{Kind: platform.KindText, Text: s}, ok
	}
	steps, ok := exactSteps(value, n.steps)
	return platform.Value{Kind: platform.KindNumber, Number: float64(steps)}, ok
}
