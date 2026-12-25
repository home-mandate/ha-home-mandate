// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/home-mandate/spec/evaluator"
)

// The units Home Assistant reports for temperatures: metric and US customary households.
const (
	celsius    = "°C"
	fahrenheit = "°F"
)

// errTemperatureUnitUnknown: the household's temperature unit is not known yet (#42), so
// a temperature cannot be checked. Not the agent's fault: the request is unavailable.
var errTemperatureUnitUnknown = errors.New("temperature_unit_unknown")

// errTemperatureUnitChanged: a temperature was confirmed in one unit, and the household
// uses another one when it would be executed. Nothing is executed.
const errTemperatureUnitChanged = "temperature_unit_changed"

// unitOf is the unit a temperature among the parameters of an evaluation is in: "" if
// there is none.
func unitOf(parameters map[string]evaluator.Value) string {
	for name, p := range vocabulary["climate"]["set_temperature"].params {
		if _, ok := parameters[name]; ok && p.unit != "" {
			return p.unit
		}
	}
	return ""
}

// requestParameters checks the parameters of a vocabulary action before the decision and
// returns them as the parameters of the evaluation: the agent names them as the vocabulary
// does, in its units (SPEC-v0 section 4.5), so they are the checked values themselves. A
// value that is no integer in that unit, or no permitted value, makes the request invalid:
// an error wrapping errInvalidParams that names the parameter. A temperature while the
// household's unit is unknown gives errTemperatureUnitUnknown. An action outside the
// vocabulary has no parameters to check; the decision refuses it.
func requestParameters(category, action string, params map[string]any, temperatureUnit string) (map[string]evaluator.Value, error) {
	spec, ok := specFor(category, action, temperatureUnit)
	if !ok || action == "read" {
		return nil, nil
	}
	if err := checkTemperatureUnit(category, action, params, temperatureUnit); err != nil {
		return nil, err
	}
	data, err := callData(category, action, spec, params, temperatureUnit)
	if err != nil {
		return nil, err
	}
	return evaluationParameters(data)
}

// probeParameters are sample parameters of an action for a probe of the decision
// (list_my_permissions): every required parameter and the first alternative of a choice,
// each with a valid value. Which value does not matter to a deny or ask rule; an allow rule
// with constraints is asked for its limits after a no_match. Nil if the action has none,
// or a temperature cannot be checked while the household's unit is unknown.
func probeParameters(category, action, temperatureUnit string) map[string]evaluator.Value {
	spec, ok := specFor(category, action, temperatureUnit)
	if !ok {
		return nil
	}
	sample := map[string]any{}
	for name, p := range spec.params {
		if p.required {
			sample[name] = p.sample()
		}
	}
	if len(spec.oneOf) > 0 {
		for _, name := range spec.oneOf[0] {
			sample[name] = spec.params[name].sample()
		}
	}
	if len(sample) == 0 || checkTemperatureUnit(category, action, sample, temperatureUnit) != nil {
		return nil
	}
	parameters, err := evaluationParameters(sample)
	if err != nil {
		return nil
	}
	return parameters
}

// sample is a valid value of the parameter: the first permitted value, or the lower bound.
func (p param) sample() any {
	if p.kind == kindEnum {
		return p.values[0]
	}
	return p.min
}

// checkTemperatureUnit refuses a temperature the household cannot take: one in the other
// unit, with the parameter to use instead (a household that uses degrees Celsius gives
// temperature, one that uses degrees Fahrenheit temperature_f), one in a household whose
// unit is none of the two, and one while the unit is unknown. The parameters are checked
// in the order of their names, so that the answer is always the same.
func checkTemperatureUnit(category, action string, params map[string]any, unit string) error {
	declared := vocabulary[category][action].params
	for _, name := range slices.Sorted(maps.Keys(params)) {
		p, ok := declared[name]
		if !ok || p.unit == "" || p.unit == unit {
			continue
		}
		switch {
		case unit == "":
			return errTemperatureUnitUnknown
		case unit == celsius || unit == fahrenheit:
			return fmt.Errorf("%w: "+msgOtherUnit, errInvalidParams, name, p.text, unit, p.other)
		}
		return fmt.Errorf("%w: "+msgUnitUnknown, errInvalidParams, name, unit)
	}
	return nil
}

// evaluationParameters are the checked values as the parameters of the evaluation: an
// integer of the vocabulary's unit or a permitted text each; nil for none. A value of
// another type is a bug and fails closed with an error, it is never dropped.
func evaluationParameters(data map[string]any) (map[string]evaluator.Value, error) {
	var out map[string]evaluator.Value
	for name, value := range data {
		var v evaluator.Value
		switch value := value.(type) {
		case int64:
			v = evaluator.IntegerValue(value)
		case string:
			v = evaluator.StringValue(value)
		default:
			return nil, fmt.Errorf("parameter %s is no value of the vocabulary: %T", name, value)
		}
		if out == nil {
			out = map[string]evaluator.Value{}
		}
		out[name] = v
	}
	return out, nil
}
