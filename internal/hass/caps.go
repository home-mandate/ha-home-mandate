// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"math"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// What an entity can do (issue #89, SPEC-v0 section 11.1 item 11), as Home Assistant
// reports it in the state: supported_features (a bit mask per domain) and the lists of
// modes (profile Home Assistant, "What an entity can do"). The caps carry it to the core
// (platform.State.Caps); the current state counts, since some integrations change their
// features while they run.

// capActions are the actions of each category the adapter knows the features of: those
// the gateway carries out in the category, read included.
var capActions = map[string][]string{
	"light":   {"read", "turn_on", "turn_off", "set"},
	"climate": {"read", "set_temperature", "set_mode"},
	"cover":   {"read", "open", "close", "stop", "set_position"},
	"gate":    {"read", "open", "close"},
	"lock":    {"read", "lock", "unlock", "open"},
	"alarm":   {"read", "arm", "disarm"},
	"media":   {"read", "turn_on", "turn_off", "play", "pause", "set_volume"},
}

// featureBits are the bits of supported_features an action needs, per category; the
// values of Home Assistant's LockEntityFeature, CoverEntityFeature and
// MediaPlayerEntityFeature.
var featureBits = map[string]map[string]uint64{
	"lock":  {"open": 1},
	"cover": {"open": 1, "close": 2, "set_position": 4, "stop": 8},
	"gate":  {"open": 1, "close": 2},
	"media": {"pause": 1, "set_volume": 4, "turn_on": 128, "turn_off": 256, "play": 16384},
}

// armModes are the modes of the alarm's arm with their bits of supported_features
// (AlarmControlPanelEntityFeature; 8 is TRIGGER), in the order of the vocabulary.
var armModes = []struct {
	mode string
	bit  uint64
}{{"home", 1}, {"away", 2}, {"night", 4}, {"vacation", 32}, {"custom_bypass", 16}}

// ClimateEntityFeature: a single target temperature, and a range of two; the modes of
// set_temperature they stand for.
var setpointModes = []struct {
	mode string
	bit  uint64
}{{"setpoint", 1}, {"setpoint_range", 2}}

// capsOf returns the caps of an entity of category with attrs: nil when it reports
// nothing they depend on (supported_features missing or no whole number in the range of
// uint32, and for a light no list supported_color_modes, for a climate device no list
// hvac_modes). Otherwise every action of capActions it can do, nil modes meaning any:
//   - light set: the modes are supported_color_modes;
//   - climate set_mode: the modes are hvac_modes; set_temperature: setpoint and
//     setpoint_range by their features;
//   - alarm arm: the arm modes by their features;
//   - every other action of featureBits only with its bit.
//
// A list of modes keeps the strings that are identifiers, each once, in their order; an
// empty list stays (no modes). supported_features that tell nothing leave the modes they
// decide nil.
func capsOf(category string, attrs map[string]any) map[string]platform.ActionCap {
	actions, ok := capActions[category]
	if !ok {
		return nil
	}
	features, known := supportedFeatures(attrs)
	colorModes, hasColorModes := modeList(attrs["supported_color_modes"])
	hvacModes, hasHvacModes := modeList(attrs["hvac_modes"])
	if !known && !(category == "light" && hasColorModes) && !(category == "climate" && hasHvacModes) {
		return nil
	}
	has := func(bit uint64) bool { return !known || features&bit != 0 }
	caps := make(map[string]platform.ActionCap, len(actions))
	for _, action := range actions {
		var c platform.ActionCap
		switch {
		case category == "light" && action == "set":
			c.Modes = colorModes
		case category == "climate" && action == "set_mode":
			c.Modes = hvacModes
		case category == "climate" && action == "set_temperature":
			c.Modes = modesBy(setpointModes, features, known)
		case category == "alarm" && action == "arm":
			c.Modes = modesBy(armModes, features, known)
		default:
			if bit, ok := featureBits[category][action]; ok && !has(bit) {
				continue
			}
		}
		if c.Modes != nil && len(c.Modes) == 0 && !keepsEmptyModes(category, action) {
			continue
		}
		caps[action] = c
	}
	return caps
}

// keepsEmptyModes tells whether action stays in the caps with no modes: the lists of
// Home Assistant (supported_color_modes, hvac_modes) are kept as they are, also empty;
// set_temperature and arm without a feature are actions the entity cannot do.
func keepsEmptyModes(category, action string) bool {
	return category == "light" && action == "set" || category == "climate" && action == "set_mode"
}

// modesBy returns the modes whose bit features has, in their order; nil if the features
// are not known.
func modesBy(modes []struct {
	mode string
	bit  uint64
}, features uint64, known bool) []string {
	if !known {
		return nil
	}
	out := []string{}
	for _, m := range modes {
		if features&m.bit != 0 {
			out = append(out, m.mode)
		}
	}
	return out
}

// supportedFeatures returns supported_features, and false when it is missing or no whole
// number from 0 to the largest uint32, which tells nothing.
func supportedFeatures(attrs map[string]any) (uint64, bool) {
	n, ok := number(attrs["supported_features"])
	if !ok || n < 0 || n > math.MaxUint32 || n != math.Trunc(n) {
		return 0, false
	}
	return uint64(n), true
}

// modeList reads a list of modes from an attribute: the strings that are identifiers,
// each once, in their order. known when it is a list, also an empty one (a climate
// entity without modes has none to set); the result is never nil then.
func modeList(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	seen := make(map[string]bool, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok && !seen[s] && identifier(s, platform.MaxTermLength) {
			seen[s] = true
			out = append(out, s)
		}
	}
	return out, true
}
