// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// What an entity can do (issue #89, SPEC-v0 section 11.1 item 11): nobody is asked for an
// action the entity cannot carry out. The adapter reports it in the caps of the state
// (platform.State.Caps): an action missing from them is one the entity cannot do, the
// modes of an action are those it takes. An entity whose caps are nil tells nothing and is
// asked as before. Caps only ever narrow: whether an action is allowed the PDP decides
// regardless.

// The modes of the caps (#238 step 2b): set_temperature takes a single setpoint, a range,
// or both; the modes of light's set are its color modes, those of climate's set_mode the
// HVAC modes, those of alarm's arm the arm modes of the vocabulary.
const (
	modeSetpoint      = "setpoint"
	modeSetpointRange = "setpoint_range"
)

// brightnessModes are the color modes of a light that have a brightness.
var brightnessModes = []string{"brightness", "color_temp", "hs", "xy", "rgb", "rgbw", "rgbww", "white"}

// canDo tells whether the entity with caps can carry out the call of action; true when
// caps are nil.
func canDo(category, action string, call hass.ServiceCall, caps map[string]platform.ActionCap) bool {
	if caps == nil {
		return true
	}
	c, ok := caps[action]
	if !ok {
		return false
	}
	switch {
	case c.Modes == nil:
		return true
	case category == "light" && action == "set":
		if _, ok := call.Data["color_temp_kelvin"]; ok && !slices.Contains(c.Modes, "color_temp") {
			return false
		}
		if _, ok := call.Data["brightness_pct"]; ok && !slices.ContainsFunc(c.Modes, func(m string) bool { return slices.Contains(brightnessModes, m) }) {
			return false
		}
		return true
	case category == "climate" && action == "set_mode":
		mode, _ := call.Data["hvac_mode"].(string)
		return slices.Contains(c.Modes, mode)
	case category == "alarm" && action == "arm":
		return slices.Contains(c.Modes, strings.TrimPrefix(call.Service, vocabulary["alarm"]["arm"].service))
	case category == "climate" && action == "set_temperature":
		// A range setpoint needs the range, a single one the other (spec #84).
		if isRange(call) {
			return slices.Contains(c.Modes, modeSetpointRange)
		}
		return slices.Contains(c.Modes, modeSetpoint)
	}
	return true
}

// actionsItCanDo is the vocabulary of the category less the actions the entity cannot
// carry out with any parameters, in the vocabulary's order.
func actionsItCanDo(category string, caps map[string]platform.ActionCap) []string {
	return slices.DeleteFunc(actionsOf(category), func(action string) bool { return !canDoSome(category, action, caps) })
}

// canDoSome tells whether the entity can carry out action with some parameters.
func canDoSome(category, action string, caps map[string]platform.ActionCap) bool {
	if caps == nil {
		return true
	}
	c, ok := caps[action]
	switch {
	case !ok:
		return false
	case category == "light" && action == "set":
		return canDo(category, action, hass.ServiceCall{Data: map[string]any{"brightness_pct": 0}}, caps) ||
			canDo(category, action, hass.ServiceCall{Data: map[string]any{"color_temp_kelvin": 0}}, caps)
	case category == "climate" && (action == "set_mode" || action == "set_temperature"), category == "alarm" && action == "arm":
		return c.Modes == nil || len(c.Modes) > 0
	}
	return true
}

// Parameter forms of set_temperature as the agent names them.
const (
	singleSetpoint = "set_temperature with temperature"
	rangeSetpoint  = "set_temperature with target_temp_low and target_temp_high"
)

// requestedForm names the action as requested: for set_temperature with the form of the
// setpoint, which decides whether the thermostat can carry it out.
func requestedForm(category, action string, call hass.ServiceCall) string {
	switch {
	case category != "climate" || action != "set_temperature":
		return action
	case isRange(call):
		return rangeSetpoint
	}
	return singleSetpoint
}

// supportedForm names the action an entity can carry out: for set_temperature the one
// form of the setpoint the thermostat takes, or the bare action when it takes both or the
// caps do not say.
func supportedForm(category, action string, caps map[string]platform.ActionCap) string {
	modes := caps[action].Modes
	if category != "climate" || action != "set_temperature" || modes == nil {
		return action
	}
	single, ranged := slices.Contains(modes, modeSetpoint), slices.Contains(modes, modeSetpointRange)
	switch {
	case single && !ranged:
		return singleSetpoint
	case ranged && !single:
		return rangeSetpoint
	}
	return action
}

// isRange tells whether a set_temperature call sets a range of two temperatures.
func isRange(call hass.ServiceCall) bool {
	_, ok := call.Data["target_temp_low"]
	return ok
}
