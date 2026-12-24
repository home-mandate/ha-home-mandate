// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"math/big"
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/home-mandate/spec/jcs"
)

// The core's call before commands (#238 step 3), frozen as it was in v0.1.6: buildCall made
// a service call of Home Assistant and callDigest its fingerprint. FuzzFingerprint judges
// the fingerprint of commands by it, and the transition tests make digests of the old
// form with it. Nothing here may change; the gateway does not use it.

// oldServiceCall is hass.ServiceCall as it was.
type oldServiceCall struct {
	Domain   string
	Service  string
	EntityID string
	Data     map[string]any
}

// oldParam describes one allowed parameter of an action.
type oldParam struct {
	kind     string // "int", "number" or "enum"
	min, max float64
	// steps is how many steps of the oldVocabulary's unit make one unit of the service call
	// (100 for a volume level in percent); a number must be a whole step (SPEC-v0
	// section 4.5). An int is a whole step of 1.
	steps    float64
	rule     string // what the agent is told about a wrong number; empty: the default
	values   []string
	required bool
}

// oldActionSpec maps a oldVocabulary action to a Home Assistant service. An empty service
// means the action is evaluated and logged but cannot be executed in v0.1.
type oldActionSpec struct {
	service string
	params  map[string]oldParam
	// oneOf: the call carries exactly one of these alternatives, each completely
	// (oldVocabulary required_one_of): a temperature, or both ends of a range.
	oneOf [][]string
}

// oldCelsiusTemperature is a temperature of set_temperature in a household that uses
// degrees Celsius: a setpoint or one end of a range.
var oldCelsiusTemperature = oldParam{kind: "number", min: -50, max: 100, steps: 100,
	rule: "must be a number between -50 and 100 in steps of 0.01 degrees"}

// oldTemperatureParams are the parameters of set_temperature: a single setpoint, or the two
// ends of a range (Home Assistant profile, spec #84).
var oldTemperatureParams = []string{"temperature", "target_temp_low", "target_temp_high"}

// oldSetpointAlternatives: a setpoint is temperature, or target_temp_low with target_temp_high.
var oldSetpointAlternatives = [][]string{{"temperature"}, {"target_temp_low", "target_temp_high"}}

// oldArmModes are the arming modes of the oldVocabulary; each is an arming service of Home
// Assistant (alarm_arm_<mode>).
var oldArmModes = []string{"home", "away", "night", "vacation", "custom_bypass"}

// oldVocabulary is SPEC-v0 section 5 with the services of the reference implementation.
// "read" is answered by get_state and needs no service.
var oldVocabulary = map[string]map[string]oldActionSpec{
	"light": {
		"read": {}, "turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"},
		"set": {service: "turn_on", params: map[string]oldParam{
			"brightness_pct":    {kind: "int", min: 0, max: 100},
			"color_temp_kelvin": {kind: "int", min: 1000, max: 12000},
		}},
	},
	"switch": {"read": {}, "turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"}},
	"climate": {
		"read": {},
		"set_temperature": {service: "set_temperature", params: map[string]oldParam{
			"temperature": oldCelsiusTemperature, "target_temp_low": oldCelsiusTemperature, "target_temp_high": oldCelsiusTemperature,
		}, oneOf: oldSetpointAlternatives},
		"set_mode": {service: "set_hvac_mode", params: map[string]oldParam{"hvac_mode": {kind: "enum", required: true,
			values: []string{"off", "heat", "cool", "heat_cool", "auto", "dry", "fan_only"}}}},
	},
	"cover": {
		"read": {}, "open": {service: "open_cover"}, "close": {service: "close_cover"}, "stop": {service: "stop_cover"},
		"set_position": {service: "set_cover_position", params: map[string]oldParam{"position": {kind: "int", min: 0, max: 100, required: true}}},
	},
	"gate": {"read": {}, "open": {service: "open_cover"}, "close": {service: "close_cover"}},
	"lock": {"read": {}, "lock": {service: "lock"}, "unlock": {service: "unlock"}, "open": {service: "open"}},
	"alarm": {
		"read":   {},
		"arm":    {service: "alarm_arm_", params: map[string]oldParam{"mode": {kind: "enum", values: oldArmModes, required: true}}},
		"disarm": {service: "alarm_disarm"},
	},
	"camera": {"read": {}, "snapshot": {}}, // the image is only available over the HTTP API
	"media": {
		"read": {}, "turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"},
		"play": {service: "media_play"}, "pause": {service: "media_pause"},
		"set_volume": {service: "volume_set", params: map[string]oldParam{"volume_level": {kind: "number", min: 0, max: 1, steps: 100, required: true,
			rule: "must be a whole percent, 0 to 1 in steps of 0.01 (e.g. 0.33)"}}},
	},
	"sensor": {"read": {}},
	"scene":  {"read": {}, "activate": {service: "turn_on"}},
	"script": {"read": {}, "run": {service: "turn_on"}},
	"other":  {"read": {}, "set": {}}, // arbitrary entities have no safe mapping
}

// oldFahrenheitTemperature is a temperature of set_temperature in a household that uses
// degrees Fahrenheit: the same range as in degrees Celsius, in its own unit.
var oldFahrenheitTemperature = oldParam{kind: "number", min: -58, max: 212, steps: 100,
	rule: "must be a number between -58 and 212 in steps of 0.01 degrees"}

// oldSpecFor is the oldVocabulary entry of an action with its parameters in the household's
// temperature unit (spec #21 part B).
func oldSpecFor(category, action, temperatureUnit string) (oldActionSpec, bool) {
	spec, ok := oldVocabulary[category][action]
	if !ok || temperatureUnit != fahrenheit {
		return spec, ok
	}
	if _, has := spec.params["temperature"]; !has {
		return spec, ok
	}
	params := maps.Clone(spec.params)
	for _, name := range oldTemperatureParams {
		params[name] = oldFahrenheitTemperature
	}
	spec.params = params
	return spec, ok
}

// oldBuildCall turns an allowed action into exactly one service call on the entity; a
// temperature is in the household's unit (temperatureUnit).
func oldBuildCall(entityID, category, action string, params map[string]any, temperatureUnit string) (oldServiceCall, error) {
	spec, ok := oldSpecFor(category, action, temperatureUnit)
	if !ok || action == "read" {
		return oldServiceCall{}, fmt.Errorf("%w: action %q", errInvalidParams, action)
	}
	data, err := oldCallData(category, action, spec, params)
	if err != nil {
		return oldServiceCall{}, err
	}
	if spec.service == "" {
		return oldServiceCall{}, errNotSupported
	}
	domain, _, _ := strings.Cut(entityID, ".")
	service := spec.service
	if category == "alarm" && action == "arm" {
		// The mode is required and checked; it is part of the service, not of the data.
		mode, _ := data["mode"].(string)
		service += mode
		data = nil
	}
	return oldServiceCall{Domain: domain, Service: service, EntityID: entityID, Data: data}, nil
}

// oldCallData checks the parameters of a oldVocabulary action and returns the data of its
// service call, every number as the canonical value of its step.
func oldCallData(category, action string, spec oldActionSpec, params map[string]any) (map[string]any, error) {
	data, err := oldCheckParams(spec.params, params)
	if err != nil {
		return nil, err
	}
	if err := oldCheckOneOf(spec.oneOf, params); err != nil {
		return nil, err
	}
	if category == "light" && action == "set" && len(data) == 0 {
		// Without a parameter "set" would be a plain turn_on, which the mandate may not allow.
		return nil, fmt.Errorf("%w: set needs brightness_pct or color_temp_kelvin", errInvalidParams)
	}
	return data, nil
}

// oldCheckParams accepts only the declared parameters, with the declared types and ranges.
func oldCheckParams(spec map[string]oldParam, params map[string]any) (map[string]any, error) {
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

// oldCheckOneOf demands exactly one of the alternatives, completely: none, half of one or
// two of them are refused with a message that names them.
func oldCheckOneOf(alternatives [][]string, params map[string]any) error {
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

func (p oldParam) check(value any) (any, error) {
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
		n, ok := oldExactSteps(value, steps)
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
func (p oldParam) message() string {
	if p.rule != "" {
		return p.rule
	}
	article := "a"
	if p.kind == "int" {
		article, p.kind = "an", "integer"
	}
	return fmt.Sprintf("must be %s %s between %g and %g", article, p.kind, p.min, p.max)
}

// oldJsonNumber is a JSON number (RFC 8259) whose exponent has at most two digits: far
// beyond any value of the oldVocabulary, and small enough to compute with exactly.
var oldJsonNumber = regexp.MustCompile(`^-?(0|[1-9][0-9]{0,30})(\.[0-9]{1,30})?([eE][+-]?[0-9]{1,2})?$`)

// oldExactSteps returns value in steps of the oldVocabulary's unit (steps per unit of the
// service call) and whether it is a whole number of them by its exact decimal value
// (SPEC-v0 section 4.5): 19.99 degrees are 1999 hundredths, 50.00000000000000000001
// percent is no whole percent. Numbers arrive as json.Number from the agent's arguments;
// a float64 counts by its shortest decimal form. The magnitude is at most 2^53 − 1 steps.
func oldExactSteps(value any, steps int64) (int64, bool) {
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
	if !oldJsonNumber.MatchString(text) {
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

// oldCallDigest is the digest of the effective call: domain, service and data as they would
// be executed, canonicalised (RFC 8785), so that 50 and 50.0 or another key order are the
// same call. A number of a declared parameter counts in whole steps of the oldVocabulary's
// unit, as everywhere in the specification (SPEC-v0 section 4.5): 21.5 degrees is 2150, a
// volume level of 0.4 is 40 (issue #108). So the canonical form holds integers only. It is
// empty if a number is no whole step or the call cannot be encoded, which never happens
// for a call that oldBuildCall made.
func oldCallDigest(category, action string, call oldServiceCall) string {
	params := oldVocabulary[category][action].params
	stepped := make(map[string]any, len(call.Data))
	for name, value := range call.Data {
		p, declared := params[name]
		if !declared || (p.kind != "int" && p.kind != "number") {
			stepped[name] = value
			continue
		}
		n, ok := oldExactSteps(value, int64(max(p.steps, 1)))
		if !ok {
			return ""
		}
		stepped[name] = n
	}
	data, err := json.Marshal(map[string]any{"domain": call.Domain, "service": call.Service, "entity_id": call.EntityID, "data": stepped})
	if err != nil {
		return ""
	}
	var generic any
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.UseNumber()
	if err := dec.Decode(&generic); err != nil {
		return ""
	}
	canonical, err := jcs.Canonicalize(generic)
	if err != nil {
		return ""
	}
	sum := sha256.Sum256(canonical)
	return "sha256:" + hex.EncodeToString(sum[:])
}
