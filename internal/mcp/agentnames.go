// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The names agents see, until #238 step 4: the catalog holds the states with the neutral
// names of the platform contract (platform.ReadingKind, caps), and read still shows them
// with the names of Home Assistant, as the Home Assistant profile lists them (SPEC-v0
// section 11.8). This file is the one translation table; nothing else in the core knows
// these names.

// agentAttribute is one attribute read shows: its name, and where its value comes from.
type agentAttribute struct {
	name string
	// value returns the value of the attribute of dev, and whether it has one.
	value func(dev catalog.Device) (any, bool)
}

// agentAttributes are the attributes read shows per category; a category it does not
// list shows nothing, other only its state.
var agentAttributes = map[string][]agentAttribute{
	"light": {fromReading("brightness", "brightness"), fromReading("color_mode", "color_mode"),
		fromReading("color_temp_kelvin", "color_temp_kelvin"), fromModes("supported_color_modes", "set")},
	"switch": nil,
	"climate": {fromReading("hvac_action", "action"), fromReading("current_temperature", "current_temperature"),
		fromReading("temperature", "setpoint"), fromReading("target_temp_low", "setpoint_low"),
		fromReading("target_temp_high", "setpoint_high"), fromModes("hvac_modes", "set_mode"),
		fromReading("min_temp", "min_setpoint"), fromReading("max_temp", "max_setpoint")},
	"cover":  {fromReading("current_position", "position")},
	"gate":   {fromReading("current_position", "position")},
	"lock":   nil,
	"alarm":  nil,
	"camera": nil,
	"media":  {fromReading("volume_level", "volume"), fromReading("is_volume_muted", "muted")},
	"sensor": {{"unit_of_measurement", stateUnit}, fromReading("device_class", "class")},
	"scene":  nil,
	"script": nil,
	"other":  nil,
}

// fromReading is the attribute name with the value of the reading of the same meaning;
// null if nobody knows it.
func fromReading(name, reading string) agentAttribute {
	return agentAttribute{name: name, value: func(dev catalog.Device) (any, bool) {
		r, ok := dev.Readings[reading]
		if !ok {
			return nil, false
		}
		return readingValue(r)
	}}
}

// readingValue is the value of r as JSON shows it; nil for a reading nobody knows.
func readingValue(r platform.Reading) (any, bool) {
	switch r.Value.Kind {
	case platform.KindNumber:
		return r.Value.Number, true
	case platform.KindText:
		return r.Value.Text, true
	case platform.KindBool:
		return r.Value.Bool, true
	}
	return nil, r.Quality == platform.QualityUnknown
}

// fromModes is the attribute name with the modes of action as a list, also an empty
// one; none if the caps say nothing about them.
func fromModes(name, action string) agentAttribute {
	return agentAttribute{name: name, value: func(dev catalog.Device) (any, bool) {
		c, ok := dev.Caps[action]
		if !ok || c.Modes == nil {
			return nil, false
		}
		out := make([]any, len(c.Modes))
		for i, m := range c.Modes {
			out[i] = m
		}
		return out, true
	}}
}

// stateUnit is the unit of the state, unit_of_measurement of a sensor; none without one.
func stateUnit(dev catalog.Device) (any, bool) {
	unit := dev.Readings["state"].Unit
	return unit, unit != ""
}

// Home Assistant's words for a state nobody knows, as read shows them.
const (
	agentUnavailable = "unavailable"
	agentUnknown     = "unknown"
)

// agentState is the state as Home Assistant showed it: "unavailable" while the platform
// cannot reach the device, "unknown" while nobody knows the state, else the state.
func agentState(dev catalog.Device, r platform.Reading) string {
	switch {
	case !dev.Available:
		return agentUnavailable
	case r.Quality == platform.QualityUnknown:
		return agentUnknown
	}
	return r.Value.Text
}

// temperatureReadings are the readings of a climate device in its temperature unit, in
// the order their unit is looked for.
var temperatureReadings = []string{"current_temperature", "setpoint", "setpoint_low", "setpoint_high", "min_setpoint", "max_setpoint"}

// deviceTemperatureUnit is the unit of the temperature readings of dev, the first one
// that has one; empty if none has.
func deviceTemperatureUnit(dev catalog.Device) string {
	i := slices.IndexFunc(temperatureReadings, func(name string) bool { return dev.Readings[name].Unit != "" })
	if i < 0 {
		return ""
	}
	return dev.Readings[temperatureReadings[i]].Unit
}
