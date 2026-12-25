// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"math"
	"slices"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The names agents read (#238 step 4b): the catalog holds the states with the neutral
// names of the platform contract (platform.ReadingKind, caps), and read shows them by the
// names and in the units of the vocabulary, the same as the parameters agents send since
// step 4a. This is the gateway's own documented list of SPEC-v0 section 11.8
// (docs/agents.md "What read returns"), the one translation table; nothing else in the
// core knows these names. Words of a state other than a climate device's mode stay the
// platform's until the vocabulary has states (spec#31).

// agentAttribute is one attribute read shows: its name, and where its value comes from.
type agentAttribute struct {
	name string
	// value returns the value of the attribute of dev, and whether it has one.
	value func(dev catalog.Device) (any, bool)
}

// Bounds of the numbers read shows: a reading beyond them is no measurement a device
// makes, and read shows it as null, as one nobody knows, and the gateway logs it
// (rangeWarnings) rather than show it as a whole number.
const (
	maxPercent = 100
	// maxKelvin bounds a color temperature; the vocabulary sets 1000 to 12000 K, a light
	// may report beyond that.
	maxKelvin = 100_000
	// maxHundredths bounds a temperature in hundredths of a degree: 10000 degrees.
	maxHundredths = 1_000_000
)

// agentAttributes are the attributes read shows per category; a category it does not
// list shows nothing, other only its state.
var agentAttributes = map[string][]agentAttribute{
	"light": {brightness("brightness", "brightness"), fromReading("color_mode", "color_mode"),
		whole("color_temp_kelvin", "color_temp_kelvin", 0, maxKelvin), fromModes("color_modes", "set")},
	"switch": nil,
	"climate": slices.Concat([]agentAttribute{fromReading("action", "action"), {"modes", climateModes}},
		temperature("current_temperature", "current_temperature"), temperature("temperature", "setpoint"),
		temperature("temperature_low", "setpoint_low"), temperature("temperature_high", "setpoint_high"),
		temperature("min_temperature", "min_setpoint"), temperature("max_temperature", "max_setpoint")),
	"cover":  {percent("position", "position")},
	"gate":   {percent("position", "position")},
	"lock":   nil,
	"alarm":  nil,
	"camera": nil,
	"media":  {percent("volume", "volume"), fromReading("muted", "muted")},
	"sensor": {{"unit", stateUnit}, fromReading("class", "class")},
	"scene":  nil,
	"script": nil,
	"other":  nil,
}

// fromReading is the attribute name with the value of the reading as it is, a text or a
// boolean; null if nobody knows it, none if it is of another kind than the contract gives
// the reading (which the platform's checks already keep out of the catalog).
func fromReading(name, reading string) agentAttribute {
	return agentAttribute{name: name, value: func(dev catalog.Device) (any, bool) {
		r, ok := dev.Readings[reading]
		kind, known := platform.ReadingKind(dev.Category, reading)
		switch {
		case !ok || !known:
			return nil, false
		case r.Quality == platform.QualityUnknown:
			return nil, true
		case r.Value.Kind != kind:
			return nil, false
		case kind == platform.KindBool:
			return r.Value.Bool, true
		}
		return r.Value.Text, kind == platform.KindText
	}}
}

// percent is the attribute name with the number reading in whole percent.
func percent(name, reading string) agentAttribute {
	return whole(name, reading, 0, maxPercent)
}

// brightness is the attribute name with the brightness reading in whole percent, at least 1
// for any brightness above 0: a light that is on and lit is not at 0 %, which an agent
// would take for off.
func brightness(name, reading string) agentAttribute {
	return agentAttribute{name: name, value: func(dev catalog.Device) (any, bool) {
		r := dev.Readings[reading]
		v, ok := wholeValue(reading, r, 1, 0, maxPercent)
		if v == int64(0) && r.Value.Number > 0 {
			return int64(1), ok
		}
		return v, ok
	}}
}

// whole is the attribute name with the number reading rounded to the nearest whole
// number in min to max; null if nobody knows it.
func whole(name, reading string, minimum, maximum int64) agentAttribute {
	return agentAttribute{name: name, value: func(dev catalog.Device) (any, bool) {
		return wholeValue(reading, dev.Readings[reading], 1, minimum, maximum)
	}}
}

// rangeFault is a number reading outside the range of its unit, or no finite number once
// scaled: read shows null for it (readView), and the gateway logs it (rangeWarnings).
type rangeFault struct {
	reading string
	value   float64
}

// wholeValue is the number of r, the reading of that name, times scale, rounded to the
// nearest whole number (half away from zero); a rangeFault if the result is outside min to
// max or no finite number; nil for a reading nobody knows; false if r has no number. A
// reading the catalog does not have is none: its Quality is empty.
func wholeValue(reading string, r platform.Reading, scale float64, minimum, maximum int64) (any, bool) {
	if r.Quality == platform.QualityUnknown {
		return nil, true
	}
	if r.Value.Kind != platform.KindNumber {
		return nil, false
	}
	n := math.Round(r.Value.Number * scale)
	if math.IsNaN(n) || math.IsInf(n, 0) || n < float64(minimum) || n > float64(maximum) {
		return rangeFault{reading: reading, value: r.Value.Number}, true
	}
	return int64(n), true
}

// temperature is the attribute name with the temperature reading in hundredths of a
// degree of its unit: name in degrees Celsius, name_f in degrees Fahrenheit, the names of
// the parameters of set_temperature. A temperature of another unit, or none (the
// household's unit is not known), is not shown.
func temperature(name, reading string) []agentAttribute {
	in := func(unit string) func(catalog.Device) (any, bool) {
		return func(dev catalog.Device) (any, bool) {
			r, ok := dev.Readings[reading]
			if !ok || r.Unit != unit {
				return nil, false
			}
			return wholeValue(reading, r, 100, -maxHundredths, maxHundredths)
		}
	}
	return []agentAttribute{{name, in(celsius)}, {name + "_f", in(fahrenheit)}}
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

// climateModes are the modes of set_mode as the vocabulary names them, each once in the
// order of the caps (heat_cool and auto are both auto), without modes the vocabulary does
// not have, which no request can ask for; none if the caps say nothing about them.
func climateModes(dev catalog.Device) (any, bool) {
	c, ok := dev.Caps["set_mode"]
	if !ok || c.Modes == nil {
		return nil, false
	}
	out := []any{}
	for _, m := range c.Modes {
		if mode := climateMode(m); mode != "" && !slices.Contains(out, any(mode)) {
			out = append(out, mode)
		}
	}
	return out, true
}

// climateMode is an HVAC mode of the platform as a mode of set_mode (heat_cool is auto);
// empty if the vocabulary has no such mode, which no request can ask for. The state of a
// climate device and its modes both come from it, so that they agree.
func climateMode(hvacMode string) string {
	mode := vocabularyMode(hvacMode)
	if !slices.Contains(vocabulary["climate"]["set_mode"].params["mode"].values, mode) {
		return ""
	}
	return mode
}

// stateUnit is the unit of the state, the unit of a sensor; none without one.
func stateUnit(dev catalog.Device) (any, bool) {
	unit := dev.Readings["state"].Unit
	return unit, unit != ""
}

// The words for a state nobody knows, as read shows them.
const (
	agentUnavailable = "unavailable"
	agentUnknown     = "unknown"
)

// agentState is the state as read shows it: "unavailable" while the platform cannot reach
// the device, "unknown" while nobody knows the state, else the state, for a climate device
// its mode as the vocabulary names it (heat_cool is auto), none for a mode the vocabulary
// does not have.
func agentState(dev catalog.Device, r platform.Reading) string {
	switch {
	case !dev.Available:
		return agentUnavailable
	case r.Quality == platform.QualityUnknown:
		return agentUnknown
	case dev.Category == "climate":
		return climateMode(r.Value.Text)
	}
	return r.Value.Text
}
