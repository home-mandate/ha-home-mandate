// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"math"
	"slices"
	"strings"
	"unicode/utf8"
)

// The oracle of #238 step 2b: readView, the state check and what an entity can do as
// they were on main 7ecc359, before the states came through the platform contract,
// copied unchanged but for the names (old…) and the device (oldDevice, the state of Home
// Assistant as the catalog held it). The equivalence tests (stateequivalence_test.go) compare
// them with the core on the same state as an adapter sends it. Do not change them to make a test
// pass: a difference is either a bug or one the PR names and accepts.

// oldDevice is a device as the catalog held it before #238 step 2b: the state and the
// attributes of Home Assistant.
type oldDevice struct {
	EntityID   string
	Category   string
	State      string
	Attributes map[string]any
}

// oldReadAttributes are the attributes read returns per category: exactly the list of the
// Home Assistant profile (SPEC-v0 section 11.8). Every other attribute stays with Home
// Assistant; entity_picture, access_token, code_format and changed_by in particular.
var oldReadAttributes = map[string][]string{
	"light":   {"brightness", "color_mode", "color_temp_kelvin", "supported_color_modes"},
	"switch":  nil,
	"climate": {"hvac_action", "current_temperature", "temperature", "target_temp_low", "target_temp_high", "hvac_modes", "min_temp", "max_temp"},
	"cover":   {"current_position"},
	"gate":    {"current_position"},
	"lock":    nil,
	"alarm":   nil,
	"camera":  nil,
	"media":   {"volume_level", "is_volume_muted"},
	"sensor":  {"unit_of_measurement", "device_class"},
	"scene":   nil,
	"script":  nil,
}

// readOtherDomains are the domains of category other whose state read returns; for every
// other domain (text, person, device_tracker, update, ...) it returns nothing.
var oldReadOtherDomains = map[string]bool{
	"fan": true, "vacuum": true, "valve": true, "humidifier": true, "water_heater": true, "siren": true,
	"input_boolean": true, "input_number": true, "input_select": true, "number": true, "select": true,
}

// readView is what read gives an agent of a device: the state and the attributes the
// profile lists for its category, nothing else. Beyond the profile, which leaves out only
// sensor states with "://" or more than 64 characters, it leaves out in every category a
// state or string that looks like an address, credentials or a key (see plainText), and
// keeps attribute values only as short scalars or short lists of them. An empty state means
// that read returns none. The device is not modified.
func oldReadView(dev oldDevice) (string, map[string]any) {
	keys, ok := oldReadAttributes[dev.Category]
	if dev.Category == "other" {
		domain, _, _ := strings.Cut(dev.EntityID, ".")
		ok = oldReadOtherDomains[domain]
	}
	if !ok {
		return "", nil
	}
	var attrs map[string]any
	for _, k := range keys {
		v, present := dev.Attributes[k]
		if !present || !plainValue(v) {
			continue
		}
		if attrs == nil {
			attrs = make(map[string]any, len(keys))
		}
		attrs[k] = v
	}
	return oldReadState(dev.State), attrs
}

// readState is the state as read returns it: empty if it is long or not plain text.
func oldReadState(state string) string {
	if utf8.RuneCountInString(state) > maxReadState || !plainText(state) {
		return ""
	}
	return state
}

// A stateRule says when an action has reached its target: by the state (targets) or by
// an attribute equal to the requested value (attr, param). Actions without a rule have
// no state check: they act on every call (script, scene, lock open, cover stop), or
// their value cannot be compared reliably (a light's brightness and colour temperature
// are converted and rounded by Home Assistant).
type oldStateRule struct {
	targets []string
	attr    string // attribute holding the value set
	param   string // parameter with the requested value
}

// targetStates is the table of ARCHITECTURE section 7, per category and action.
var oldTargetStates = map[string]map[string]oldStateRule{
	"light":   {"turn_on": {targets: []string{"on"}}, "turn_off": {targets: []string{"off"}}},
	"switch":  {"turn_on": {targets: []string{"on"}}, "turn_off": {targets: []string{"off"}}},
	"climate": {"set_mode": {param: "hvac_mode"}, "set_temperature": {attr: "temperature", param: "temperature"}},
	"cover": {"open": {targets: []string{"open", "opening"}}, "close": {targets: []string{"closed", "closing"}},
		"set_position": {attr: "current_position", param: "position"}},
	"gate":  {"open": {targets: []string{"open", "opening"}}, "close": {targets: []string{"closed", "closing"}}},
	"lock":  {"lock": {targets: []string{"locked", "locking"}}, "unlock": {targets: []string{"unlocked", "unlocking"}}},
	"alarm": {"arm": {}, "disarm": {targets: []string{"disarmed"}}},
	"media": {"turn_on": {targets: []string{"on", "idle", "playing", "paused", "buffering"}}, "turn_off": {targets: []string{"off"}},
		"play": {targets: []string{"playing"}}, "pause": {targets: []string{"paused"}},
		"set_volume": {attr: "volume_level", param: "volume_level"}},
}

// knownStates are the states of each category that are recorded and shown with a
// request; anything else (unknown, unavailable, a timestamp, text from an integration) is
// neither shown nor checked.
var oldKnownStates = map[string][]string{
	"light":   {"on", "off"},
	"switch":  {"on", "off"},
	"climate": {"off", "heat", "cool", "heat_cool", "auto", "dry", "fan_only"},
	"cover":   {"open", "opening", "closed", "closing", "stopped"},
	"gate":    {"open", "opening", "closed", "closing", "stopped"},
	"lock":    {"locked", "unlocked", "locking", "unlocking", "jammed", "open", "opening"},
	"alarm": {"disarmed", "armed_home", "armed_away", "armed_night", "armed_vacation", "armed_custom_bypass", "arming",
		"disarming", "pending", "triggered"},
	"media": {"off", "on", "idle", "standby", "playing", "paused", "buffering"},
}

// shownState is the state recorded and shown with a request for a device of category;
// empty when it is not one of the known states, and then the request has no state check.
func oldShownState(category, state string) string {
	if slices.Contains(oldKnownStates[category], state) {
		return state
	}
	return ""
}

// stateCheck compares the device now (exists: found in the directory) with the state
// recorded when the request was made; empty if the action may be executed.
func oldStateCheck(category, action string, call oldServiceCall, recorded string, now oldDevice, exists bool) string {
	rule, ok := oldTargetStates[category][action]
	if !ok || recorded == "" || !oldApplies(rule, call) {
		return ""
	}
	if !exists {
		return errStateChanged
	}
	if oldReached(category, action, rule, call, now) {
		if repeatable(category) {
			return ""
		}
		return errAlreadyInState
	}
	if now.State != recorded {
		return errStateChanged
	}
	return ""
}

// reached tells whether the device is in the state the action leads to.
func oldReached(category, action string, rule oldStateRule, call oldServiceCall, dev oldDevice) bool {
	switch {
	case category == "alarm" && action == "arm":
		return dev.State == "armed_"+strings.TrimPrefix(call.Service, "alarm_arm_")
	case category == "climate" && action == "set_temperature" && oldIsRange(call):
		// Both ends of the range are reached (attributes target_temp_low and target_temp_high).
		return oldAttributeEquals(dev, "target_temp_low", call.Data["target_temp_low"]) &&
			oldAttributeEquals(dev, "target_temp_high", call.Data["target_temp_high"])
	case rule.attr != "":
		want, ok1 := oldNumber(call.Data[rule.param])
		have, ok2 := oldNumber(dev.Attributes[rule.attr])
		return ok1 && ok2 && math.Abs(want-have) < valueTolerance
	case rule.param != "":
		want, _ := call.Data[rule.param].(string)
		return want != "" && dev.State == want
	case category == "cover" && action == "open":
		// A cover stopped half way is "open" too; open_cover would open it fully.
		if pos, ok := oldNumber(dev.Attributes["current_position"]); ok && pos < 100 {
			return dev.State == "opening"
		}
	}
	return slices.Contains(rule.targets, dev.State)
}

// attributeEquals tells whether the numeric attribute attr of dev is the requested value.
func oldAttributeEquals(dev oldDevice, attr string, requested any) bool {
	want, ok1 := oldNumber(requested)
	have, ok2 := oldNumber(dev.Attributes[attr])
	return ok1 && ok2 && math.Abs(want-have) < valueTolerance
}

// hasStateCheck tells whether the action has a state check (a row of targetStates).
func oldHasStateCheck(category, action string, call oldServiceCall) bool {
	rule, ok := oldTargetStates[category][action]
	return ok && oldApplies(rule, call)
}

// reachedNow tells whether the device is in the state the call leads to now; false for
// actions without a state check.
func oldReachedNow(category, action string, call oldServiceCall, dev oldDevice) bool {
	rule, ok := oldTargetStates[category][action]
	return ok && oldApplies(rule, call) && oldShownState(category, dev.State) != "" && oldReached(category, action, rule, call, dev)
}

// number reads a numeric value as JSON or Home Assistant delivers it.
func oldNumber(v any) (float64, bool) {
	switch n := v.(type) {
	case float64:
		return n, true
	case int:
		return float64(n), true
	case int64:
		return float64(n), true
	}
	return 0, false
}

// featureBits are the bits of supported_features an action needs, per category; the
// values of Home Assistant's LockEntityFeature, CoverEntityFeature, ClimateEntityFeature,
// MediaPlayerEntityFeature and AlarmControlPanelEntityFeature.
var oldFeatureBits = map[string]map[string]uint64{
	"lock":  {"open": 1},
	"cover": {"open": 1, "close": 2, "set_position": 4, "stop": 8},
	"gate":  {"open": 1, "close": 2},
	"media": {"pause": 1, "set_volume": 4, "turn_on": 128, "turn_off": 256, "play": 16384},
}

// armBits are the features of the alarm's arm modes, by the suffix of the service
// (AlarmControlPanelEntityFeature; 8 is TRIGGER).
var oldArmBits = map[string]uint64{"home": 1, "away": 2, "night": 4, "custom_bypass": 16, "vacation": 32}

// ClimateEntityFeature: a single target temperature, and a range of two.
const (
	oldTargetTemperature      uint64 = 1
	oldTargetTemperatureRange uint64 = 2
)

// brightnessModes are the color modes of a light that have a brightness.
var oldBrightnessModes = []string{"brightness", "color_temp", "hs", "xy", "rgb", "rgbw", "rgbww", "white"}

// canDo tells whether the entity with attrs can carry out the call of action; true when
// it reports nothing that says otherwise.
func oldCanDo(category, action string, call oldServiceCall, attrs map[string]any) bool {
	switch {
	case category == "light" && action == "set":
		modes, known := oldStringList(attrs["supported_color_modes"])
		if !known {
			return true
		}
		if _, ok := call.Data["color_temp_kelvin"]; ok && !slices.Contains(modes, "color_temp") {
			return false
		}
		if _, ok := call.Data["brightness_pct"]; ok && !slices.ContainsFunc(modes, func(m string) bool { return slices.Contains(oldBrightnessModes, m) }) {
			return false
		}
		return true
	case category == "climate" && action == "set_mode":
		modes, known := oldStringList(attrs["hvac_modes"])
		mode, _ := call.Data["hvac_mode"].(string)
		return !known || slices.Contains(modes, mode)
	case category == "alarm" && action == "arm":
		bit, ok := oldArmBits[strings.TrimPrefix(call.Service, "alarm_arm_")]
		return !ok || oldHas(attrs, bit)
	case category == "climate" && action == "set_temperature":
		// A range setpoint needs the range feature, a single one the other (spec #84).
		if oldIsRange(call) {
			return oldHas(attrs, oldTargetTemperatureRange)
		}
		return oldHas(attrs, oldTargetTemperature)
	}
	bit, ok := oldFeatureBits[category][action]
	return !ok || oldHas(attrs, bit)
}

// actionsItCanDo is the vocabulary of the category less the actions the entity cannot
// carry out with any parameters, in the vocabulary's order.
func oldActionsItCanDo(category string, attrs map[string]any) []string {
	return slices.DeleteFunc(actionsOf(category), func(action string) bool { return !oldCanDoSome(category, action, attrs) })
}

// canDoSome tells whether the entity can carry out action with some parameters.
func oldCanDoSome(category, action string, attrs map[string]any) bool {
	switch {
	case category == "light" && action == "set":
		return oldCanDo(category, action, oldServiceCall{Data: map[string]any{"brightness_pct": 0}}, attrs) ||
			oldCanDo(category, action, oldServiceCall{Data: map[string]any{"color_temp_kelvin": 0}}, attrs)
	case category == "climate" && action == "set_mode":
		modes, known := oldStringList(attrs["hvac_modes"])
		return !known || len(modes) > 0
	case category == "climate" && action == "set_temperature":
		return oldHas(attrs, oldTargetTemperature) || oldHas(attrs, oldTargetTemperatureRange)
	case category == "alarm" && action == "arm":
		for mode := range oldArmBits {
			if oldCanDo(category, action, oldServiceCall{Service: "alarm_arm_" + mode}, attrs) {
				return true
			}
		}
		return false
	}
	return oldCanDo(category, action, oldServiceCall{}, attrs)
}

// supportedForm names the action an entity can carry out: for set_temperature the one
// form of the setpoint the thermostat takes, or the bare action when it takes both.
func oldSupportedForm(category, action string, attrs map[string]any) string {
	if category != "climate" || action != "set_temperature" {
		return action
	}
	single, ranged := oldHas(attrs, oldTargetTemperature), oldHas(attrs, oldTargetTemperatureRange)
	switch {
	case single && !ranged:
		return singleSetpoint
	case ranged && !single:
		return rangeSetpoint
	}
	return action
}

// has tells whether supported_features has bit; true when it is missing or no whole
// number, which tells nothing.
func oldHas(attrs map[string]any, bit uint64) bool {
	n, ok := oldNumber(attrs["supported_features"])
	if !ok || n < 0 || n > math.MaxUint32 || n != math.Trunc(n) {
		return true
	}
	return uint64(n)&bit != 0
}

// stringList reads a list of strings from an attribute; known when it is a list, also an
// empty one (a climate entity without modes has none to set).
func oldStringList(v any) ([]string, bool) {
	list, ok := v.([]any)
	if !ok {
		return nil, false
	}
	out := make([]string, 0, len(list))
	for _, e := range list {
		if s, ok := e.(string); ok {
			out = append(out, s)
		}
	}
	return out, true
}

// applies tells whether a rule says anything about call: a rule by the state alone does
// not for a call with data, whose effect goes beyond the state (a light turned on at
// another brightness).
func oldApplies(rule oldStateRule, call oldServiceCall) bool {
	return rule.attr != "" || rule.param != "" || len(call.Data) == 0
}
