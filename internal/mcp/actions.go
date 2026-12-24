// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"errors"
	"fmt"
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

// The kinds of parameters: an integer in the vocabulary's unit, or a text with permitted
// values.
const (
	kindInt  = "int"
	kindEnum = "enum"
)

// param describes one allowed parameter of an action: what the vocabulary declares, with
// the core's rule (vocabparams.go).
type param struct {
	paramRule
	kind     string // kindInt or kindEnum
	min, max int64  // the range of an integer, both inclusive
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

// vocabulary is SPEC-v0 section 5 as the core takes it, with the parameters of the
// vocabulary file (withParameters). "read" is answered by get_state and is no command.
var vocabulary = withParameters(map[string]map[string]actionSpec{
	"light":   {"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true}, "set": {executable: true}},
	"switch":  {"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true}},
	"climate": {"read": {}, "set_temperature": {executable: true}, "set_mode": {executable: true}},
	"cover": {
		"read": {}, "open": {executable: true}, "close": {executable: true}, "stop": {executable: true},
		"set_position": {executable: true},
	},
	"gate":   {"read": {}, "open": {executable: true}, "close": {executable: true}},
	"lock":   {"read": {}, "lock": {executable: true}, "unlock": {executable: true}, "open": {executable: true}},
	"alarm":  {"read": {}, "arm": {executable: true}, "disarm": {executable: true}},
	"camera": {"read": {}, "snapshot": {}}, // the image is only available over the HTTP API
	"media": {
		"read": {}, "turn_on": {executable: true}, "turn_off": {executable: true},
		"play": {executable: true}, "pause": {executable: true}, "set_volume": {executable: true},
	},
	"sensor": {"read": {}},
	"scene":  {"read": {}, "activate": {executable: true}},
	"script": {"read": {}, "run": {executable: true}},
	"other":  {"read": {}, "set": {}}, // arbitrary entities have no safe mapping
})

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

// specFor is the vocabulary entry of an action with its parameters in the household's
// temperature unit (spec #21 part B).
func specFor(category, action, temperatureUnit string) (actionSpec, bool) {
	spec, ok := vocabulary[category][action]
	return spec.inUnit(temperatureUnit), ok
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
	data, err := callData(category, action, spec, params, temperatureUnit)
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
func callData(category, action string, spec actionSpec, params map[string]any, temperatureUnit string) (map[string]any, error) {
	data, err := checkParams(category, action, spec.params, params, temperatureUnit)
	if err != nil {
		return nil, err
	}
	if err := checkOneOf(spec.oneOf, params); err != nil {
		return nil, err
	}
	if category == "light" && action == "set" && len(data) == 0 {
		// Without a parameter "set" would be a plain turn_on, which the mandate may not allow.
		return nil, fmt.Errorf("%w: "+msgLightSet, errInvalidParams)
	}
	return data, nil
}

// checkParams accepts only the declared parameters, with the declared types and ranges:
// an old name of Home Assistant is refused with what to use instead (renamed).
func checkParams(category, action string, spec map[string]param, params map[string]any, temperatureUnit string) (map[string]any, error) {
	data := map[string]any{}
	for name, value := range params {
		p, ok := spec[name]
		if !ok {
			if r, old := renamed[category][action][name]; old {
				return nil, fmt.Errorf("%w: "+msgRenamed, errInvalidParams, name, category, action, r.in(temperatureUnit))
			}
			return nil, fmt.Errorf("%w: "+msgUnknown, errInvalidParams, name)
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

// check returns value checked: a permitted text, or an integer of the range as int64. A
// number with a fraction is refused with how to write it, where the parameter has an
// example (a temperature, a volume), otherwise with the range.
func (p param) check(value any) (any, error) {
	if p.kind == kindEnum {
		s, ok := value.(string)
		if !ok || !slices.Contains(p.values, s) {
			return nil, fmt.Errorf(msgOneOf, strings.Join(p.values, ", "))
		}
		return s, nil
	}
	n, whole := exactSteps(value, 1)
	if !whole && p.example != "" && isNumber(value) {
		return nil, fmt.Errorf(msgFraction, p.text, p.example)
	}
	if !whole || n < p.min || n > p.max {
		return nil, fmt.Errorf(msgRange, p.min, p.max, p.text)
	}
	return n, nil
}

// isNumber tells whether value is a number as the agent's arguments carry it.
func isNumber(value any) bool {
	_, ok := decimalText(value)
	return ok
}

// maxExactInteger is the largest magnitude of an integer parameter (SPEC-v0 section 4.5).
const maxExactInteger = 1<<53 - 1

// decimalText is value as the decimal text of a JSON number, and whether it is one: a
// json.Number as the agent wrote it, a float64 by its shortest decimal form, an int.
func decimalText(value any) (string, bool) {
	var text string
	switch v := value.(type) {
	case json.Number:
		text = string(v)
	case float64:
		text = strconv.FormatFloat(v, 'g', -1, 64)
	case int:
		text = strconv.Itoa(v)
	case int64:
		text = strconv.FormatInt(v, 10)
	default:
		return "", false
	}
	return text, jsonNumber.MatchString(text)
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
	text, ok := decimalText(value)
	if !ok {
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
