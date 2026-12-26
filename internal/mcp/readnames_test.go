// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"math"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The oracle of what read shows since #238 step 4b: the read of the oracle of step 2b
// (oldReadView, unchanged), translated value by value to the vocabulary's names and units
// as docs/agents.md "What read returns" lists them. differences compares the core with it;
// nothing else may change.

// oldToVocabulary are the attributes of oldReadView by the name read shows them under
// since step 4b, per category, with the conversion of the value: nil keeps it as it is.
var oldToVocabulary = map[string]map[string]struct {
	name    string
	convert func(v any) (any, bool)
}{
	"light": {"brightness": {"brightness", oldBrightness}, "color_mode": {"color_mode", nil},
		"color_temp_kelvin": {"color_temp_kelvin", oldWhole(asItIs, 0, maxKelvin)}, "supported_color_modes": {"color_modes", nil}},
	"climate": {"hvac_action": {"action", nil}, "current_temperature": {"current_temperature", oldHundredths},
		"temperature": {"temperature", oldHundredths}, "target_temp_low": {"temperature_low", oldHundredths},
		"target_temp_high": {"temperature_high", oldHundredths}, "min_temp": {"min_temperature", oldHundredths},
		"max_temp": {"max_temperature", oldHundredths}},
	"cover":  {"current_position": {"position", oldWhole(asItIs, 0, maxPercent)}},
	"gate":   {"current_position": {"position", oldWhole(asItIs, 0, maxPercent)}},
	"media":  {"volume_level": {"volume", oldWhole(fromLevel, 0, maxPercent)}, "is_volume_muted": {"muted", nil}},
	"sensor": {"unit_of_measurement": {"unit", nil}, "device_class": {"class", nil}},
}

// The conversions of Home Assistant's numbers to the vocabulary's units, in the order of
// operations of the adapter.
var (
	fromBrightness = func(n float64) float64 { return n * 100 / 255 }
	fromLevel      = func(n float64) float64 { return n * 100 }
	asItIs         = func(n float64) float64 { return n }
)

// oldWhole converts a number of Home Assistant to a whole number in min to max, as the
// adapter and read do it together: none if it is too large once converted (the adapter
// sends no reading), null outside min to max.
func oldWhole(convert func(float64) float64, minimum, maximum int64) func(any) (any, bool) {
	return func(v any) (any, bool) {
		if v == nil {
			return nil, true
		}
		n, ok := oldNumber(v)
		if !ok || math.IsInf(convert(n), 0) {
			return nil, false
		}
		n = math.Round(convert(n))
		if n < float64(minimum) || n > float64(maximum) {
			return nil, true
		}
		return int64(n), true
	}
}

// oldBrightness is oldWhole of a brightness, at least 1 for one above 0.
func oldBrightness(v any) (any, bool) {
	out, ok := oldWhole(fromBrightness, 0, maxPercent)(v)
	if n, _ := oldNumber(v); out == int64(0) && n > 0 {
		return int64(1), ok
	}
	return out, ok
}

// oldHundredths converts a temperature in degrees to hundredths of a degree; null beyond
// the range.
func oldHundredths(v any) (any, bool) {
	if v == nil {
		return nil, true
	}
	n, ok := oldNumber(v)
	if !ok {
		return nil, false
	}
	n = math.Round(n * 100)
	if math.Abs(n) > maxHundredths {
		return nil, true
	}
	return int64(n), true
}

// oldClimateMode is an HVAC mode as a mode of set_mode, heat_cool as auto; empty for one
// the vocabulary does not have.
func oldClimateMode(hvacMode string) string {
	mode := vocabularyMode(hvacMode)
	if !slices.Contains(vocabulary["climate"]["set_mode"].params["mode"].values, mode) {
		return ""
	}
	return mode
}

// oldReadInVocabulary is what read shows of dev since #238 step 4b, by the oracle: the
// state and the attributes of oldReadView under their new names and in their new units,
// in a household of unit (the temperatures of a °F household under the _f names, of an
// unknown one none). The modes of a thermostat are its HVAC modes as modes of the
// vocabulary, each once, and only those the vocabulary has; read shows them where the
// adapter makes caps of them, also where oldReadView left out the whole list for an entry
// that is no mode.
func oldReadInVocabulary(dev haDevice, unit string) (string, map[string]any) {
	state, attrs := oldReadView(dev)
	if dev.Category == "climate" && state != "unknown" && state != "unavailable" {
		state = oldClimateMode(state)
	}
	var out map[string]any
	put := func(name string, v any) {
		if out == nil {
			out = map[string]any{}
		}
		out[name] = v
	}
	for old, v := range attrs {
		to, ok := oldToVocabulary[dev.Category][old]
		if !ok {
			continue // hvac_modes, below
		}
		if to.convert != nil {
			converted, ok := to.convert(v)
			if !ok {
				continue
			}
			v = converted
		}
		name := to.name
		if dev.Category == "climate" && name != "action" {
			switch unit {
			case celsius:
			case fahrenheit:
				name += "_f"
			default:
				continue
			}
		}
		put(name, v)
	}
	if modes, ok := dev.Attributes["hvac_modes"].([]any); ok && dev.Category == "climate" {
		known := vocabulary["climate"]["set_mode"].params["mode"].values
		list := []any{}
		for _, m := range modes {
			s, _ := m.(string)
			if mode := vocabularyMode(s); slices.Contains(known, mode) && !slices.Contains(list, any(mode)) {
				list = append(list, mode)
			}
		}
		put("modes", list)
	}
	return state, out
}

// A thermostat's temperatures are in hundredths of a degree of the household's unit, by
// the names of set_temperature: the _f names in a °F household, none while the unit is
// unknown. Its mode and modes are the vocabulary's, heat_cool and auto once as auto.
func TestReadShowsTemperaturesInTheHouseholdsUnit(t *testing.T) {
	thermostat := haDevice{EntityID: "climate.hall", Category: "climate", State: "heat_cool", Attributes: map[string]any{
		"hvac_action": "idle", "current_temperature": 70.25, "temperature": nil, "target_temp_low": 68.0, "target_temp_high": 75.555,
		"min_temp": 45.0, "max_temp": 95.0, "hvac_modes": []any{"off", "heat_cool", "heat", "auto", "cool"}}}
	modes := []any{"off", "auto", "heat", "cool"}
	for _, tc := range []struct {
		unit string
		want map[string]any
	}{
		{celsius, map[string]any{"action": "idle", "modes": modes, "current_temperature": 7025, "temperature": nil, "temperature_low": 6800,
			"temperature_high": 7556, "min_temperature": 4500, "max_temperature": 9500}},
		{fahrenheit, map[string]any{"action": "idle", "modes": modes, "current_temperature_f": 7025, "temperature_f": nil, "temperature_low_f": 6800,
			"temperature_high_f": 7556, "min_temperature_f": 4500, "max_temperature_f": 9500}},
		{"", map[string]any{"action": "idle", "modes": modes}},
		{"K", map[string]any{"action": "idle", "modes": modes}},
	} {
		state, attrs := readView(deviceIn(thermostat, tc.unit))
		if state != "auto" || mustJSON(attrs) != mustJSON(tc.want) {
			t.Errorf("%q: read %q %s, want auto %s", tc.unit, state, mustJSON(attrs), mustJSON(tc.want))
		}
	}
}

// Whole numbers: rounded to the nearest, half away from zero; a value outside the range of
// its unit is null, as one nobody knows; a light that is on never has a brightness of 0.
func TestReadShowsWholeNumbersInRange(t *testing.T) {
	for _, tc := range []struct {
		dev  haDevice
		name string
		want any // nil: null; absent: left out
	}{
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 1.0}}, "brightness", int64(1)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 2.0}}, "brightness", int64(1)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 0.0}}, "brightness", int64(0)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 3.0}}, "brightness", int64(1)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 0.1}}, "brightness", int64(1)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 254.0}}, "brightness", int64(100)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 256.0}}, "brightness", int64(100)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 257.3}}, "brightness", nil},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": -1.0}}, "brightness", int64(0)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": -1.3}}, "brightness", nil},
		{haDevice{EntityID: "light.x", Category: "light", State: "off", Attributes: map[string]any{"brightness": nil}}, "brightness", nil},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"color_temp_kelvin": 2702.5}}, "color_temp_kelvin", int64(2703)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"color_temp_kelvin": 100_000.4}}, "color_temp_kelvin", int64(100_000)},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"color_temp_kelvin": 100_000.5}}, "color_temp_kelvin", nil},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"color_temp_kelvin": 200_000.0}}, "color_temp_kelvin", nil},
		{haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": 99.5}}, "position", int64(100)},
		{haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": 100.5}}, "position", nil},
		{haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": 150.0}}, "position", nil},
		{haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": -0.4}}, "position", int64(0)},
		{haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": -0.5}}, "position", nil},
		{haDevice{EntityID: "cover.x", Category: "gate", State: "open", Attributes: map[string]any{"current_position": 42.0}}, "position", int64(42)},
		{haDevice{EntityID: "media_player.x", Category: "media", State: "on", Attributes: map[string]any{"volume_level": 0.335}}, "volume", int64(34)},
		{haDevice{EntityID: "media_player.x", Category: "media", State: "on", Attributes: map[string]any{"volume_level": 1.01}}, "volume", nil},
		{haDevice{EntityID: "media_player.x", Category: "media", State: "on", Attributes: map[string]any{"volume_level": nil}}, "volume", nil},
		// Beyond what a float64 holds once in percent: the adapter sends no reading.
		{haDevice{EntityID: "media_player.x", Category: "media", State: "on", Attributes: map[string]any{"volume_level": 1e307}}, "volume", absent},
		{haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": 1e307}}, "brightness", absent},
		{haDevice{EntityID: "climate.x", Category: "climate", State: "heat", Attributes: map[string]any{"temperature": -21.555}}, "temperature", int64(-2156)},
		{haDevice{EntityID: "climate.x", Category: "climate", State: "heat", Attributes: map[string]any{"temperature": 10_000.0}}, "temperature", int64(1_000_000)},
		{haDevice{EntityID: "climate.x", Category: "climate", State: "heat", Attributes: map[string]any{"temperature": -10_000.01}}, "temperature", nil},
		{haDevice{EntityID: "climate.x", Category: "climate", State: "heat", Attributes: map[string]any{"temperature": 1e300}}, "temperature", nil},
	} {
		_, attrs := readView(deviceIn(tc.dev, celsius))
		got, ok := attrs[tc.name]
		switch {
		case tc.want == absent && ok:
			t.Errorf("%s %v: %s = %v, want it left out", tc.dev.EntityID, tc.dev.Attributes, tc.name, got)
		case tc.want != absent && (!ok || got != tc.want):
			t.Errorf("%s %v: %s = %v (%v), want %v", tc.dev.EntityID, tc.dev.Attributes, tc.name, got, ok, tc.want)
		}
	}
}

// absent marks an attribute read leaves out.
var absent = struct{ absent bool }{true}

// readNames are the attributes read may show per category, by docs/agents.md "What read
// returns", with the range of each whole number; a nil range: no number.
var readNames = map[string]map[string]*[2]int64{
	"light": {"brightness": {0, 100}, "color_mode": nil, "color_temp_kelvin": {0, maxKelvin}, "color_modes": nil},
	"climate": {"action": nil, "modes": nil,
		"current_temperature": {-maxHundredths, maxHundredths}, "current_temperature_f": {-maxHundredths, maxHundredths},
		"temperature": {-maxHundredths, maxHundredths}, "temperature_f": {-maxHundredths, maxHundredths},
		"temperature_low": {-maxHundredths, maxHundredths}, "temperature_low_f": {-maxHundredths, maxHundredths},
		"temperature_high": {-maxHundredths, maxHundredths}, "temperature_high_f": {-maxHundredths, maxHundredths},
		"min_temperature": {-maxHundredths, maxHundredths}, "min_temperature_f": {-maxHundredths, maxHundredths},
		"max_temperature": {-maxHundredths, maxHundredths}, "max_temperature_f": {-maxHundredths, maxHundredths}},
	"cover":  {"position": {0, 100}},
	"gate":   {"position": {0, 100}},
	"media":  {"volume": {0, 100}, "muted": nil},
	"sensor": {"unit": nil, "class": nil},
}

// fuzzReadings are the reading names a fuzzed device has: those of every category and some
// no category has.
var fuzzReadings = []string{"state", "class", "brightness", "color_mode", "color_temp_kelvin", "action", "current_temperature",
	"setpoint", "setpoint_low", "setpoint_high", "min_setpoint", "max_setpoint", "position", "volume", "muted",
	"entity_picture", "access_token", "volume_level", "hvac_modes"}

// FuzzReadView reads any device of any category: only the names of readNames leave, each
// whole number in its range, every other value a short scalar or a short list of them, and
// the state short and plain.
func FuzzReadView(f *testing.F) {
	f.Add(uint8(0), "on", true, uint8(0), 128.0, 21.5, 0.4, "°C", "heating", "off,heat_cool,auto,heat")
	f.Add(uint8(2), "heat_cool", true, uint8(1), -1e300, 1e300, 255.0, "°F", "https://x", "a,b")
	f.Add(uint8(9), "21.5", false, uint8(3), 100.5, -0.5, 99.5, "kWh", "door", "")
	f.Fuzz(func(t *testing.T, category uint8, state string, available bool, shift uint8, n1, n2, n3 float64, unit, text, modes string) {
		cat := equivalenceCategories[int(category)%len(equivalenceCategories)]
		dev := catalog.Device{EntityID: "fan.fuzz", Category: cat, Available: available, Readings: map[string]platform.Reading{},
			Caps: map[string]platform.ActionCap{"set": {Modes: strings.Split(modes, ",")}, "set_mode": {Modes: strings.Split(modes, ",")}}}
		numbers := []float64{n1, n2, n3}
		for i, name := range fuzzReadings {
			r := platform.Reading{Quality: platform.QualityReported, Unit: unit}
			switch (int(shift) + i) % 4 {
			case 0:
				r.Value = platform.Value{Kind: platform.KindNumber, Number: numbers[i%len(numbers)]}
			case 1:
				r.Value = platform.Value{Kind: platform.KindText, Text: text}
			case 2:
				r.Value = platform.Value{Kind: platform.KindBool, Bool: true}
			default:
				r.Quality = platform.QualityUnknown
			}
			if name == "state" {
				r.Value = platform.Value{Kind: platform.KindText, Text: state}
			}
			dev.Readings[name] = r
		}
		gotState, attrs := readView(dev)
		if utf8.RuneCountInString(gotState) > maxReadState || !plainText(gotState) {
			t.Fatalf("state %q", gotState)
		}
		for name, v := range attrs {
			bounds, listed := readNames[cat][name]
			if !listed {
				t.Fatalf("%s: %s leaves", cat, name)
			}
			if !plainValue(v) {
				t.Fatalf("%s: %s = %#v is no plain value", cat, name, v)
			}
			if bounds == nil || v == nil {
				if _, isNumber := v.(float64); isNumber || v != nil && bounds != nil {
					t.Fatalf("%s: %s = %#v", cat, name, v)
				}
				continue
			}
			if n, ok := v.(int64); !ok || n < bounds[0] || n > bounds[1] {
				t.Fatalf("%s: %s = %#v, want a whole number in %v", cat, name, v, *bounds)
			}
		}
	})
}
