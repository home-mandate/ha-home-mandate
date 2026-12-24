// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"
)

var (
	errInvalidParams = errors.New("invalid_params")
	errNotSupported  = errors.New("not_supported")
)

// param describes one allowed parameter of an action.
type param struct {
	kind     string // "int", "number" or "enum"
	min, max float64
	// steps is how many steps of the vocabulary's unit make one unit of the agent's value
	// (100 for a volume level in percent); a number must be a whole step (SPEC-v0
	// section 4.5). An int is a whole step of 1.
	steps    float64
	rule     string // what the agent is told about a wrong number; empty: the default
	values   []string
	required bool
}

// actionSpec is a vocabulary action with the parameters agents give it. An action that is
// not executable is evaluated and logged but never sent: no adapter has a safe mapping
// for it.
type actionSpec struct {
	executable bool
	params     map[string]param
	// oneOf: the call carries exactly one of these alternatives, each completely
	// (vocabulary required_one_of): a temperature, or both ends of a range.
	oneOf [][]string
}

// celsiusTemperature is a temperature of set_temperature in a household that uses
// degrees Celsius: a setpoint or one end of a range.
var celsiusTemperature = param{kind: "number", min: -50, max: 100, steps: 100,
	rule: "must be a number between -50 and 100 in steps of 0.01 degrees"}

// temperatureParams are the parameters of set_temperature: a single setpoint, or the two
// ends of a range (Home Assistant profile, spec #84).
var temperatureParams = []string{"temperature", "target_temp_low", "target_temp_high"}

// setpointAlternatives: a setpoint is temperature, or target_temp_low with target_temp_high.
var setpointAlternatives = [][]string{{"temperature"}, {"target_temp_low", "target_temp_high"}}

// armModes are the arming modes of the vocabulary.
var armModes = []string{"home", "away", "night", "vacation", "custom_bypass"}

// vocabulary is SPEC-v0 section 5 with the parameters as agents name them until #238
// step 4 (commandnames.go translates them). "read" is answered by get_state and is no
// command.
var vocabulary = map[string]map[string]actionSpec{
	"light": {
		"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true},
		"set": {executable: true, params: map[string]param{
			"brightness_pct":    {kind: "int", min: 0, max: 100},
			"color_temp_kelvin": {kind: "int", min: 1000, max: 12000},
		}},
	},
	"switch": {"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true}},
	"climate": {
		"read": {},
		"set_temperature": {executable: true, params: map[string]param{
			"temperature": celsiusTemperature, "target_temp_low": celsiusTemperature, "target_temp_high": celsiusTemperature,
		}, oneOf: setpointAlternatives},
		"set_mode": {executable: true, params: map[string]param{"hvac_mode": {kind: "enum", required: true,
			values: []string{"off", "heat", "cool", "heat_cool", "auto", "dry", "fan_only"}}}},
	},
	"cover": {
		"read": {}, "open": {executable: true}, "close": {executable: true}, "stop": {executable: true},
		"set_position": {executable: true, params: map[string]param{"position": {kind: "int", min: 0, max: 100, required: true}}},
	},
	"gate": {"read": {}, "open": {executable: true}, "close": {executable: true}},
	"lock": {"read": {}, "lock": {executable: true}, "unlock": {executable: true}, "open": {executable: true}},
	"alarm": {
		"read":   {},
		"arm":    {executable: true, params: map[string]param{"mode": {kind: "enum", values: armModes, required: true}}},
		"disarm": {executable: true},
	},
	"camera": {"read": {}, "snapshot": {}}, // the image is only available over the HTTP API
	"media": {
		"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true},
		"play": {executable: true}, "pause": {executable: true},
		"set_volume": {executable: true, params: map[string]param{"volume_level": {kind: "number", min: 0, max: 1, steps: 100, required: true,
			rule: "must be a whole percent, 0 to 1 in steps of 0.01 (e.g. 0.33)"}}},
	},
	"sensor": {"read": {}},
	"scene":  {"read": {}, "activate": {executable: true}},
	"script": {"read": {}, "run": {executable: true}},
	"other":  {"read": {}, "set": {}}, // arbitrary entities have no safe mapping
}

// Actions returns the vocabulary actions of a category (SPEC-v0 section 5), sorted; the
// UI's device catalog offers exactly these. Unknown categories have none.
func Actions(category string) []string {
	return actionsOf(category)
}

// actionsOf returns the vocabulary of a category in a fixed order.
func actionsOf(category string) []string {
	var actions []string
	for a := range vocabulary[category] {
		actions = append(actions, a)
	}
	slices.Sort(actions)
	return actions
}

// fahrenheitTemperature is a temperature of set_temperature in a household that uses
// degrees Fahrenheit: the same range as in degrees Celsius, in its own unit.
var fahrenheitTemperature = param{kind: "number", min: -58, max: 212, steps: 100,
	rule: "must be a number between -58 and 212 in steps of 0.01 degrees"}

// specFor is the vocabulary entry of an action with its parameters in the household's
// temperature unit (spec #21 part B).
func specFor(category, action, temperatureUnit string) (actionSpec, bool) {
	spec, ok := vocabulary[category][action]
	if !ok || temperatureUnit != fahrenheit {
		return spec, ok
	}
	if _, has := spec.params["temperature"]; !has {
		return spec, ok
	}
	params := maps.Clone(spec.params)
	for _, name := range temperatureParams {
		params[name] = fahrenheitTemperature
	}
	spec.params = params
	return spec, ok
}

// buildCall checks an allowed action on the entity (with the identity the decision used)
// and returns the call the core will send as one command; a temperature is in the
// household's unit (temperatureUnit). An action no adapter can execute is errNotSupported,
// decided before anything is sent.
func buildCall(entityID, identity, category, action string, params map[string]any, temperatureUnit string) (plannedCall, error) {
	spec, ok := specFor(category, action, temperatureUnit)
	if !ok || action == "read" {
		return plannedCall{}, fmt.Errorf("%w: action %q", errInvalidParams, action)
	}
	data, err := callData(category, action, spec, params)
	if err != nil {
		return plannedCall{}, err
	}
	if !spec.executable {
		return plannedCall{}, errNotSupported
	}
	return plannedCall{EntityID: entityID, Identity: identity, Category: category, Action: action, Params: data,
		Unit: temperatureUnit}, nil
}

// callData checks the parameters of a vocabulary action and returns them checked, every
// number as the canonical value of its step.
func callData(category, action string, spec actionSpec, params map[string]any) (map[string]any, error) {
	data, err := checkParams(spec.params, params)
	if err != nil {
		return nil, err
	}
	if err := checkOneOf(spec.oneOf, params); err != nil {
		return nil, err
	}
	if category == "light" && action == "set" && len(data) == 0 {
		// Without a parameter "set" would be a plain turn_on, which the mandate may not allow.
		return nil, fmt.Errorf("%w: set needs brightness_pct or color_temp_kelvin", errInvalidParams)
	}
	return data, nil
}

// checkParams accepts only the declared parameters, with the declared types and ranges.
func checkParams(spec map[string]param, params map[string]any) (map[string]any, error) {
	data := map[string]any{}
	for name, value := range params {
		p, ok := spec[name]
		if !ok {
			return nil, fmt.Errorf("%w: unknown parameter %q", errInvalidParams, name)
		}
		v, err := p.check(value)
		if err != nil {
			return nil, fmt.Errorf("%w: %s %w", errInvalidParams, name, err)
		}
		data[name] = v
	}
	for name, p := range spec {
		if _, ok := params[name]; p.required && !ok {
			return nil, fmt.Errorf("%w: %s is required", errInvalidParams, name)
		}
	}
	return data, nil
}

// checkOneOf demands exactly one of the alternatives, completely: none, half of one or
// two of them are refused with a message that names them.
func checkOneOf(alternatives [][]string, params map[string]any) error {
	if len(alternatives) == 0 {
		return nil
	}
	complete := 0
	for _, alternative := range alternatives {
		present := 0
		for _, name := range alternative {
			if _, ok := params[name]; ok {
				present++
			}
		}
		switch present {
		case 0:
		case len(alternative):
			complete++
		default:
			return fmt.Errorf("%w: %s go together", errInvalidParams, strings.Join(alternative, " and "))
		}
	}
	names := make([]string, len(alternatives))
	for i, alternative := range alternatives {
		names[i] = strings.Join(alternative, " with ")
	}
	switch complete {
	case 1:
		return nil
	case 0:
		return fmt.Errorf("%w: %s, is required", errInvalidParams, strings.Join(names, ", or "))
	}
	return fmt.Errorf("%w: %s, not both", errInvalidParams, strings.Join(names, " or "))
}

func (p param) check(value any) (any, error) {
	switch p.kind {
	case "enum":
		s, ok := value.(string)
		if !ok || !slices.Contains(p.values, s) {
			return nil, fmt.Errorf("must be one of %s", strings.Join(p.values, ", "))
		}
		return s, nil
	default:
		steps := int64(p.steps)
		if p.kind == "int" || steps == 0 {
			steps = 1
		}
		n, ok := exactSteps(value, steps)
		v := float64(n) / float64(steps)
		if !ok || v < p.min || v > p.max {
			return nil, errors.New(p.message())
		}
		if p.kind == "int" {
			return int(n), nil
		}
		return v, nil
	}
}

// message tells the agent which numbers the parameter takes.
func (p param) message() string {
	if p.rule != "" {
		return p.rule
	}
	article := "a"
	if p.kind == "int" {
		article, p.kind = "an", "integer"
	}
	return fmt.Sprintf("must be %s %s between %g and %g", article, p.kind, p.min, p.max)
}

// jsonNumber is a JSON number (RFC 8259) whose exponent has at most two digits: far
// beyond any value of the vocabulary, and small enough to compute with exactly.
var jsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,30})(\.[0-9]{1,30})?([eE][+-]?[0-9]{1,2})?$`)

// exactSteps returns value in steps of the vocabulary's unit (steps per unit of the
// agent's value) and whether it is a whole number of them by its exact decimal value
// (SPEC-v0 section 4.5): 19.99 degrees are 1999 hundredths, 50.00000000000000000001
// percent is no whole percent. Numbers arrive as json.Number from the agent's arguments;
// a float64 counts by its shortest decimal form. The magnitude is at most 2^53 − 1 steps.
func exactSteps(value any, steps int64) (int64, bool) {
	var text string
	switch v := value.(type) {
	case json.Number:
		text = string(v)
	case float64:
		text = strconv.FormatFloat(v, 'g', -1, 64)
	case int:
		text = strconv.Itoa(v)
	default:
		return 0, false
	}
	if !jsonNumber.MatchString(text) {
		return 0, false
	}
	r, ok := new(big.Rat).SetString(text)
	if !ok {
		return 0, false
	}
	r.Mul(r, new(big.Rat).SetInt64(steps))
	if !r.IsInt() || !r.Num().IsInt64() {
		return 0, false
	}
	n := r.Num().Int64()
	if n > maxExactInteger || n < -maxExactInteger {
		return 0, false
	}
	return n, true
}
