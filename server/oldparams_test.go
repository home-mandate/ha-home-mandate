// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strconv"

	"github.com/home-mandate/spec/evaluator"
	"github.com/home-mandate/spec/jcs"
)

// What the core made of an agent's request before agents sent the vocabulary's parameters
// (#238 step 4), frozen as it was at 705c03b: the parameters of the evaluation
// (evaluationParameterOf), the fingerprint (commandNames) and the check of an HVAC mode
// against the device's modes (canDo). FuzzVocabularyParams holds the core against it, with
// oldBuildCall for the service call. Nothing here may change.

// errOldTemperatureUnitUnknown is errTemperatureUnitUnknown as it was.
var errOldTemperatureUnitUnknown = errors.New("temperature_unit_unknown")

// oldEvaluationParameter is evaluationParameter as it was: the name in the vocabulary, the
// steps per unit of the service call, the name per household unit of a temperature, and
// the vocabulary's value of a text.
type oldEvaluationParameter struct {
	name    string
	scale   int64
	perUnit map[string]string
	values  map[string]string
}

// oldHvacModes maps the HVAC modes of Home Assistant to mode (Home Assistant profile).
var oldHvacModes = map[string]string{
	"off": "off", "heat": "heat", "cool": "cool", "heat_cool": "auto", "auto": "auto", "dry": "dry", "fan_only": "fan_only",
}

// oldEvaluationParameterOf: category => action => parameter of the service call.
var oldEvaluationParameterOf = map[string]map[string]map[string]oldEvaluationParameter{
	"light": {"set": {"brightness_pct": {name: "brightness", scale: 1}}},
	"climate": {
		"set_temperature": {
			"temperature":      {scale: 100, perUnit: map[string]string{"°C": "temperature", oldFahrenheit: "temperature_f"}},
			"target_temp_low":  {scale: 100, perUnit: map[string]string{"°C": "temperature_low", oldFahrenheit: "temperature_low_f"}},
			"target_temp_high": {scale: 100, perUnit: map[string]string{"°C": "temperature_high", oldFahrenheit: "temperature_high_f"}},
		},
		"set_mode": {"hvac_mode": {name: "mode", values: oldHvacModes}},
	},
	"cover": {"set_position": {"position": {name: "position", scale: 1}}},
	"alarm": {"arm": {"mode": {name: "mode", values: map[string]string{
		"home": "home", "away": "away", "night": "night", "vacation": "vacation", "custom_bypass": "custom_bypass",
	}}}},
	"media": {"set_volume": {"volume_level": {name: "volume", scale: 100}}},
}

// oldCommandName is commandName as it was: the name in a command, in a household that uses
// degrees Fahrenheit, and the steps per unit of the agent's value (zero: a text).
type oldCommandName struct {
	name, fahrenheit string
	steps            int64
}

// oldCommandNames is commandNames as it was. heat_cool stayed heat_cool in a command.
var oldCommandNames = map[string]map[string]map[string]oldCommandName{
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
		"set_mode": {"hvac_mode": {name: "mode"}},
	},
	"cover": {"set_position": {"position": {name: "position", steps: 1}}},
	"alarm": {"arm": {"mode": {name: "mode"}}},
	"media": {"set_volume": {"volume_level": {name: "volume", steps: 100}}},
}

// oldPlan is what the core made of a request before: the parameters of the evaluation, the
// fingerprint and the service call, or the error the agent got. modes are the device's
// HVAC modes for set_mode (nil: unknown), the only caps the oracle varies.
type oldPlan struct {
	parameters  map[string]evaluator.Value
	fingerprint string
	call        oldServiceCall
}

// oldPlanFor is the old core's way through perform_action: requestParameters before the
// decision, then buildCall and canDo.
func oldPlanFor(entityID, category, action string, params map[string]any, unit string, modes []string) (oldPlan, error) {
	spec, ok := oldSpecFor(category, action, unit)
	if !ok || action == "read" {
		return oldPlan{}, fmt.Errorf("%w: action %q", errOldInvalidParams, action)
	}
	if err := oldCheckTemperatureUnit(category, action, params, unit); err != nil {
		return oldPlan{}, err
	}
	data, err := oldCallData(category, action, spec, params)
	if err != nil {
		return oldPlan{}, err
	}
	parameters, err := oldEvaluationParameters(category, action, data, unit)
	if err != nil {
		return oldPlan{}, err
	}
	call, err := oldBuildCall(entityID, category, action, params, unit)
	if err != nil {
		return oldPlan{}, err
	}
	if category == "climate" && action == "set_mode" && modes != nil {
		if mode, _ := data["hvac_mode"].(string); !slices.Contains(modes, mode) {
			return oldPlan{}, errOldNotSupported
		}
	}
	fp, err := oldFingerprint(entityID, category, action, data, unit)
	if err != nil {
		return oldPlan{}, err
	}
	return oldPlan{parameters: parameters, fingerprint: fp, call: call}, nil
}

// oldCheckTemperatureUnit is checkTemperatureUnit as it was.
func oldCheckTemperatureUnit(category, action string, params map[string]any, unit string) error {
	for callName, p := range oldEvaluationParameterOf[category][action] {
		if _, present := params[callName]; !present || p.perUnit == nil || p.perUnit[unit] != "" {
			continue
		}
		if unit == "" {
			return errOldTemperatureUnitUnknown
		}
		return fmt.Errorf("%w: %s cannot be checked in a household that uses %s", errOldInvalidParams, callName, unit)
	}
	return nil
}

// oldEvaluationParameters is evaluationParameters as it was.
func oldEvaluationParameters(category, action string, data map[string]any, unit string) (map[string]evaluator.Value, error) {
	var out map[string]evaluator.Value
	for callName, p := range oldEvaluationParameterOf[category][action] {
		value, present := data[callName]
		if !present {
			continue
		}
		var v evaluator.Value
		if p.values != nil {
			s, _ := value.(string)
			mapped, ok := p.values[s]
			if !ok {
				return nil, fmt.Errorf("%w: %s has no value of the vocabulary", errOldInvalidParams, callName)
			}
			v = evaluator.StringValue(mapped)
		} else {
			n, ok := oldExactSteps(value, p.scale)
			if !ok {
				return nil, fmt.Errorf("parameter %s is no integer in the unit of the vocabulary: %v", callName, value)
			}
			v = evaluator.IntegerValue(n)
		}
		name := p.name
		if p.perUnit != nil {
			if name = p.perUnit[unit]; name == "" {
				return nil, fmt.Errorf("parameter %s has no unit of the vocabulary in %q", callName, unit)
			}
		}
		if out == nil {
			out = map[string]evaluator.Value{}
		}
		out[name] = v
	}
	return out, nil
}

// oldFingerprint is fingerprint as it was: the checked data by the names of the
// vocabulary, each number as the whole number of its steps.
func oldFingerprint(entityID, category, action string, data map[string]any, unit string) (string, error) {
	names := oldCommandNames[category][action]
	values := make(map[string]any, len(data))
	for _, agentName := range slices.Sorted(maps.Keys(data)) {
		n, ok := names[agentName]
		if !ok {
			return "", fmt.Errorf("parameter %q of %s %s has no name in the vocabulary", agentName, category, action)
		}
		name := n.name
		if unit == oldFahrenheit && n.fahrenheit != "" {
			name = n.fahrenheit
		}
		if n.steps == 0 {
			s, ok := data[agentName].(string)
			if !ok {
				return "", fmt.Errorf("parameter %q is no text", agentName)
			}
			values[name] = s
			continue
		}
		steps, ok := oldExactSteps(data[agentName], n.steps)
		if !ok {
			return "", fmt.Errorf("parameter %q is no whole step", agentName)
		}
		values[name] = json.Number(strconv.FormatInt(steps, 10))
	}
	return jcs.Digest(map[string]any{"id": entityID, "category": category, "action": action, "params": values})
}
