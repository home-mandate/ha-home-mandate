// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"math"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Issue #89: what an entity can do, from Home Assistant's supported_features and
// attributes (profile Home Assistant, "What an entity can do"); an entity that reports
// nothing is asked as before.
func TestCanDo(t *testing.T) {
	light := func(modes ...any) map[string]any { return map[string]any{"supported_color_modes": modes} }
	for _, tc := range []struct {
		name     string
		category string
		action   string
		call     hass.ServiceCall
		attrs    map[string]any
		want     bool
	}{
		{"lock open without OPEN", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": float64(0)}, false},
		{"lock open with OPEN", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": float64(1)}, true},
		{"lock unlock needs nothing", "lock", "unlock", hass.ServiceCall{Service: "unlock"}, map[string]any{"supported_features": float64(0)}, true},
		{"lock without supported_features", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{}, true},
		{"lock with a features value that is no number", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": "1"}, true},
		{"negative features tell nothing", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": float64(-1)}, true},
		{"fractional features tell nothing", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": 0.5}, true},
		{"features as int", "lock", "open", hass.ServiceCall{Service: "open"}, map[string]any{"supported_features": 0}, false},
		{"cover stop without STOP", "cover", "stop", hass.ServiceCall{}, map[string]any{"supported_features": float64(1 | 2 | 4)}, false},
		{"cover set_position with SET_POSITION", "cover", "set_position", hass.ServiceCall{}, map[string]any{"supported_features": float64(4)}, true},
		{"gate close without CLOSE", "gate", "close", hass.ServiceCall{}, map[string]any{"supported_features": float64(1)}, false},
		{"climate temperature without TARGET_TEMPERATURE", "climate", "set_temperature", hass.ServiceCall{}, map[string]any{"supported_features": float64(128)}, false},
		{"climate temperature with it", "climate", "set_temperature", hass.ServiceCall{}, map[string]any{"supported_features": float64(1 | 128)}, true},
		{"climate range without TARGET_TEMPERATURE_RANGE", "climate", "set_temperature", hass.ServiceCall{Data: map[string]any{"target_temp_low": 18.0, "target_temp_high": 22.0}},
			map[string]any{"supported_features": float64(1)}, false},
		{"climate range with it", "climate", "set_temperature", hass.ServiceCall{Data: map[string]any{"target_temp_low": 18.0, "target_temp_high": 22.0}},
			map[string]any{"supported_features": float64(2)}, true},
		{"climate single setpoint on a range-only thermostat", "climate", "set_temperature", hass.ServiceCall{Data: map[string]any{"temperature": 21.0}},
			map[string]any{"supported_features": float64(2)}, false},
		{"climate mode not offered", "climate", "set_mode", hass.ServiceCall{Data: map[string]any{"hvac_mode": "cool"}}, map[string]any{"hvac_modes": []any{"off", "heat"}}, false},
		{"climate mode offered", "climate", "set_mode", hass.ServiceCall{Data: map[string]any{"hvac_mode": "heat"}}, map[string]any{"hvac_modes": []any{"off", "heat"}}, true},
		{"climate without hvac_modes", "climate", "set_mode", hass.ServiceCall{Data: map[string]any{"hvac_mode": "cool"}}, map[string]any{}, true},
		{"media volume without VOLUME_SET", "media", "set_volume", hass.ServiceCall{}, map[string]any{"supported_features": float64(1 | 16384)}, false},
		{"media play with PLAY", "media", "play", hass.ServiceCall{}, map[string]any{"supported_features": float64(16384)}, true},
		{"media turn_off without TURN_OFF", "media", "turn_off", hass.ServiceCall{}, map[string]any{"supported_features": float64(128)}, false},
		{"alarm arm night without ARM_NIGHT", "alarm", "arm", hass.ServiceCall{Service: "alarm_arm_night"}, map[string]any{"supported_features": float64(1 | 2)}, false},
		{"alarm arm away with ARM_AWAY", "alarm", "arm", hass.ServiceCall{Service: "alarm_arm_away"}, map[string]any{"supported_features": float64(2)}, true},
		{"alarm arm custom_bypass with ARM_CUSTOM_BYPASS", "alarm", "arm", hass.ServiceCall{Service: "alarm_arm_custom_bypass"}, map[string]any{"supported_features": float64(16)}, true},
		{"alarm arm vacation without ARM_VACATION", "alarm", "arm", hass.ServiceCall{Service: "alarm_arm_vacation"}, map[string]any{"supported_features": float64(1 | 2 | 4 | 16)}, false},
		{"alarm arm vacation with ARM_VACATION", "alarm", "arm", hass.ServiceCall{Service: "alarm_arm_vacation"}, map[string]any{"supported_features": float64(32)}, true},
		{"alarm disarm needs nothing", "alarm", "disarm", hass.ServiceCall{Service: "alarm_disarm"}, map[string]any{"supported_features": float64(0)}, true},
		{"light brightness on an on/off light", "light", "set", hass.ServiceCall{Data: map[string]any{"brightness_pct": 50}}, light("onoff"), false},
		{"light brightness on a dimmable light", "light", "set", hass.ServiceCall{Data: map[string]any{"brightness_pct": 50}}, light("brightness"), true},
		{"light colour temperature without color_temp", "light", "set", hass.ServiceCall{Data: map[string]any{"color_temp_kelvin": 3000}}, light("hs"), false},
		{"light colour temperature with it", "light", "set", hass.ServiceCall{Data: map[string]any{"color_temp_kelvin": 3000}}, light("color_temp", "hs"), true},
		{"light without supported_color_modes", "light", "set", hass.ServiceCall{Data: map[string]any{"brightness_pct": 50}}, map[string]any{}, true},
		{"light turn_on needs nothing", "light", "turn_on", hass.ServiceCall{}, light("onoff"), true},
		{"switch needs nothing", "switch", "turn_on", hass.ServiceCall{}, map[string]any{"supported_features": float64(0)}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			p, ok := planned(tc.category, tc.action, tc.call)
			if !ok {
				t.Fatalf("no request of the vocabulary for %+v", tc.call)
			}
			if got := canDo(tc.category, tc.action, p, capsFor(tc.category, tc.attrs)); got != tc.want {
				t.Errorf("canDo = %v, want %v", got, tc.want)
			}
		})
	}
}

// The actions an entity can carry out, named to the agent and listed in its permissions:
// every vocabulary action except read whose needs the entity reports as missing.
func TestActionsItCanDo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		category string
		attrs    map[string]any
		want     []string
	}{
		{"lock without OPEN", "lock", map[string]any{"supported_features": float64(0)}, []string{"lock", "read", "unlock"}},
		{"lock reporting nothing", "lock", map[string]any{}, []string{"lock", "open", "read", "unlock"}},
		{"on/off light", "light", map[string]any{"supported_color_modes": []any{"onoff"}}, []string{"read", "turn_off", "turn_on"}},
		{"dimmable light", "light", map[string]any{"supported_color_modes": []any{"brightness"}}, []string{"read", "set", "turn_off", "turn_on"}},
		{"climate without modes", "climate", map[string]any{"supported_features": float64(1), "hvac_modes": []any{}}, []string{"read", "set_temperature"}},
		{"climate with a range setpoint only", "climate", map[string]any{"supported_features": float64(2), "hvac_modes": []any{}}, []string{"read", "set_temperature"}},
		{"climate without any setpoint", "climate", map[string]any{"supported_features": float64(128), "hvac_modes": []any{}}, []string{"read"}},
		{"alarm with vacation only", "alarm", map[string]any{"supported_features": float64(32)}, []string{"arm", "disarm", "read"}},
		{"alarm without any arm mode", "alarm", map[string]any{"supported_features": float64(0)}, []string{"disarm", "read"}},
		{"media player that only plays", "media", map[string]any{"supported_features": float64(1 | 16384)}, []string{"pause", "play", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := actionsItCanDo(tc.category, capsFor(tc.category, tc.attrs)); !slices.Equal(got, tc.want) {
				t.Errorf("actionsItCanDo = %v, want %v", got, tc.want)
			}
		})
	}
}

func (h *harness) setAttrs(entityID string, attrs map[string]any) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	dev := h.catalog.devices[entityID]
	dev.Attributes = maps.Clone(attrs)
	h.catalog.devices[entityID] = dev
}

// Spec #84: a thermostat that takes only a range is not asked for a single setpoint, and
// the other way round; the agent learns which form the device takes (of what its mandate
// does not deny: set_mode is not in the voice assistant's).
func TestSetpointFormTheThermostatCannotTake(t *testing.T) {
	for name, tc := range map[string]struct {
		features float64
		params   map[string]any
		want     string
	}{
		"single setpoint on a range-only thermostat": {2, map[string]any{"temperature": 2100},
			"not_supported: climate.living_room cannot set_temperature with temperature; it can: set_temperature with temperature_low and temperature_high"},
		"range on a single-setpoint thermostat": {1, map[string]any{"temperature_low": 1800, "temperature_high": 2200},
			"not_supported: climate.living_room cannot set_temperature with temperature_low and temperature_high; it can: set_temperature with temperature"},
	} {
		h, f := pendingHarness(t)
		h.setAttrs("climate.living_room", map[string]any{"supported_features": tc.features})
		_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature", "params": tc.params})
		if errText != tc.want {
			t.Errorf("%s = %q, want %q", name, errText, tc.want)
		}
		if len(f.requests()) != 0 {
			t.Errorf("%s: a human was asked", name)
		}
	}
}

// Issue #89: a lock without OPEN is not opened on a confirmation; nobody is asked, the
// agent learns what the lock can do, and the entry is failed/not_supported without an
// approval. Once the lock reports OPEN again, the human is asked as before.
func TestNobodyIsAskedForWhatTheDeviceCannotDo(t *testing.T) {
	h, f := pendingHarness(t)
	h.setAttrs("lock.front_door", map[string]any{"supported_features": float64(0)})
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"})
	if errText != "not_supported: lock.front_door cannot open; it can: unlock" { // lock is not in its mandate
		t.Errorf("open a lock without OPEN = %q", errText)
	}
	if len(f.requests()) != 0 {
		t.Error("a human was asked")
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "not_supported" ||
		path(e, "approval") != nil || path(e, "evaluation", "decision") != "ask" {
		t.Errorf("audit entry = %v", e)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant was called: %+v", calls)
	}
	h.setAttrs("lock.front_door", map[string]any{"supported_features": float64(1)})
	if out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"}); out["status"] != "pending" {
		t.Errorf("open a lock with OPEN = %v %q", out, errText)
	}
	if len(f.requests()) != 1 {
		t.Errorf("asked %d times", len(f.requests()))
	}
}

// An agent that may not read the device gets the bare code, not what it can do.
func TestWhatTheDeviceCanDoOnlyForAgentsThatMayReadIt(t *testing.T) {
	f := &fakeApprover{hold: true}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{map[string]any{"id": "r-open", "resource": map[string]any{"category": "lock"}, "actions": []any{"open"}, "decision": "allow", "allow_critical": true}}
	})
	f.journal, h.approver, h.approvalWait = h.journal, f, 100*time.Millisecond
	h.url = h.serve(h.log)
	h.setAttrs("lock.back_door", map[string]any{"supported_features": float64(0)})
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.back_door", "action": "open"})
	if errText != "not_supported" {
		t.Errorf("an agent that may not read the lock learned its features: %q", errText)
	}
	// An allowed action too: not executed, nobody asked, failed/not_supported.
	if calls := h.ha.recorded(); len(calls) != 0 || len(f.requests()) != 0 {
		t.Errorf("calls %+v, requests %d", calls, len(f.requests()))
	}
	if e := h.lastEntry(); path(e, "result", "error") != "not_supported" || path(e, "approval") != nil || path(e, "evaluation", "decision") != "allow" {
		t.Errorf("audit entry = %v", e)
	}
}

// list_my_permissions offers only what the device can carry out (issue #89).
func TestPermissionsListOnlyWhatTheDeviceCanDo(t *testing.T) {
	h := newHarness(t, nil)
	h.setAttrs("lock.front_door", map[string]any{"supported_features": float64(0)})
	h.setAttrs("lock.back_door", map[string]any{"supported_features": float64(1)})
	out, errText := h.call(h.session(), "list_my_permissions", map[string]any{})
	if errText != "" {
		t.Fatal(errText)
	}
	got := permissionsByDevice(out)
	if _, ok := got["lock.front_door"]["open"]; ok {
		t.Errorf("lock without OPEN offers open: %v", got["lock.front_door"])
	}
	if got["lock.back_door"]["open"] != "ask" || got["lock.front_door"]["unlock"] != "ask" {
		t.Errorf("permissions = %v / %v", got["lock.front_door"], got["lock.back_door"])
	}
}

// What the agent is told it can do leaves out what its mandate denies.
func TestWhatTheDeviceCanDoLeavesOutWhatTheMandateDenies(t *testing.T) {
	f := &fakeApprover{hold: true}
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"category": "lock"}, "actions": []any{"read", "lock"}, "decision": "allow"},
			map[string]any{"id": "r-open", "resource": map[string]any{"category": "lock"}, "actions": []any{"open"}, "decision": "ask"},
		}
	})
	f.journal, h.approver, h.approvalWait = h.journal, f, 100*time.Millisecond
	h.url = h.serve(h.log)
	h.setAttrs("lock.front_door", map[string]any{"supported_features": float64(0)})
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"})
	if errText != "not_supported: lock.front_door cannot open; it can: lock" {
		t.Errorf("error = %q", errText)
	}
}

// The oracle of #238 step 2b: readView, the state check and what an entity can do as
// they were on main 7ecc359, before the states came through the platform contract,
// copied unchanged but for the names (old…) and the device (haDevice, the state of Home
// Assistant as the catalog held it). The equivalence tests below compare
// them with the core on the states the adapter sends. Do not change them to make a test
// pass: a difference is either a bug or one the PR names and accepts.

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
func oldReadView(dev haDevice) (string, map[string]any) {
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
func oldStateCheck(category, action string, call hass.ServiceCall, recorded string, now haDevice, exists bool) string {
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
func oldReached(category, action string, rule oldStateRule, call hass.ServiceCall, dev haDevice) bool {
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
func oldAttributeEquals(dev haDevice, attr string, requested any) bool {
	want, ok1 := oldNumber(requested)
	have, ok2 := oldNumber(dev.Attributes[attr])
	return ok1 && ok2 && math.Abs(want-have) < valueTolerance
}

// hasStateCheck tells whether the action has a state check (a row of targetStates).
func oldHasStateCheck(category, action string, call hass.ServiceCall) bool {
	rule, ok := oldTargetStates[category][action]
	return ok && oldApplies(rule, call)
}

// reachedNow tells whether the device is in the state the call leads to now; false for
// actions without a state check.
func oldReachedNow(category, action string, call hass.ServiceCall, dev haDevice) bool {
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
func oldCanDo(category, action string, call hass.ServiceCall, attrs map[string]any) bool {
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
		return oldCanDo(category, action, hass.ServiceCall{Data: map[string]any{"brightness_pct": 0}}, attrs) ||
			oldCanDo(category, action, hass.ServiceCall{Data: map[string]any{"color_temp_kelvin": 0}}, attrs)
	case category == "climate" && action == "set_mode":
		modes, known := oldStringList(attrs["hvac_modes"])
		return !known || len(modes) > 0
	case category == "climate" && action == "set_temperature":
		return oldHas(attrs, oldTargetTemperature) || oldHas(attrs, oldTargetTemperatureRange)
	case category == "alarm" && action == "arm":
		for mode := range oldArmBits {
			if oldCanDo(category, action, hass.ServiceCall{Service: "alarm_arm_" + mode}, attrs) {
				return true
			}
		}
		return false
	}
	return oldCanDo(category, action, hass.ServiceCall{}, attrs)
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
func oldApplies(rule oldStateRule, call hass.ServiceCall) bool {
	return rule.attr != "" || rule.param != "" || len(call.Data) == 0
}

// haDevice is a device as the catalog held it before #238 step 2b: the state and the
// attributes of Home Assistant.
type haDevice struct {
	EntityID   string
	Category   string
	Identity   string
	Areas      []string
	Critical   bool
	Formers    []string
	State      string
	Attributes map[string]any
	// Unit is the household's temperature unit; empty: testUnit.
	Unit string
}

// device is d as the catalog holds it since #238 step 2b: the adapter maps the state of
// Home Assistant (hass.StateOf, with the temperature unit of the tests), the platform
// checks it.
func (d haDevice) device() catalog.Device {
	name, _ := d.Attributes["friendly_name"].(string)
	unit := cmp.Or(d.Unit, testUnit)
	st := checkedStateIn(d.EntityID, d.Category, unit, hass.State{EntityID: d.EntityID, State: d.State, Attributes: d.Attributes})
	return catalog.Device{EntityID: d.EntityID, Name: name, Category: d.Category, Identity: d.Identity, Areas: slices.Clone(d.Areas), Critical: d.Critical,
		Formers: slices.Clone(d.Formers), Available: st.Available, Readings: st.Readings, Caps: st.Caps}
}

// checkedState is the state s of the entity of category as the adapter sends it, with
// the temperature unit of the tests, and as the catalog keeps it after platform's checks.
func checkedState(id, category string, s hass.State) platform.State {
	return checkedStateIn(id, category, testUnit, s)
}

// checkedStateIn is checkedState in a household of unit.
func checkedStateIn(id, category, unit string, s hass.State) platform.State {
	// The registry gives a cover the class its state names, as in a house whose states
	// nobody forged (#276).
	registryClass, _ := s.Attributes["device_class"].(string)
	sent := hass.StateOf(s, category, registryClass, unit)
	out, _, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{sent}},
		func(string) (string, bool) { return category, true }, coreVocabulary{})
	if err != nil || len(out.States) != 1 {
		return platform.State{ID: id}
	}
	return out.States[0]
}

// testUnit is the temperature unit of the household in the tests.
const testUnit = "°C"

// capsFor is what an entity of category with the attributes attrs can do, as the adapter
// sends it and the catalog keeps it.
func capsFor(category string, attrs map[string]any) map[string]platform.ActionCap {
	return checkedState("test.device", category, hass.State{EntityID: "test.device", State: "on", Attributes: attrs}).Caps
}

// The equivalence of #238 step 2b: for every category, action and form of a call, the
// core on the state the adapter sends (hass.StateOf, through platform.CheckStates) answers
// as the oracle above on the state of Home Assistant. differences lists where they part.
func differences(dev haDevice, values []float64) []string {
	now := dev.device()
	dev = withoutRefusedUnit(dev)
	var out []string
	oldState, oldAttrs := oldReadInVocabulary(dev, testUnit)
	newState, newAttrs := readView(now)
	if oldState != newState || mustJSON(oldAttrs) != mustJSON(newAttrs) {
		out = append(out, fmt.Sprintf("read: %q %s, want %q %s", newState, mustJSON(newAttrs), oldState, mustJSON(oldAttrs)))
	}
	if got, want := shownState(dev.Category, deviceState(now)), oldShownState(dev.Category, dev.State); got != want {
		out = append(out, fmt.Sprintf("shown state: %q, want %q", got, want))
	}
	if got, want := actionsItCanDo(dev.Category, now.Caps), oldActionsItCanDo(dev.Category, dev.Attributes); !slices.Equal(got, want) {
		out = append(out, fmt.Sprintf("actions: %v, want %v", got, want))
	}
	for _, action := range actionsOf(dev.Category) {
		if got, want := canDoSome(dev.Category, action, now.Caps), oldCanDoSome(dev.Category, action, dev.Attributes); got != want {
			out = append(out, fmt.Sprintf("%s: can do some = %v, want %v", action, got, want))
		}
		// The forms by the vocabulary's names (testUnit is °C).
		want := strings.ReplaceAll(oldSupportedForm(dev.Category, action, dev.Attributes), "target_temp_", "temperature_")
		if got := supportedForm(dev.Category, action, now.Caps, testUnit); got != want {
			out = append(out, fmt.Sprintf("%s: supported form = %q, want %q", action, got, want))
		}
		for _, call := range callForms(dev, action, values) {
			out = append(out, callDifferences(dev, now, action, call)...)
		}
	}
	return out
}

// callDifferences compares what the core decides about one call: whether the entity can
// carry it out, and the state check at the execution from each state recorded.
func callDifferences(dev haDevice, now catalog.Device, action string, call hass.ServiceCall) []string {
	var out []string
	p, ok := planned(dev.Category, action, call)
	if !ok {
		return nil // a value no request of the vocabulary has (a fraction of a step)
	}
	canDoAlike, reachedAlike := autoAlike(dev, call)
	if got, want := canDo(dev.Category, action, p, now.Caps), oldCanDo(dev.Category, action, call, dev.Attributes); got != want && canDoAlike {
		out = append(out, fmt.Sprintf("%s %v: can do = %v, want %v", action, call, got, want))
	}
	if got, want := hasStateCheck(dev.Category, action, p), oldHasStateCheck(dev.Category, action, call); got != want {
		out = append(out, fmt.Sprintf("%s %v: has a state check = %v, want %v", action, call, got, want))
	}
	if got, want := reachedNow(dev.Category, action, p, now), oldReachedNow(dev.Category, action, call, dev); got != want && reachedAlike {
		out = append(out, fmt.Sprintf("%s %v: reached now = %v, want %v", action, call, got, want))
	}
	for _, recorded := range recordedStates(dev) {
		if got, want := stateCheck(dev.Category, action, p, recorded, now, true), oldStateCheck(dev.Category, action, call, recorded, dev, true); got != want && reachedAlike {
			out = append(out, fmt.Sprintf("%s %v from %q: state check = %q, want %q", action, call, recorded, got, want))
		}
	}
	return out
}

// recordedStates are the states a request may have recorded: none, the one the device is
// in now and the known states of its category.
func recordedStates(dev haDevice) []string {
	return append([]string{"", oldShownState(dev.Category, dev.State)}, oldKnownStates[dev.Category]...)
}

// callForms are the calls of action the agent could make before #238 step 4
// (oldVocabulary), with the values of the attributes of dev and values as numbers.
func callForms(dev haDevice, action string, values []float64) []hass.ServiceCall {
	spec := oldVocabulary[dev.Category][action]
	if action == "read" || spec.service == "" {
		return []hass.ServiceCall{{}}
	}
	for _, v := range dev.Attributes {
		if n, ok := oldNumber(v); ok {
			values = append(values, n)
		}
	}
	values = append(values, 0, 21.5, 50, 100)
	var out []hass.ServiceCall
	with := func(data map[string]any) { out = append(out, hass.ServiceCall{Data: data}) }
	switch {
	case dev.Category == "alarm" && action == "arm":
		for _, m := range oldArmModes {
			out = append(out, hass.ServiceCall{Service: "alarm_arm_" + m})
		}
	case dev.Category == "climate" && action == "set_mode":
		for _, m := range spec.params["hvac_mode"].values {
			with(map[string]any{"hvac_mode": m})
		}
	case len(spec.params) == 0:
		with(nil)
	default:
		for _, v := range values {
			for _, data := range []map[string]any{
				{"brightness_pct": v}, {"color_temp_kelvin": v}, {"brightness_pct": v, "color_temp_kelvin": v},
				{"temperature": v}, {"target_temp_low": v, "target_temp_high": v}, {"target_temp_low": v, "target_temp_high": v + 1},
				{"target_temp_low": v - 1, "target_temp_high": v}, {"position": v}, {"volume_level": v},
			} {
				if keysIn(data, spec.params) {
					with(data)
				}
			}
		}
	}
	return out
}

// keysIn tells whether every key of data is a parameter of the action.
func keysIn(data map[string]any, params map[string]oldParam) bool {
	for k := range data {
		if _, ok := params[k]; !ok {
			return false
		}
	}
	return true
}

// Devices of every category as Home Assistant reports them, with their features, lists of
// modes and values; the edge cases of the oracle included.
var equivalenceDevices = []haDevice{
	{EntityID: "light.kitchen", Category: "light", State: "on", Attributes: map[string]any{"friendly_name": "Küche", "brightness": 128.0,
		"color_mode": "color_temp", "color_temp_kelvin": 3000.0, "supported_color_modes": []any{"color_temp", "hs"}}},
	{EntityID: "light.onoff", Category: "light", State: "off", Attributes: map[string]any{"supported_color_modes": []any{"onoff"}, "brightness": nil}},
	{EntityID: "light.dimmer", Category: "light", State: "on", Attributes: map[string]any{"supported_color_modes": []any{"brightness"}, "supported_features": 0.0}},
	{EntityID: "light.bare", Category: "light", State: "on", Attributes: map[string]any{}},
	{EntityID: "light.features", Category: "light", State: "on", Attributes: map[string]any{"supported_features": 44.0}},
	{EntityID: "light.empty", Category: "light", State: "on", Attributes: map[string]any{"supported_color_modes": []any{}}},
	{EntityID: "light.gone", Category: "light", State: "unavailable"},
	{EntityID: "light.unknown", Category: "light", State: "unknown", Attributes: map[string]any{"supported_color_modes": []any{"hs"}}},
	{EntityID: "switch.pump", Category: "switch", State: "on"},
	{EntityID: "switch.relay", Category: "switch", State: "off", Attributes: map[string]any{"assumed_state": true}},
	{EntityID: "climate.living", Category: "climate", State: "heat", Attributes: map[string]any{"hvac_action": "heating",
		"current_temperature": 20.5, "temperature": 21.5, "min_temp": 7.0, "max_temp": 35.0, "supported_features": 1.0,
		"hvac_modes": []any{"off", "heat"}}},
	{EntityID: "climate.range", Category: "climate", State: "heat_cool", Attributes: map[string]any{"target_temp_low": 18.0,
		"target_temp_high": 22.0, "supported_features": 2.0, "hvac_modes": []any{"off", "heat_cool", "auto"}}},
	{EntityID: "climate.both", Category: "climate", State: "auto", Attributes: map[string]any{"temperature": 20.0,
		"target_temp_low": 18.0, "target_temp_high": 22.0, "supported_features": 3.0, "hvac_modes": []any{"auto"}}},
	{EntityID: "climate.none", Category: "climate", State: "off", Attributes: map[string]any{"supported_features": 128.0, "hvac_modes": []any{}}},
	{EntityID: "climate.bare", Category: "climate", State: "cool", Attributes: map[string]any{"temperature": nil}},
	{EntityID: "climate.modes", Category: "climate", State: "dry", Attributes: map[string]any{"hvac_modes": []any{"dry", "fan_only"}}},
	{EntityID: "cover.garage", Category: "cover", State: "closed", Attributes: map[string]any{"current_position": 0.0, "supported_features": 15.0}},
	{EntityID: "cover.half", Category: "cover", State: "open", Attributes: map[string]any{"current_position": 50.0, "supported_features": 3.0}},
	{EntityID: "cover.full", Category: "cover", State: "open", Attributes: map[string]any{"current_position": 100.0}},
	{EntityID: "cover.moving", Category: "cover", State: "opening"},
	{EntityID: "cover.gate", Category: "gate", State: "closing", Attributes: map[string]any{"supported_features": 3.0}},
	{EntityID: "lock.front", Category: "lock", State: "locked", Attributes: map[string]any{"supported_features": 0.0}},
	{EntityID: "lock.back", Category: "lock", State: "jammed", Attributes: map[string]any{"supported_features": 1.0}},
	{EntityID: "lock.bare", Category: "lock", State: "unlocking"},
	{EntityID: "alarm_control_panel.home", Category: "alarm", State: "armed_night", Attributes: map[string]any{"supported_features": 63.0}},
	{EntityID: "alarm_control_panel.few", Category: "alarm", State: "disarmed", Attributes: map[string]any{"supported_features": 32.0}},
	{EntityID: "alarm_control_panel.none", Category: "alarm", State: "pending", Attributes: map[string]any{"supported_features": 0.0}},
	{EntityID: "alarm_control_panel.bare", Category: "alarm", State: "triggered"},
	{EntityID: "camera.door", Category: "camera", State: "idle", Attributes: map[string]any{"access_token": "secret", "entity_picture": "/api/x"}},
	{EntityID: "media_player.tv", Category: "media", State: "playing", Attributes: map[string]any{"volume_level": 0.5,
		"is_volume_muted": false, "supported_features": 21437.0}},
	{EntityID: "media_player.radio", Category: "media", State: "off", Attributes: map[string]any{"supported_features": float64(1 | 16384)}},
	{EntityID: "media_player.bare", Category: "media", State: "idle", Attributes: map[string]any{"volume_level": 1.0}},
	{EntityID: "sensor.outside", Category: "sensor", State: "12.5", Attributes: map[string]any{"unit_of_measurement": "°C", "device_class": "temperature"}},
	{EntityID: "sensor.door", Category: "sensor", State: "unavailable", Attributes: map[string]any{"unit_of_measurement": "%"}},
	{EntityID: "binary_sensor.window", Category: "sensor", State: "on", Attributes: map[string]any{"device_class": "window"}},
	{EntityID: "scene.evening", Category: "scene", State: "2026-10-10T12:00:00"},
	{EntityID: "script.morning", Category: "script", State: "off"},
	{EntityID: "number.wallbox", Category: "other", State: "16"},
	{EntityID: "input_boolean.guest", Category: "other", State: "on"},
	{EntityID: "device_tracker.phone", Category: "other", State: "home", Attributes: map[string]any{"latitude": 52.5}},
	{EntityID: "light.future", Category: "future", State: "on"},
	{EntityID: "lock.negative", Category: "lock", State: "locked", Attributes: map[string]any{"supported_features": -1.0}},
	{EntityID: "lock.fraction", Category: "lock", State: "locked", Attributes: map[string]any{"supported_features": 1.5}},
	{EntityID: "alarm_control_panel.huge", Category: "alarm", State: "disarmed", Attributes: map[string]any{"supported_features": 1e12}},
	{EntityID: "climate.unknown", Category: "climate", State: "unknown", Attributes: map[string]any{"temperature": 20.0, "hvac_modes": []any{"heat"}}},
	{EntityID: "cover.assumed", Category: "cover", State: "closed", Attributes: map[string]any{"assumed_state": true, "current_position": nil}},
}

// Every device of the table is decided alike by the oracle and the core.
func TestStateEquivalence(t *testing.T) {
	for _, dev := range equivalenceDevices {
		t.Run(dev.EntityID, func(t *testing.T) {
			for _, d := range differences(dev, nil) {
				t.Error(d)
			}
		})
	}
}

// The categories an entity can fall in, for the fuzz target.
var equivalenceCategories = []string{"light", "switch", "climate", "cover", "gate", "lock", "alarm", "camera", "media",
	"sensor", "scene", "script", "other"}

// FuzzStateEquivalence decides any state of Home Assistant by the oracle and by the core
// on the state the adapter sends, and wants the same answer.
func FuzzStateEquivalence(f *testing.F) {
	for _, dev := range equivalenceDevices {
		attrs, err := json.Marshal(dev.Attributes)
		if err != nil {
			f.Fatal(err)
		}
		domain, _, _ := strings.Cut(dev.EntityID, ".")
		f.Add(uint8(slices.Index(equivalenceCategories, dev.Category)), domain, dev.State, attrs, 21.5)
	}
	f.Fuzz(func(t *testing.T, category uint8, domain, state string, attrs []byte, value float64) {
		var attributes map[string]any
		if json.Unmarshal(attrs, &attributes) != nil || !validDomain(domain) {
			return
		}
		dev := haDevice{EntityID: domain + ".fuzz", Category: equivalenceCategories[int(category)%len(equivalenceCategories)],
			State: state, Attributes: attributes}
		diffs := differences(dev, []float64{value})
		if acceptedDifference(dev) != "" {
			return // the core decides, also where it parts from the oracle on purpose
		}
		for _, d := range diffs {
			t.Error(d)
		}
	})
}

// validDomain tells whether domain is one Home Assistant gives an entity: lower-case
// letters, digits and underscores.
func validDomain(domain string) bool {
	if domain == "" || len(domain) > 64 {
		return false
	}
	return strings.Trim(domain, "abcdefghijklmnopqrstuvwxyz0123456789_") == ""
}

// Attributes of Home Assistant the core gets, by their JSON type.
var (
	numberAttributes = []string{"brightness", "color_temp_kelvin", "current_temperature", "temperature", "target_temp_low",
		"target_temp_high", "min_temp", "max_temp", "current_position", "volume_level", "supported_features"}
	textAttributes = []string{"color_mode", "hvac_action", "device_class", "unit_of_measurement"}
	boolAttributes = []string{"is_volume_muted", "assumed_state"}
	listAttributes = []string{"supported_color_modes", "hvac_modes"}
)

// acceptedDifference names why the core may decide on the state of dev otherwise than the
// oracle; empty where it must decide alike. These are the differences #238 step 2b
// accepts: the platform contract has types and limits the attributes of Home Assistant
// had not, and Home Assistant never sends such states.
func acceptedDifference(dev haDevice) string {
	if !textFits(dev.State) {
		return "the state is no text a reading takes (platform.MaxTextBytes, printable)"
	}
	if unit, ok := dev.Attributes["unit_of_measurement"]; ok && (unit == nil || unit == "") {
		return "unit_of_measurement says no unit: the reading has none"
	}
	for _, k := range numberAttributes {
		if v, ok := dev.Attributes[k]; ok && v != nil {
			if _, isNumber := v.(float64); !isNumber {
				return k + " is no number: no reading"
			}
		}
	}
	for _, k := range textAttributes {
		if v, ok := dev.Attributes[k]; ok && v != nil {
			// A unit the contract refuses is dropped (withoutRefusedUnit), not accepted here.
			if text, isText := v.(string); !isText || k != "unit_of_measurement" && !textFits(text) {
				return k + " is no text a reading takes"
			}
		}
	}
	for _, k := range boolAttributes {
		if v, ok := dev.Attributes[k]; ok && v != nil {
			if _, isBool := v.(bool); !isBool {
				return k + " is no boolean: no reading"
			}
		}
	}
	for _, k := range listAttributes {
		if v, ok := dev.Attributes[k]; ok && !modesFit(v) {
			return k + " is no list of modes the caps take (platform.MaxModes, identifiers, each once)"
		}
	}
	return ""
}

// textFits tells whether s is text a reading takes.
func textFits(s string) bool {
	return len(s) <= platform.MaxTextBytes && utf8.ValidString(s) && !strings.ContainsFunc(s, func(r rune) bool {
		return unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp)
	})
}

// modesFit tells whether v is a list of modes the caps take as they are.
func modesFit(v any) bool {
	list, ok := v.([]any)
	if !ok || len(list) > platform.MaxModes {
		return false
	}
	seen := map[string]bool{}
	for _, m := range list {
		s, ok := m.(string)
		if !ok || seen[s] || s == "" || len(s) > platform.MaxTermLength || strings.ContainsFunc(s, func(r rune) bool { return r < 0x21 || r > 0x7e }) {
			return false
		}
		seen[s] = true
	}
	return true
}

// withoutRefusedUnit is dev as the oracle sees it, the one difference #238 step 2b makes on
// purpose in a unit: a unit_of_measurement the contract refuses (longer than
// platform.MaxUnitBytes, not printable) is dropped and the state stays, so the core
// answers as the oracle does on the state without that unit. Before, read showed such a
// unit if it had at most 32 characters and no address or key in it.
func withoutRefusedUnit(dev haDevice) haDevice {
	unit, ok := dev.Attributes["unit_of_measurement"].(string)
	if !ok || len(unit) <= platform.MaxUnitBytes && textFits(unit) {
		return dev
	}
	dev.Attributes = maps.Clone(dev.Attributes)
	delete(dev.Attributes, "unit_of_measurement")
	return dev
}

// A unit the contract refuses is dropped, and the state stays: the core answers as the
// oracle on the state without the unit, and differently from the oracle on the state with
// it only in the unit read shows.
func TestARefusedUnitIsDroppedAndTheStateStays(t *testing.T) {
	for _, unit := range []string{strings.Repeat("u", platform.MaxUnitBytes+1), "k\u0007W", "\u202ekW", "k\xffW",
		strings.Repeat("ä", platform.MaxUnitBytes/2+1)} {
		dev := haDevice{EntityID: "sensor.power", Category: "sensor", State: "12",
			Attributes: map[string]any{"unit_of_measurement": unit, "device_class": "power"}}
		for _, d := range differences(dev, nil) {
			t.Errorf("%q: %s", unit, d)
		}
		state, attrs := readView(dev.device())
		if _, shown := attrs["unit"]; state != "12" || shown || attrs["class"] != "power" {
			t.Errorf("%q: read %q %v; want the state and the class without the unit", unit, state, attrs)
		}
	}
}

// oldIsRange is isRange on the service call of the time before commands.
func oldIsRange(call hass.ServiceCall) bool {
	_, ok := call.Data["target_temp_low"]
	return ok
}

// planned is the call of the core for a service call of the time before commands: the
// same parameters by the vocabulary's names and in its steps (#238 step 4), and the mode
// of arming among them instead of in the service; false if a value is no whole step. It
// lets the frozen functions above judge the new ones.
func planned(category, action string, call hass.ServiceCall) (plannedCall, bool) {
	p := plannedCall{Category: category, Action: action, Unit: testUnit}
	if category == "alarm" && action == "arm" {
		p.Params = map[string]any{"mode": strings.TrimPrefix(call.Service, "alarm_arm_")}
		return p, true
	}
	if call.Data == nil {
		return p, true
	}
	p.Params = map[string]any{}
	for name, value := range call.Data {
		to, ok := vocabularyNames[name]
		if !ok {
			return plannedCall{}, false
		}
		if to.steps == 0 {
			mode, _ := value.(string)
			p.Params[to.name] = vocabularyMode(mode)
			continue
		}
		n, ok := exactSteps(value, to.steps)
		if !ok {
			return plannedCall{}, false
		}
		p.Params[to.name] = n
	}
	return p, true
}

// vocabularyNames are the names of the service data in a request of the vocabulary, in a
// household that uses degrees Celsius (testUnit), with the steps of one unit of the data;
// zero for the HVAC mode, which becomes a mode of the vocabulary.
var vocabularyNames = map[string]struct {
	name  string
	steps int64
}{
	"brightness_pct": {"brightness", 1}, "color_temp_kelvin": {"color_temp_kelvin", 1}, "temperature": {"temperature", 100},
	"target_temp_low": {"temperature_low", 100}, "target_temp_high": {"temperature_high", 100}, "position": {"position", 1},
	"volume_level": {"volume", 100}, "hvac_mode": {"mode", 0},
}

// autoAlike tells where the core must decide a set_mode call of Home Assistant's heat_cool
// or auto alike with the oracle: the vocabulary has one auto for both (S4-F2), so the core
// can do it where the entity offers either form, and has reached it in either state
// (TestAutoIsEitherForm pins that). Where the entity offers or is in the other form only,
// the two part on purpose; every other call is decided alike.
func autoAlike(dev haDevice, call hass.ServiceCall) (canDoAlike, reachedAlike bool) {
	mode, _ := call.Data["hvac_mode"].(string)
	other := map[string]string{"heat_cool": "auto", "auto": "heat_cool"}[mode]
	if dev.Category != "climate" || other == "" {
		return true, true
	}
	modes, _ := dev.Attributes["hvac_modes"].([]any)
	return !slices.Contains(modes, any(other)), dev.State != other
}

// deviceIn is d as the catalog holds it in a household of unit ("" while it is unknown).
func deviceIn(d haDevice, unit string) catalog.Device {
	sent := hass.StateOf(hass.State{EntityID: d.EntityID, State: d.State, Attributes: d.Attributes}, d.Category, "", unit)
	out, _, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{sent}},
		func(string) (string, bool) { return d.Category, true }, coreVocabulary{})
	if err != nil || len(out.States) != 1 {
		panic(fmt.Sprint("deviceIn: ", err))
	}
	st := out.States[0]
	return catalog.Device{EntityID: d.EntityID, Category: d.Category, Available: st.Available, Readings: st.Readings, Caps: st.Caps}
}

// The round trip: what an agent sets it reads back, for every brightness and volume of
// the vocabulary, through the adapter's command and the state Home Assistant then reports
// (a brightness_pct becomes a brightness of 0 to 255, rounded half to even as Python does,
// or half up; a volume_level is kept as sent).
func TestWhatAnAgentSetsItReadsBack(t *testing.T) {
	for p := int64(0); p <= 100; p++ {
		data := executed(t, "light", "light.x", "set", "brightness", p)
		pct, _ := data["brightness_pct"].(int)
		for _, round := range []func(float64) float64{math.RoundToEven, math.Round} {
			b := round(float64(pct) * 255 / 100)
			_, attrs := readView(deviceIn(haDevice{EntityID: "light.x", Category: "light", State: "on", Attributes: map[string]any{"brightness": b}}, celsius))
			if attrs["brightness"] != p {
				t.Errorf("brightness %d => %v => %v => read %v", p, data, b, attrs["brightness"])
			}
		}
		data = executed(t, "media", "media_player.x", "set_volume", "volume", p)
		_, attrs := readView(deviceIn(haDevice{EntityID: "media_player.x", Category: "media", State: "on", Attributes: map[string]any{"volume_level": data["volume_level"]}}, celsius))
		if attrs["volume"] != p {
			t.Errorf("volume %d => %v => read %v", p, data, attrs["volume"])
		}
	}
}

// The round trip of a position and of temperatures, in both units: set p, Home Assistant
// stores what the adapter sent (a position as it is, a temperature in degrees of the
// household's unit), the adapter makes a state of it, and read shows p. Temperatures over
// 7 to 35 degrees in steps of 0.05.
func TestWhatAnAgentSetsItReadsBackInEveryUnit(t *testing.T) {
	for p := int64(0); p <= 100; p++ {
		data := executed(t, "cover", "cover.x", "set_position", "position", p)
		_, attrs := readView(deviceIn(haDevice{EntityID: "cover.x", Category: "cover", State: "open", Attributes: map[string]any{"current_position": data["position"]}}, celsius))
		if attrs["position"] != p {
			t.Errorf("position %d => %v => read %v", p, data, attrs["position"])
		}
	}
	for _, unit := range []string{celsius, fahrenheit} {
		param := map[string]string{celsius: "temperature", fahrenheit: "temperature_f"}[unit]
		for p := int64(700); p <= 3500; p += 5 {
			data := executedIn(t, unit, "climate", "climate.x", "set_temperature", param, p)
			_, attrs := readView(deviceIn(haDevice{EntityID: "climate.x", Category: "climate", State: "heat", Attributes: map[string]any{"temperature": data["temperature"]}}, unit))
			if attrs[param] != p {
				t.Errorf("%s %d => %v => read %v", param, p, data, attrs)
			}
		}
	}
}

// executed is the service data the adapter sends for action on id with param set to p.
func executed(t *testing.T, category, id, action, param string, p int64) map[string]any {
	t.Helper()
	return executedIn(t, celsius, category, id, action, param, p)
}

// executedIn is executed in a household of unit.
func executedIn(t *testing.T, unit, category, id, action, param string, p int64) map[string]any {
	t.Helper()
	rec := &recordingCaller{}
	e := hass.NewExecutor(hass.ExecutorConfig{Calls: rec, Resources: oneEntity{id: id, category: category}, TemperatureUnit: func() string { return unit }})
	r := e.Execute(t.Context(), platform.Command{ID: "c1", Target: platform.Target{ID: id, Category: category}, Action: action,
		Params: map[string]platform.Value{param: {Kind: platform.KindNumber, Number: float64(p)}}, Deadline: time.Now().Add(time.Minute)})
	if r.Outcome != platform.OutcomeDone || len(rec.calls) != 1 {
		t.Fatalf("%s %s %d: %+v, %d calls", action, param, p, r, len(rec.calls))
	}
	return rec.calls[0].Data
}

// recordingCaller records the service calls of the adapter and does nothing.
type recordingCaller struct{ calls []hass.ServiceCall }

func (r *recordingCaller) CallService(_ context.Context, call hass.ServiceCall) error {
	r.calls = append(r.calls, call)
	return nil
}

func (r *recordingCaller) Connected() bool { return true }

// oneEntity is the directory of one entity without an identity or caps.
type oneEntity struct{ id, category string }

func (o oneEntity) Resource(id string) (string, string, bool) { return o.category, "", id == o.id }
func (o oneEntity) Modes(string, string) []string             { return nil }
