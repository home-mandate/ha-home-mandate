// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"slices"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Issue #89: what a device can do, from the caps its adapter reports (profile Home
// Assistant, "What an entity can do"); a device that reports nothing is asked as before.
// Which features of Home Assistant make which caps the adapter's tests prove.
func TestCanDo(t *testing.T) {
	params := func(name string, v any) map[string]any { return map[string]any{name: v} }
	setpointRange := map[string]any{"temperature_low": int64(1800), "temperature_high": int64(2200)}
	for _, tc := range []struct {
		name     string
		category string
		action   string
		params   map[string]any
		caps     map[string]platform.ActionCap
		want     bool
	}{
		{"lock open without it", "lock", "open", nil, can("lock", "read", "unlock"), false},
		{"lock open with it", "lock", "open", nil, can("lock", "open", "read", "unlock"), true},
		{"lock unlock", "lock", "unlock", nil, can("lock", "read", "unlock"), true},
		{"lock that reports nothing", "lock", "open", nil, nil, true},
		{"lock that can do nothing", "lock", "unlock", nil, can(), false},
		{"cover stop without it", "cover", "stop", nil, can("close", "open", "read", "set_position"), false},
		{"cover set_position with it", "cover", "set_position", params("position", int64(40)), can("read", "set_position"), true},
		{"gate close without it", "gate", "close", nil, can("open", "read"), false},
		{"climate temperature without any setpoint", "climate", "set_temperature", params("temperature", int64(2100)), can("read", "set_mode"), false},
		{"climate temperature with a single setpoint", "climate", "set_temperature", params("temperature", int64(2100)), can("read", "set_mode", "set_temperature:setpoint"), true},
		{"climate range without a range", "climate", "set_temperature", setpointRange, can("read", "set_temperature:setpoint"), false},
		{"climate range with it", "climate", "set_temperature", setpointRange, can("read", "set_temperature:setpoint_range"), true},
		{"climate single setpoint on a range-only thermostat", "climate", "set_temperature", params("temperature", int64(2100)), can("read", "set_temperature:setpoint_range"), false},
		{"climate setpoint of any form", "climate", "set_temperature", setpointRange, can("read", "set_temperature"), true},
		{"climate mode not offered", "climate", "set_mode", params("mode", "cool"), can("read", "set_mode:off,heat", "set_temperature"), false},
		{"climate mode offered", "climate", "set_mode", params("mode", "heat"), can("read", "set_mode:off,heat", "set_temperature"), true},
		{"climate without a list of modes", "climate", "set_mode", params("mode", "cool"), can("read", "set_mode", "set_temperature"), true},
		{"climate that reports nothing", "climate", "set_mode", params("mode", "cool"), nil, true},
		{"media volume without it", "media", "set_volume", params("volume", int64(30)), can("pause", "play", "read"), false},
		{"media play with it", "media", "play", nil, can("play", "read"), true},
		{"media turn_off without it", "media", "turn_off", nil, can("read", "turn_on"), false},
		{"alarm arm night without it", "alarm", "arm", params("mode", "night"), can("arm:home,away", "disarm", "read"), false},
		{"alarm arm away with it", "alarm", "arm", params("mode", "away"), can("arm:away", "disarm", "read"), true},
		{"alarm arm custom_bypass with it", "alarm", "arm", params("mode", "custom_bypass"), can("arm:custom_bypass", "disarm", "read"), true},
		{"alarm arm vacation without it", "alarm", "arm", params("mode", "vacation"), can("arm:home,away,night,custom_bypass", "disarm", "read"), false},
		{"alarm arm vacation with it", "alarm", "arm", params("mode", "vacation"), can("arm:vacation", "disarm", "read"), true},
		{"alarm disarm without a mode to arm", "alarm", "disarm", nil, can("disarm", "read"), true},
		{"light brightness on an on/off light", "light", "set", params("brightness", int64(50)), can("read", "set:onoff", "turn_off", "turn_on"), false},
		{"light brightness on a dimmable light", "light", "set", params("brightness", int64(50)), can("read", "set:brightness", "turn_off", "turn_on"), true},
		{"light colour temperature without color_temp", "light", "set", params("color_temp_kelvin", int64(3000)), can("read", "set:hs", "turn_off", "turn_on"), false},
		{"light colour temperature with it", "light", "set", params("color_temp_kelvin", int64(3000)), can("read", "set:color_temp,hs", "turn_off", "turn_on"), true},
		{"light without a list of color modes", "light", "set", params("brightness", int64(50)), can("read", "set", "turn_off", "turn_on"), true},
		{"light that reports nothing", "light", "set", params("brightness", int64(50)), nil, true},
		{"light turn_on on an on/off light", "light", "turn_on", nil, can("read", "set:onoff", "turn_off", "turn_on"), true},
		{"switch turn_on", "switch", "turn_on", nil, can("read", "turn_off", "turn_on"), true},
		{"switch that only turns off", "switch", "turn_on", nil, can("read", "turn_off"), false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := canDo(tc.category, tc.action, plannedCall{Category: tc.category, Action: tc.action, Params: tc.params}, tc.caps); got != tc.want {
				t.Errorf("canDo = %v, want %v", got, tc.want)
			}
		})
	}
}

// The actions a device can carry out, named to the agent and listed in its permissions:
// every vocabulary action except read whose needs the device reports as missing.
func TestActionsItCanDo(t *testing.T) {
	for _, tc := range []struct {
		name     string
		category string
		caps     map[string]platform.ActionCap
		want     []string
	}{
		{"lock without open", "lock", can("lock", "read", "unlock"), []string{"lock", "read", "unlock"}},
		{"lock reporting nothing", "lock", nil, []string{"lock", "open", "read", "unlock"}},
		{"on/off light", "light", can("read", "set:onoff", "turn_off", "turn_on"), []string{"read", "turn_off", "turn_on"}},
		{"dimmable light", "light", can("read", "set:brightness", "turn_off", "turn_on"), []string{"read", "set", "turn_off", "turn_on"}},
		{"climate without modes", "climate", can("read", "set_mode:", "set_temperature:setpoint"), []string{"read", "set_temperature"}},
		{"climate with a range setpoint only", "climate", can("read", "set_mode:", "set_temperature:setpoint_range"), []string{"read", "set_temperature"}},
		{"climate without any setpoint", "climate", can("read", "set_mode:"), []string{"read"}},
		{"climate with an empty list of setpoints", "climate", can("read", "set_mode:heat", "set_temperature:"), []string{"read", "set_mode"}},
		{"alarm with vacation only", "alarm", can("arm:vacation", "disarm", "read"), []string{"arm", "disarm", "read"}},
		{"alarm without any arm mode", "alarm", can("disarm", "read"), []string{"disarm", "read"}},
		{"alarm with an empty list of arm modes", "alarm", can("arm:", "disarm", "read"), []string{"disarm", "read"}},
		{"media player that only plays", "media", can("pause", "play", "read"), []string{"pause", "play", "read"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := actionsItCanDo(tc.category, tc.caps); !slices.Equal(got, tc.want) {
				t.Errorf("actionsItCanDo = %v, want %v", got, tc.want)
			}
		})
	}
}

// setCaps makes the device report from now on that it can do exactly these actions (can).
func (h *harness) setCaps(entityID string, actions ...string) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	dev := h.catalog.devices[entityID]
	dev.Caps = can(actions...)
	h.catalog.devices[entityID] = dev
}

// Spec #84: a thermostat that takes only a range is not asked for a single setpoint, and
// the other way round; the agent learns which form the device takes (of what its mandate
// does not deny: set_mode is not in the voice assistant's).
func TestSetpointFormTheThermostatCannotTake(t *testing.T) {
	for name, tc := range map[string]struct {
		setpoint string
		params   map[string]any
		want     string
	}{
		"single setpoint on a range-only thermostat": {"setpoint_range", map[string]any{"temperature": 2100},
			"not_supported: climate.living_room cannot set_temperature with temperature; it can: set_temperature with temperature_low and temperature_high"},
		"range on a single-setpoint thermostat": {"setpoint", map[string]any{"temperature_low": 1800, "temperature_high": 2200},
			"not_supported: climate.living_room cannot set_temperature with temperature_low and temperature_high; it can: set_temperature with temperature"},
	} {
		h, f := pendingHarness(t)
		h.setCaps("climate.living_room", "read", "set_mode", "set_temperature:"+tc.setpoint)
		_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature", "params": tc.params})
		if errText != tc.want {
			t.Errorf("%s = %q, want %q", name, errText, tc.want)
		}
		if len(f.requests()) != 0 {
			t.Errorf("%s: a human was asked", name)
		}
	}
}

// Issue #89: a lock without open is not opened on a confirmation; nobody is asked, the
// agent learns what the lock can do, and the entry is failed/not_supported without an
// approval. Once the lock reports open again, the human is asked as before.
func TestNobodyIsAskedForWhatTheDeviceCannotDo(t *testing.T) {
	h, f := pendingHarness(t)
	h.setCaps("lock.front_door", "lock", "read", "unlock")
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"})
	if errText != "not_supported: lock.front_door cannot open; it can: unlock" { // lock is not in its mandate
		t.Errorf("open a lock without open = %q", errText)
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
	h.setCaps("lock.front_door", "lock", "open", "read", "unlock")
	if out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"}); out["status"] != "pending" {
		t.Errorf("open a lock with open = %v %q", out, errText)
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
	h.setCaps("lock.back_door", "lock", "read", "unlock")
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
	h.setCaps("lock.front_door", "lock", "read", "unlock")
	h.setCaps("lock.back_door", "lock", "open", "read", "unlock")
	out, errText := h.call(h.session(), "list_my_permissions", map[string]any{})
	if errText != "" {
		t.Fatal(errText)
	}
	got := permissionsByDevice(out)
	if _, ok := got["lock.front_door"]["open"]; ok {
		t.Errorf("lock without open offers open: %v", got["lock.front_door"])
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
	h.setCaps("lock.front_door", "lock", "read", "unlock")
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "open"})
	if errText != "not_supported: lock.front_door cannot open; it can: lock" {
		t.Errorf("error = %q", errText)
	}
}
