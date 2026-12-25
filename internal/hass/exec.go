// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The executor is the Home Assistant adapter for commands (platform.Executor): the core
// decides a neutral command, and the executor narrows it, puts it in Home Assistant's
// terms (one service call on one entity) and reports what became of it. It only ever
// refuses: it never changes the target, the action or a value. Its checks, in order, each
// refusing with OutcomeRefusedByAdapter and nothing sent:
//
//  1. the category and action are on its allowlist (commandSpecs);
//  2. the entity's domain fits the category (categoryDomains);
//  3. the directory's last fetch has the entity, under the command's category and identity
//     (empty equals empty);
//  4. every parameter is one the action takes, of its kind, and a temperature is in the
//     household's unit;
//  5. a mode of the vocabulary has an HVAC mode of Home Assistant (hvacModeOf): auto is
//     heat_cool on an entity that offers heat_cool, otherwise auto.
//
// The service call then passes checkServiceCall, the last line before the wire.

// Caller calls Home Assistant's services; Client is one.
type Caller interface {
	CallService(ctx context.Context, call ServiceCall) error
	Connected() bool
}

// Resources answers category and identity of an entity as the directory has it, and the
// modes of an action the entity's last state reported (caps); Directory is one.
type Resources interface {
	Resource(id string) (category, identity string, ok bool)
	// Modes returns the modes of action in the caps of the entity's last state sent to the
	// core; nil if they do not say.
	Modes(id, action string) []string
}

// ExecutorConfig configures NewExecutor.
type ExecutorConfig struct {
	Calls     Caller
	Resources Resources
	// TemperatureUnit returns Home Assistant's temperature unit, "" while it is not known.
	// nil: unknown.
	TemperatureUnit func() string
}

// Executor carries out the core's commands on Home Assistant.
type Executor struct {
	calls     Caller
	resources Resources
	unit      func() string
}

var _ platform.Executor = (*Executor)(nil)

// NewExecutor returns the executor of cfg.
func NewExecutor(cfg ExecutorConfig) *Executor {
	unit := cfg.TemperatureUnit
	if unit == nil {
		unit = func() string { return "" }
	}
	return &Executor{calls: cfg.Calls, resources: cfg.Resources, unit: unit}
}

// Connected reports whether Home Assistant is connected right now.
func (e *Executor) Connected() bool {
	return e.calls.Connected()
}

// The units Home Assistant reports for temperatures in degrees Celsius and Fahrenheit.
const (
	unitCelsius    = "°C"
	unitFahrenheit = "°F"
)

// Which household unit a temperature parameter belongs to.
const (
	anyUnit = iota
	celsiusOnly
	fahrenheitOnly
)

// commandParam maps a parameter of the vocabulary to the data of a service call.
type commandParam struct {
	data string        // its name in the service data
	kind platform.Kind // its kind in the command
	// scale is how many steps of the vocabulary's unit make one unit of the service data:
	// 1 sends the whole number as an int, 100 sends hundredths as a float64.
	scale int64
	unit  int // anyUnit, celsiusOnly or fahrenheitOnly
	// texts, for a text, are the values the adapter passes on; any other is refused.
	texts []string
}

// commandSpec maps an action of the vocabulary to a service.
type commandSpec struct {
	service string
	params  map[string]commandParam
}

// wholeParam, hundredthsParam and textParam are the forms of the parameters. A text
// parameter takes only the values given.
func wholeParam(data string) commandParam {
	return commandParam{data: data, kind: platform.KindNumber, scale: 1}
}

func hundredthsParam(data string, unit int) commandParam {
	return commandParam{data: data, kind: platform.KindNumber, scale: 100, unit: unit}
}

func textParam(data string, values ...string) commandParam {
	return commandParam{data: data, kind: platform.KindText, texts: values}
}

// armService begins the service of arming; the mode ends it (alarm_arm_<mode>).
const armService = "alarm_arm_"

// commandSpecs is the allowlist of the executor: every action of the vocabulary it
// carries out, with its service and parameters (Home Assistant profile). An action
// without an entry is refused.
var commandSpecs = map[string]map[string]commandSpec{
	"light": {"turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"},
		"set": {service: "turn_on", params: map[string]commandParam{
			"brightness": wholeParam("brightness_pct"), "color_temp_kelvin": wholeParam("color_temp_kelvin")}}},
	"switch": {"turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"}},
	"climate": {
		"set_temperature": {service: "set_temperature", params: map[string]commandParam{
			"temperature":        hundredthsParam("temperature", celsiusOnly),
			"temperature_low":    hundredthsParam("target_temp_low", celsiusOnly),
			"temperature_high":   hundredthsParam("target_temp_high", celsiusOnly),
			"temperature_f":      hundredthsParam("temperature", fahrenheitOnly),
			"temperature_low_f":  hundredthsParam("target_temp_low", fahrenheitOnly),
			"temperature_high_f": hundredthsParam("target_temp_high", fahrenheitOnly),
		}},
		// The modes of the vocabulary that Home Assistant has an HVAC mode for (hvacModeOf);
		// emergency_heat, precooling and sleep have none and are refused.
		"set_mode": {service: "set_hvac_mode", params: map[string]commandParam{"mode": textParam("hvac_mode",
			"off", "heat", "cool", "auto", "dry", "fan_only")}},
	},
	"cover": {"open": {service: "open_cover"}, "close": {service: "close_cover"}, "stop": {service: "stop_cover"},
		"set_position": {service: "set_cover_position", params: map[string]commandParam{"position": wholeParam("position")}}},
	"gate": {"open": {service: "open_cover"}, "close": {service: "close_cover"}},
	"lock": {"lock": {service: "lock"}, "unlock": {service: "unlock"}, "open": {service: "open"}},
	// The mode of arming is part of the service, not of the data (armCall).
	"alarm": {"arm": {service: armService, params: map[string]commandParam{"mode": textParam("mode",
		"home", "away", "night", "vacation", "custom_bypass")}},
		"disarm": {service: "alarm_disarm"}},
	"media": {"turn_on": {service: "turn_on"}, "turn_off": {service: "turn_off"},
		"play": {service: "media_play"}, "pause": {service: "media_pause"},
		"set_volume": {service: "volume_set", params: map[string]commandParam{"volume": hundredthsParam("volume_level", anyUnit)}}},
	"scene":  {"activate": {service: "turn_on"}},
	"script": {"run": {service: "turn_on"}},
}

// categoryDomains is the domain of Home Assistant an entity of each category has.
var categoryDomains = map[string]string{
	"light": "light", "switch": "switch", "climate": "climate", "cover": "cover", "gate": "cover", "lock": "lock",
	"alarm": "alarm_control_panel", "media": "media_player", "scene": "scene", "script": "script",
}

// Why the executor refused a command; the details name no value of the command.
const (
	detailNotAllowed   = "refused: the action is not on the allowlist"
	detailWrongDomain  = "refused: the entity's domain does not fit the category"
	detailUnknown      = "refused: the directory does not have the entity"
	detailCategory     = "refused: the directory has the entity under another category"
	detailIdentity     = "refused: the directory has the entity under another identity"
	detailParam        = "refused: a parameter the action does not take, or of another kind"
	detailUnit         = "refused: a temperature in another unit than the household's"
	detailText         = "refused: a text the action does not take"
	detailNoMode       = "refused: arming without a mode"
	detailEnded        = "not sent: ctx or deadline ended before the call"
	detailClientRefuse = "refused by the client: "
)

// Execute narrows c, calls its service once and reports the outcome; it never retries.
// The call ends at c.Deadline at the latest.
func (e *Executor) Execute(ctx context.Context, c platform.Command) platform.Result {
	call, refusal := e.serviceCall(c)
	if refusal != "" {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: refusal}
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	if ctx.Err() != nil {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: detailEnded}
	}
	return outcomeOf(e.calls.CallService(ctx, call))
}

// serviceCall returns the service call of c, or why the executor refuses it.
func (e *Executor) serviceCall(c platform.Command) (ServiceCall, string) {
	spec, ok := commandSpecs[c.Target.Category][c.Action]
	if !ok {
		return ServiceCall{}, detailNotAllowed
	}
	domain, _, _ := strings.Cut(c.Target.ID, ".")
	if domain != categoryDomains[c.Target.Category] {
		return ServiceCall{}, detailWrongDomain
	}
	if refusal := e.checkTarget(c.Target); refusal != "" {
		return ServiceCall{}, refusal
	}
	data, refusal := e.serviceData(spec, c.Params)
	if refusal != "" {
		return ServiceCall{}, refusal
	}
	call := ServiceCall{Domain: domain, Service: spec.service, EntityID: c.Target.ID, Data: data}
	switch {
	case c.Target.Category == "alarm" && c.Action == "arm":
		return armCall(call)
	case c.Target.Category == "climate" && c.Action == "set_mode":
		mode, _ := data["hvac_mode"].(string)
		data["hvac_mode"] = hvacModeOf(mode, e.resources.Modes(c.Target.ID, c.Action))
	}
	return call, ""
}

// hvacModeOf is the HVAC mode of Home Assistant for mode of the vocabulary on an entity
// that offers modes (nil: unknown). The vocabulary's auto is Home Assistant's heat_cool or
// auto (Home Assistant profile): heat_cool where the entity offers it, as it means Matter's
// Auto, else auto. An entity that offers both cannot be set to Home Assistant's auto until
// home-mandate/spec#263 is decided. Every other mode has the same name.
func hvacModeOf(mode string, modes []string) string {
	if mode == "auto" && slices.Contains(modes, "heat_cool") {
		return "heat_cool"
	}
	return mode
}

// checkTarget compares the target with the directory's last fetch.
func (e *Executor) checkTarget(t platform.Target) string {
	category, identity, ok := e.resources.Resource(t.ID)
	switch {
	case !ok:
		return detailUnknown
	case category != t.Category:
		return detailCategory
	case identity != t.Identity:
		return detailIdentity
	}
	return ""
}

// serviceData returns the service data of the parameters, never nil: Home Assistant gets
// {} for none. Whole numbers go as int, hundredths as the float64 of the value. A
// temperature goes only to a household whose unit is exactly its own: one in degrees
// Celsius where Home Assistant reports °C, one in degrees Fahrenheit where it reports °F;
// in any other unit, an unknown one included, it is refused.
func (e *Executor) serviceData(spec commandSpec, params map[string]platform.Value) (map[string]any, string) {
	data := make(map[string]any, len(params))
	household := ""
	if len(params) > 0 {
		household = e.unit()
	}
	for name, v := range params {
		p, ok := spec.params[name]
		if !ok || v.Kind != p.kind {
			return nil, detailParam
		}
		if p.unit == celsiusOnly && household != unitCelsius || p.unit == fahrenheitOnly && household != unitFahrenheit {
			return nil, detailUnit
		}
		if p.kind == platform.KindText && !slices.Contains(p.texts, v.Text) {
			return nil, detailText
		}
		data[p.data] = p.value(v)
	}
	return data, ""
}

// value is v as the service data has it.
func (p commandParam) value(v platform.Value) any {
	switch {
	case p.kind == platform.KindText:
		return v.Text
	case p.scale == 1:
		return int(v.Number)
	}
	return float64(int64(v.Number)) / float64(p.scale)
}

// armCall moves the mode of arming into the service: alarm_arm_<mode>, without data.
// checkServiceCall refuses a mode that is no service of the allowlist.
func armCall(call ServiceCall) (ServiceCall, string) {
	mode, _ := call.Data["mode"].(string)
	if mode == "" {
		return ServiceCall{}, detailNoMode
	}
	call.Service += mode
	call.Data = nil
	return call, ""
}

// outcomeOf is the outcome of a service call that returned err, as the client's contract
// says (CallService): ErrOutcomeUnknown went out, or may have; ErrDisconnected and the
// context's error alone were not sent; ErrCommandNotAllowed and ErrNotEncodable were
// refused by the client before sending; a refusal by Home Assistant (CommandError) was
// sent. Any other error counts as sent and refused, as the core has always recorded it
// (ha_error); the client returns none today.
func outcomeOf(err error) platform.Result {
	var refused *CommandError
	switch {
	case err == nil:
		return platform.Result{Outcome: platform.OutcomeDone}
	case errors.Is(err, ErrOutcomeUnknown):
		return platform.Result{Outcome: platform.OutcomeUnknown, Detail: err.Error()}
	case errors.Is(err, ErrDisconnected), errors.Is(err, context.Canceled), errors.Is(err, context.DeadlineExceeded):
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: err.Error()}
	case errors.Is(err, ErrCommandNotAllowed):
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: detailClientRefuse + err.Error()}
	case errors.Is(err, ErrNotEncodable):
		// Its text may quote a value that could not be encoded.
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: detailClientRefuse + ErrNotEncodable.Error()}
	case errors.As(err, &refused):
		return platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: refused.Error()}
	}
	return platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "unexpected error: " + err.Error()}
}
