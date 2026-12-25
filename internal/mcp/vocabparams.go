// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"

	specvocabulary "github.com/home-mandate/spec/vocabulary"
)

// The parameters agents give perform_action (#238 step 4): the names, types, units, ranges,
// permitted values, required parameters and alternatives of the Specification's vocabulary
// (SPEC-v0 sections 4.5 and 5, vocabulary/v0.json), read from the file. The core adds what
// the file does not say: which parameters it takes at all (hue and saturation not yet), a
// range for the temperatures, the household unit a temperature belongs to, and the texts
// that tell an agent its mistake. The checked values are the parameters of the evaluation
// and of the command as they are: integers in the vocabulary's unit, or permitted texts.

// paramRule is what the core adds to a parameter of the vocabulary.
type paramRule struct {
	// unit is the household's temperature unit the parameter belongs to; empty: any.
	unit string
	// other is the same parameter in the other unit (temperature_f for temperature).
	other string
	// symbol is the unit as a human reads it after the value ("°C", "%", "K"); scale is how
	// many steps of the vocabulary make one of it (100 for hundredths of a degree).
	symbol string
	scale  int64
	// text names the unit in messages to the agent, e.g. "hundredths of a degree Celsius".
	text string
	// min and max are the range for a parameter whose range the vocabulary leaves open.
	min, max int64
	// example shows an agent that sent a fraction how to write it, e.g. "21.5 °C is 2150";
	// empty: the agent is told the range.
	example string
}

// celsiusRule and fahrenheitRule are a temperature of set_temperature, a setpoint or one
// end of a range, in a household of their unit: -50 to 100 degrees Celsius, -58 to 212
// degrees Fahrenheit, as before #238 step 4.
func celsiusRule(other string) paramRule {
	return paramRule{unit: celsius, other: other, symbol: celsius, scale: 100, text: textHundredthsCelsius,
		min: -5000, max: 10000, example: exampleCelsius}
}

func fahrenheitRule(other string) paramRule {
	return paramRule{unit: fahrenheit, other: other, symbol: fahrenheit, scale: 100, text: textHundredthsFahrenheit,
		min: -5800, max: 21200, example: exampleFahrenheit}
}

// percentRule is a parameter in whole percent.
func percentRule(example string) paramRule {
	return paramRule{symbol: "%", scale: 1, text: textPercent, example: example}
}

// coreParams are the parameters of the vocabulary the core takes, per category and action;
// every other one is refused as unknown. Their types, ranges, permitted values and
// alternatives come from the vocabulary file.
var coreParams = map[string]map[string]map[string]paramRule{
	"light": {"set": {"brightness": percentRule(""), "color_temp_kelvin": {symbol: "K", scale: 1, text: textKelvin}}},
	"climate": {
		"set_temperature": {
			"temperature": celsiusRule("temperature_f"), "temperature_low": celsiusRule("temperature_low_f"),
			"temperature_high": celsiusRule("temperature_high_f"), "temperature_f": fahrenheitRule("temperature"),
			"temperature_low_f": fahrenheitRule("temperature_low"), "temperature_high_f": fahrenheitRule("temperature_high"),
		},
		"set_mode": {"mode": {}},
	},
	"cover": {"set_position": {"position": percentRule("")}},
	"alarm": {"arm": {"mode": {}}},
	"media": {"set_volume": {"volume": percentRule(exampleVolume)}},
}

// vocabularyParameter is a parameter as vocabulary/v0.json declares it.
type vocabularyParameter struct {
	Type     string   `json:"type"`
	Minimum  *int64   `json:"minimum"`
	Maximum  *int64   `json:"maximum"`
	Values   []string `json:"values"`
	Required bool     `json:"required"`
}

// vocabularyAction is an action as vocabulary/v0.json declares it.
type vocabularyAction struct {
	Parameters    map[string]vocabularyParameter `json:"parameters"`
	RequiredOneOf [][]string                     `json:"required_one_of"`
}

// withParameters returns actions with the parameters of coreParams as the vocabulary file
// declares them. The file is part of the Specification's module, so a parameter of
// coreParams it does not declare as the core expects is a bug every test shows: it panics.
func withParameters(actions map[string]map[string]actionSpec) map[string]map[string]actionSpec {
	var doc struct {
		Categories map[string]struct {
			Actions map[string]vocabularyAction `json:"actions"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(specvocabulary.V0(), &doc); err != nil {
		panic("mcp: the vocabulary of the Specification cannot be read: " + err.Error())
	}
	for category, byAction := range coreParams {
		for action, rules := range byAction {
			spec, ok := actions[category][action]
			if !ok {
				panic(fmt.Sprintf("mcp: %s.%s has parameters but is no action of the core", category, action))
			}
			declared := doc.Categories[category].Actions[action]
			spec.params = make(map[string]param, len(rules))
			for name, rule := range rules {
				p, err := paramOf(declared.Parameters[name], rule)
				if err != nil {
					panic(fmt.Sprintf("mcp: parameter %s of %s.%s: %v", name, category, action, err))
				}
				spec.params[name] = p
			}
			spec.oneOf = alternativesIn(declared.RequiredOneOf, spec.params)
			actions[category][action] = spec
		}
	}
	return actions
}

// paramOf is the parameter v of the vocabulary with the core's rule. An integer needs a
// range (the vocabulary's, else the rule's) and a scale; the error says which is missing.
func paramOf(v vocabularyParameter, rule paramRule) (param, error) {
	p := param{paramRule: rule, required: v.Required}
	switch {
	case v.Type == "string" && len(v.Values) > 0:
		p.kind, p.values = kindEnum, slices.Clone(v.Values)
	case v.Type == "integer":
		p.kind, p.min, p.max = kindInt, rule.min, rule.max
		if v.Minimum != nil && v.Maximum != nil {
			p.min, p.max = *v.Minimum, *v.Maximum
		}
		var missing []string
		if p.min >= p.max {
			missing = append(missing, "no range")
		}
		if rule.scale < 1 {
			missing = append(missing, "no scale")
		}
		if len(missing) > 0 {
			return param{}, errors.New(strings.Join(missing, " and "))
		}
	default:
		return param{}, fmt.Errorf("type %q without permitted values is not taken", v.Type)
	}
	return p, nil
}

// alternativesIn are the alternatives of required_one_of whose parameters the core takes
// all; nil for none.
func alternativesIn(alternatives [][]string, params map[string]param) [][]string {
	var out [][]string
	for _, alternative := range alternatives {
		if !slices.ContainsFunc(alternative, func(name string) bool { _, ok := params[name]; return !ok }) {
			out = append(out, slices.Clone(alternative))
		}
	}
	return out
}

// inUnit is spec with the parameters and alternatives of a household that uses unit: the
// temperatures in degrees Fahrenheit in such a household, those in degrees Celsius in any
// other (a household whose unit is unknown or another one is refused before, by
// checkTemperatureUnit).
func (spec actionSpec) inUnit(unit string) actionSpec {
	household := celsius
	if unit == fahrenheit {
		household = fahrenheit
	}
	if !slices.ContainsFunc(slices.Collect(maps.Values(spec.params)), func(p param) bool { return p.unit != "" && p.unit != household }) {
		return spec
	}
	params := make(map[string]param, len(spec.params))
	for name, p := range spec.params {
		if p.unit == "" || p.unit == household {
			params[name] = p
		}
	}
	spec.params, spec.oneOf = params, alternativesIn(spec.oneOf, params)
	return spec
}
