// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"math"
	"slices"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The state that was shown (SPEC-v0 section 11.1 item 10, issue #27 layer 3). A request
// records the device's state when it is made and shows it to the approvers ("Garage
// door (closed): open"). After the confirmation the action is executed only if that
// state still holds: the state the action leads to already reached → not executed,
// failed already_in_state; any other change → not executed, failed state_changed. This
// keeps two confirmations, for example of two agents or of a request repeated after a
// client gave up, from acting twice on a device that toggles (a garage door on a pulse
// relay opens or closes on every open_cover).
//
// A light is the exception: Home Assistant can report one wrongly for a while (KNX shows
// "off" after a restart until the actuator answers), a person who asks for it to be off
// sees it on, and turning it off once more does no harm. Target already reached does not
// stop it; a switch stays strict, as a pulse relay can sit behind one.

// RECOMMENDED error codes of SPEC-v0 section 11.1 item 10.
const (
	errAlreadyInState = "already_in_state"
	errStateChanged   = "state_changed"
)

// A stateRule says when an action has reached its target: by the state (targets) or by
// a reading equal to the requested value (reading, param). Actions without a rule have
// no state check: they act on every call (script, scene, lock open, cover stop), or
// their value cannot be compared reliably (a light's brightness and colour temperature
// are converted and rounded by Home Assistant).
type stateRule struct {
	targets []string
	reading string // reading holding the value set
	// params are the parameters with the requested value: one of them, the form of the
	// household's unit (temperature or temperature_f).
	params []string
	// scale is how many steps of the vocabulary make one unit of the reading: the readings
	// are in the vocabulary's units (platform.ReadingKind) but for temperatures, which are
	// degrees, so 100 steps of 0.01 degree make one.
	scale float64
	// tolerance is how close the reading must be to the requested value, in the unit of the
	// reading.
	tolerance float64
}

// targetStates is the table of ARCHITECTURE section 7, per category and action.
var targetStates = map[string]map[string]stateRule{
	"light":  {"turn_on": {targets: []string{"on"}}, "turn_off": {targets: []string{"off"}}},
	"switch": {"turn_on": {targets: []string{"on"}}, "turn_off": {targets: []string{"off"}}},
	"climate": {"set_mode": {params: []string{"mode"}},
		"set_temperature": {reading: "setpoint", params: []string{"temperature", "temperature_f"}, scale: 100, tolerance: valueTolerance}},
	"cover": {"open": {targets: []string{"open", "opening"}}, "close": {targets: []string{"closed", "closing"}},
		"set_position": {reading: "position", params: []string{"position"}, scale: 1, tolerance: valueTolerance}},
	"gate": {"open": {targets: []string{"open", "opening"}}, "close": {targets: []string{"closed", "closing"}}},
	"lock": {"lock": {targets: []string{"locked", "locking"}}, "unlock": {targets: []string{"unlocked", "unlocking"}}},
	// Arming reaches the state its mode names (reached); the mode is its parameter, so the
	// rule applies with it (applies).
	"alarm": {"arm": {params: []string{"mode"}}, "disarm": {targets: []string{"disarmed"}}},
	"media": {"turn_on": {targets: []string{"on", "idle", "playing", "paused", "buffering"}}, "turn_off": {targets: []string{"off"}},
		"play": {targets: []string{"playing"}}, "pause": {targets: []string{"paused"}},
		"set_volume": {reading: "volume", params: []string{"volume"}, scale: 1, tolerance: volumeTolerance}},
}

// Agent-facing code of a refusal by the state check, or of a busy device, for an agent
// that may not read the device: it learns nothing about the state, or that another command
// is under way on it; the audit entry has the precise code.
const errNotExecuted = "not_executed"

// agentCode is the code of a state refusal, or of device_busy, as the agent gets it.
func agentCode(code string, canRead bool) string {
	if !canRead && (code == errAlreadyInState || code == errStateChanged || code == errDeviceBusy) {
		return errNotExecuted
	}
	return code
}

// valueTolerance is how close a number reading must be to the requested value, in the
// reading's unit. A volume, in percent since #238 step 4b, has a hundred times that: the
// tolerance it had as a level from 0 to 1, so that the check decides as before.
const (
	valueTolerance  = 1e-6
	volumeTolerance = 100 * valueTolerance
)

// knownStates are the states of each category that are recorded and shown with a
// request; anything else (unknown, unavailable, a timestamp, text from an integration) is
// neither shown nor checked.
var knownStates = map[string][]string{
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
func shownState(category, state string) string {
	if slices.Contains(knownStates[category], state) {
		return state
	}
	return ""
}

// stateCheck compares the device now (exists: found in the directory) with the state
// recorded when the request was made; empty if the action may be executed.
func stateCheck(category, action string, call plannedCall, recorded string, now catalog.Device, exists bool) string {
	rule, ok := targetStates[category][action]
	if !ok || recorded == "" || !applies(rule, call) {
		return ""
	}
	if !exists {
		return errStateChanged
	}
	if reached(category, action, rule, call, now) {
		if repeatable(category) {
			return ""
		}
		return errAlreadyInState
	}
	if deviceState(now) != recorded {
		return errStateChanged
	}
	return ""
}

// repeatable tells whether an action of category is sent even if the device is reported
// in its target state already.
func repeatable(category string) bool {
	return category == "light"
}

// reached tells whether the device is in the state the action leads to. Only readings
// with a value count, reported or assumed: a state nobody knows never reached anything.
func reached(category, action string, rule stateRule, call plannedCall, dev catalog.Device) bool {
	state := deviceState(dev)
	switch {
	case category == "alarm" && action == "arm":
		mode, _ := call.Params["mode"].(string)
		return mode != "" && state == "armed_"+mode
	case category == "climate" && action == "set_temperature" && isRange(call):
		// Both ends of the range are reached (readings setpoint_low and setpoint_high).
		return readingEquals(dev, "setpoint_low", category, action, call, rule, "temperature_low", "temperature_low_f") &&
			readingEquals(dev, "setpoint_high", category, action, call, rule, "temperature_high", "temperature_high_f")
	case rule.reading != "":
		return readingEquals(dev, rule.reading, category, action, call, rule, rule.params...)
	case category == "climate" && action == "set_mode":
		// The device's HVAC mode as a mode of the vocabulary: heat_cool and auto are both
		// auto (Home Assistant profile).
		want, _ := call.Params["mode"].(string)
		return want != "" && vocabularyMode(state) == want
	case category == "cover" && action == "open":
		// A cover stopped half way is "open" too; open_cover would open it fully.
		if pos, ok := numberOf(dev, "position"); ok && pos < 100 {
			return state == "opening"
		}
	}
	return slices.Contains(rule.targets, state)
}

// requested is the value of the first of names that call has; nil for none.
func requested(call plannedCall, names ...string) any {
	v, _ := requestedParam(call, names...)
	return v
}

// requestedParam is the value of the first of names that call has, and that name; nil and
// empty for none.
func requestedParam(call plannedCall, names ...string) (any, string) {
	for _, name := range names {
		if v, ok := call.Params[name]; ok {
			return v, name
		}
	}
	return nil, ""
}

// readingEquals tells whether the number reading of dev is the value call, of action on a
// device of category, requests by the first of params it has, an integer of steps of which rule.scale make one unit of the
// reading, within rule.tolerance. A parameter with a unit (a temperature in degrees
// Celsius or Fahrenheit) is compared only with a reading in that unit: a reading in
// another unit or none, for example one from before the household changed its unit,
// has not reached it.
func readingEquals(dev catalog.Device, reading, category, action string, call plannedCall, rule stateRule, params ...string) bool {
	value, param := requestedParam(call, params...)
	steps, ok1 := value.(int64)
	have, ok2 := numberOf(dev, reading)
	unit := coreParams[category][action][param].unit
	return ok1 && ok2 && dev.Readings[reading].Unit == unit && math.Abs(float64(steps)/rule.scale-have) < rule.tolerance
}

// deviceState is the state of dev, Home Assistant's word for it (the reading "state"); empty
// while the device is not available or nobody knows its state.
func deviceState(dev catalog.Device) string {
	r := dev.Readings["state"]
	if !dev.Available || r.Value.Kind != platform.KindText || r.Quality == platform.QualityUnknown {
		return ""
	}
	return r.Value.Text
}

// numberOf is the number reading of dev, and false without a value.
func numberOf(dev catalog.Device, reading string) (float64, bool) {
	r := dev.Readings[reading]
	return r.Value.Number, r.Value.Kind == platform.KindNumber && r.Quality != platform.QualityUnknown
}

// hasStateCheck tells whether the action has a state check (a row of targetStates).
func hasStateCheck(category, action string, call plannedCall) bool {
	rule, ok := targetStates[category][action]
	return ok && applies(rule, call)
}

// reachedNow tells whether the device is in the state the call leads to now; false for
// actions without a state check.
func reachedNow(category, action string, call plannedCall, dev catalog.Device) bool {
	rule, ok := targetStates[category][action]
	return ok && applies(rule, call) && shownState(category, deviceState(dev)) != "" && reached(category, action, rule, call, dev)
}

// applies tells whether a rule says anything about call: a rule by the state alone does
// not for a call with parameters, whose effect goes beyond the state (a light turned on at
// another brightness).
func applies(rule stateRule, call plannedCall) bool {
	return rule.reading != "" || len(rule.params) > 0 || len(call.Params) == 0
}
