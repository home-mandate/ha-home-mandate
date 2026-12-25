// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"encoding/json"
	"math"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The states of Home Assistant as states of the platform contract (#238 step 2): the
// state and the attributes the core needs become readings with the neutral names of
// platform.ReadingKind, supported_features and the lists of modes become caps. Numbers are
// converted to the units of the vocabulary (#238 step 4b): a brightness from Home
// Assistant's 0 to 255 and a volume from its 0 to 1 to percent (toVocabulary), so that the
// core knows none of Home Assistant's scales. Temperatures stay degrees in the household's
// unit, the unit with the reading.

// Home Assistant's words for a state nobody knows.
const (
	stateUnavailable = "unavailable"
	stateUnknown     = "unknown"
)

// readOtherDomains are the domains of category other whose state the core gets; for every
// other domain (text, person, device_tracker, update, ...) the state stays with Home
// Assistant, and the core reads nothing of the entity.
var readOtherDomains = map[string]bool{
	"fan": true, "vacuum": true, "valve": true, "humidifier": true, "water_heater": true, "siren": true,
	"input_boolean": true, "input_number": true, "input_select": true, "number": true, "select": true,
}

// attributeReadings maps the attributes of a category to the names of its readings.
var attributeReadings = map[string][]struct{ attribute, reading string }{
	"light": {{"brightness", "brightness"}, {"color_mode", "color_mode"}, {"color_temp_kelvin", "color_temp_kelvin"}},
	"climate": {{"hvac_action", "action"}, {"current_temperature", "current_temperature"}, {"temperature", "setpoint"},
		{"target_temp_low", "setpoint_low"}, {"target_temp_high", "setpoint_high"}, {"min_temp", "min_setpoint"},
		{"max_temp", "max_setpoint"}},
	"cover": {{"current_position", "position"}},
	"gate":  {{"current_position", "position"}},
	"media": {{"volume_level", "volume"}, {"is_volume_muted", "muted"}},
}

// toVocabulary converts a number of Home Assistant to the unit of the vocabulary, per
// reading; a reading without an entry is in that unit already (a position in percent, a
// color temperature in kelvin). The result is not rounded: the core rounds what it shows
// and compares the value as it is.
var toVocabulary = map[string]func(float64) float64{
	"brightness": func(n float64) float64 { return n * 100 / 255 },
	"volume":     func(n float64) float64 { return n * 100 },
}

// temperatureReadings are the readings of a climate device in the household's temperature
// unit.
var temperatureReadings = map[string]bool{
	"current_temperature": true, "setpoint": true, "setpoint_low": true, "setpoint_high": true,
	"min_setpoint": true, "max_setpoint": true,
}

// StateOf returns the state of the entity in state s, of category, as the platform
// contract carries it; registryClass is its class in the entity registry
// (RegistryClass.Class), unit is Home Assistant's temperature unit, "" if not known. The
// state is the reading "state": Home Assistant's own word, for every category except
// other, where only the domains of readOtherDomains have it. unavailable makes the state
// not available, with a state reading nobody knows; unknown is such a reading of an
// available state; assumed_state marks the state as assumed. A sensor's
// unit_of_measurement is the unit of its state. The reading "class" of a cover (category
// cover or gate) is registryClass, none if that is "", as its category comes from it
// (#276); in every other category it is the attribute device_class. An attribute of the
// wrong JSON type gives no reading, a null one a reading nobody knows. Caps: capsOf.
func StateOf(s State, category, registryClass, unit string) platform.State {
	out := platform.State{ID: s.EntityID, Available: s.State != stateUnavailable, Readings: map[string]platform.Reading{}}
	if r, ok := stateReading(s, category); ok {
		out.Readings["state"] = r
	}
	if r, ok := classReading(s, category, registryClass); ok {
		out.Readings["class"] = r
	}
	for _, m := range attributeReadings[category] {
		r, ok := attributeReading(category, m.reading, s.Attributes, m.attribute)
		if !ok {
			continue
		}
		if temperatureReadings[m.reading] {
			r.Unit = unitOf(unit)
		}
		if convert := toVocabulary[m.reading]; convert != nil && r.Value.Kind == platform.KindNumber {
			// A number too large for a float64 once converted is none the device reports:
			// no reading, as for a number that is no finite one.
			if r.Value.Number = convert(r.Value.Number); math.IsInf(r.Value.Number, 0) {
				continue
			}
		}
		out.Readings[m.reading] = r
	}
	out.Caps = capsOf(category, s.Attributes)
	return out
}

// classReading returns the reading "class" of s, of category: for a cover its class in
// the registry, never the attribute device_class.
func classReading(s State, category, registryClass string) (platform.Reading, bool) {
	if category != "cover" && category != "gate" {
		return attributeReading(category, "class", s.Attributes, "device_class")
	}
	if registryClass == "" {
		return platform.Reading{}, false
	}
	return platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: registryClass}, Quality: platform.QualityReported}, true
}

// stateReading returns the reading "state" of s, and whether the core gets one for an
// entity of category.
func stateReading(s State, category string) (platform.Reading, bool) {
	if domain, _, _ := strings.Cut(s.EntityID, "."); category == "other" && !readOtherDomains[domain] {
		return platform.Reading{}, false
	}
	var r platform.Reading
	if category == "sensor" {
		r.Unit = unitOf(s.Attributes["unit_of_measurement"])
	}
	switch s.State {
	case stateUnavailable, stateUnknown:
		r.Quality = platform.QualityUnknown
		return r, true
	}
	r.Quality = platform.QualityReported
	if assumed, _ := s.Attributes["assumed_state"].(bool); assumed {
		r.Quality = platform.QualityAssumed
	}
	r.Value = platform.Value{Kind: platform.KindText, Text: s.State}
	return r, true
}

// unitOf returns unit_of_measurement as the unit of a reading: empty if it is no string,
// or one the contract refuses (longer than platform.MaxUnitBytes, invalid UTF-8, control
// or format characters, line or paragraph separators). The reading stays then, without a
// unit, as read showed the state and left such a unit out.
func unitOf(v any) string {
	unit, _ := v.(string)
	if len(unit) > platform.MaxUnitBytes || !utf8.ValidString(unit) ||
		strings.ContainsFunc(unit, func(r rune) bool { return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) }) {
		return ""
	}
	return unit
}

// attributeReading returns the attribute of attrs as the reading name of category, and
// false if attrs has no such attribute or it is of the wrong JSON type. null is a reading
// nobody knows.
func attributeReading(category, name string, attrs map[string]any, attribute string) (platform.Reading, bool) {
	v, present := attrs[attribute]
	kind, known := platform.ReadingKind(category, name)
	if !present || !known {
		return platform.Reading{}, false
	}
	if v == nil {
		return platform.Reading{Quality: platform.QualityUnknown}, true
	}
	value, ok := valueOf(kind, v)
	return platform.Reading{Value: value, Quality: platform.QualityReported}, ok
}

// valueOf returns v as a value of kind, and false if it is of another JSON type. Numbers
// are those of encoding/json and of Go.
func valueOf(kind platform.Kind, v any) (platform.Value, bool) {
	switch kind {
	case platform.KindNumber:
		n, ok := number(v)
		return platform.Value{Kind: kind, Number: n}, ok
	case platform.KindText:
		s, ok := v.(string)
		return platform.Value{Kind: kind, Text: s}, ok
	default:
		b, ok := v.(bool)
		return platform.Value{Kind: kind, Bool: b}, ok
	}
}

// number reads a finite number as JSON or Go delivers it.
func number(v any) (float64, bool) {
	var n float64
	switch x := v.(type) {
	case float64:
		n = x
	case int:
		n = float64(x)
	case int64:
		n = float64(x)
	case json.Number:
		f, err := x.Float64()
		if err != nil {
			return 0, false
		}
		n = f
	default:
		return 0, false
	}
	return n, !math.IsNaN(n) && !math.IsInf(n, 0)
}
