// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// oldAttributeOf are the attributes of Home Assistant the readings of a category stand for,
// with the size of one unit of the reading in the attribute's scale (0: not a scaled number).
var oldAttributeOf = map[string]map[string]struct {
	attribute string
	of, in    float64 // of units of the reading are in units of the attribute
}{
	"light": {"brightness": {"brightness", 100, 255}, "color_mode": {attribute: "color_mode"}, "color_temp_kelvin": {attribute: "color_temp_kelvin"}},
	"climate": {"action": {attribute: "hvac_action"}, "current_temperature": {attribute: "current_temperature"},
		"setpoint": {attribute: "temperature"}, "setpoint_low": {attribute: "target_temp_low"}, "setpoint_high": {attribute: "target_temp_high"},
		"min_setpoint": {attribute: "min_temp"}, "max_setpoint": {attribute: "max_temp"}},
	"cover":  {"position": {attribute: "current_position"}},
	"gate":   {"position": {attribute: "current_position"}},
	"media":  {"volume": {"volume_level", 100, 1}, "muted": {attribute: "is_volume_muted"}},
	"sensor": {"class": {attribute: "device_class"}},
}

// oldStateOf is the state of Home Assistant sent stands for, as the oracle takes it, and sent
// with the numbers exactly as an adapter makes them of it: a scale there and back may change
// the last bit of a number.
func oldStateOf(sent testDevice) (oldDevice, testDevice) {
	old := oldDevice{EntityID: sent.EntityID, Category: sent.Category, State: sent.State, Attributes: oldFeaturesOf(sent.Category, sent.Caps)}
	values := readings{}
	for name, v := range sent.Readings {
		values[name] = v
		to, ok := oldAttributeOf[sent.Category][name]
		if !ok {
			continue // a reading the core shows nobody
		}
		if n, isNumber := oldNumber(v); isNumber && to.of != 0 {
			attribute := n * to.in / to.of
			v, values[name] = attribute, attribute*to.of/to.in
		}
		old.Attributes[to.attribute] = v
	}
	sent.Readings = values
	if sent.StateUnit != "" {
		old.Attributes["unit_of_measurement"] = sent.StateUnit
	}
	return old, sent
}

// oldFeaturesOf are the attributes of Home Assistant that say what a device with caps can do:
// supported_features and the lists of modes, none for a device that reports nothing.
func oldFeaturesOf(category string, caps map[string]platform.ActionCap) map[string]any {
	attrs := map[string]any{}
	if caps == nil {
		return attrs
	}
	var features uint64
	for action, bit := range oldFeatureBits[category] {
		if _, ok := caps[action]; ok {
			features |= bit
		}
	}
	bits := func(action string, of map[string]uint64) {
		c, ok := caps[action]
		for mode, bit := range of {
			if ok && (c.Modes == nil || slices.Contains(c.Modes, mode)) {
				features |= bit
			}
		}
	}
	list := func(attribute, action string) {
		if c := caps[action]; c.Modes != nil {
			modes := make([]any, len(c.Modes))
			for i, m := range c.Modes {
				modes[i] = m
			}
			attrs[attribute] = modes
		}
	}
	switch category {
	case "light":
		list("supported_color_modes", "set")
	case "climate":
		list("hvac_modes", "set_mode")
		bits("set_temperature", map[string]uint64{modeSetpoint: oldTargetTemperature, modeSetpointRange: oldTargetTemperatureRange})
	case "alarm":
		bits("arm", oldArmBits)
	}
	attrs["supported_features"] = float64(features)
	return attrs
}

// reportedCaps are caps as a device of Home Assistant can have them, whose features say
// nothing about some actions (turning on a switch, disarming): these are always there, a
// category without features reports nothing, and set_temperature and arm have only the modes
// that are a feature, or are missing without one. TestCanDo has the caps beyond that.
func reportedCaps(category string, caps map[string]platform.ActionCap) map[string]platform.ActionCap {
	if caps == nil || oldFeatureBits[category] == nil && !slices.Contains([]string{"light", "climate", "alarm"}, category) {
		return nil
	}
	out := map[string]platform.ActionCap{}
	for _, action := range actionsOf(category) {
		c, ok := caps[action]
		_, needsFeature := oldFeatureBits[category][action]
		switch {
		case action == "set_temperature", action == "arm":
			c.Modes = slices.DeleteFunc(slices.Clone(c.Modes), func(m string) bool {
				return m != modeSetpoint && m != modeSetpointRange && oldArmBits[m] == 0
			})
			if !ok || c.Modes != nil && len(c.Modes) == 0 {
				continue
			}
		case needsFeature && !ok:
			continue
		}
		out[action] = c
	}
	return out
}
