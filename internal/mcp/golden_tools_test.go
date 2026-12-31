// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/recorded"
)

// goldenActions are the actions the golden house allows on every device; ask and deny
// rules come before nothing: the strictest matching rule decides.
var goldenActions = []any{"turn_on", "turn_off", "set", "set_temperature", "set_mode", "open", "close", "stop", "set_position",
	"lock", "arm", "play", "pause", "set_volume", "activate", "run", "snapshot"}

// goldenHouseMandate lets the agent read everything except one switch and do every
// action of the vocabulary, except that unlocking asks a human and disarming is denied.
func goldenHouseMandate(d map[string]any) {
	d["rules"] = []any{
		map[string]any{"id": "r-read-all", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		map[string]any{"id": "r-act", "resource": map[string]any{"any": true}, "actions": goldenActions, "decision": "allow", "allow_critical": true},
		map[string]any{"id": "r-locks", "resource": map[string]any{"category": "lock"}, "actions": []any{"unlock"}, "decision": "ask"},
		map[string]any{"id": "r-no-disarm", "resource": map[string]any{"category": "alarm"}, "actions": []any{"disarm"}, "decision": "deny"},
		map[string]any{"id": "r-no-secret", "resource": map[string]any{"entity_id": "switch.secret"}, "actions": []any{"*"}, "decision": "deny"},
	}
	d["limits"] = map[string]any{"max_actions_per_hour": 1000}
}

// goldenDevices is a representative house: one device of every category with the
// readings the Home Assistant adapter reports (TestTheGoldenHouseIsTheRecordedOne), a few more locks for approval requests, and a switch
// the agent may not read.
func goldenDevices() map[string]testDevice {
	devices := []testDevice{
		{EntityID: "light.kitchen", Category: "light", Areas: []string{"kitchen", "floor:ground"}, State: "on", Name: "Kitchen", Readings: readings{"brightness": 70.58823529411765, "color_mode": "brightness"}, Caps: can("read", "set:brightness", "turn_off", "turn_on")},
		{EntityID: "switch.pump", Category: "switch", Areas: []string{"garden"}, State: "off", Name: "Pump"},
		{EntityID: "switch.secret", Category: "switch", State: "on", Name: "Secret"},
		{EntityID: "climate.living_room", Category: "climate", State: "heat", Name: "Living room", Readings: readings{"action": "heating", "current_temperature": 20.5, "max_setpoint": 35, "min_setpoint": 7, "setpoint": 21}, Caps: can("read", "set_mode:off,heat", "set_temperature:setpoint")},
		{EntityID: "cover.blinds", Category: "cover", Areas: []string{"kitchen", "floor:ground"}, State: "open", Name: "Blinds", Readings: readings{"position": 60, "current_tilt_position": 20}, Caps: can("close", "open", "read", "set_position", "stop")},
		{EntityID: "cover.garage", Category: "gate", State: "closed", Name: "Garage door", Readings: readings{"class": "garage", "position": 0}, Caps: can("close", "open", "read")},
		{EntityID: "lock.front_door", Category: "lock", Areas: []string{"hallway", "floor:ground"}, State: "locked", Name: "Front door", Readings: readings{"changed_by": "Anna", "code_format": "^\\d{4}$"}, Caps: can("lock", "read", "unlock")},
		{EntityID: "lock.back_door", Category: "lock", Areas: []string{"garden"}, State: "locked"},
		{EntityID: "lock.garden_gate", Category: "lock", Areas: []string{"garden"}, State: "locked"},
		{EntityID: "lock.cellar", Category: "lock", State: "locked"},
		{EntityID: "alarm_control_panel.home", Category: "alarm", State: "disarmed", Readings: readings{"changed_by": "Anna", "code_arm_required": true, "code_format": "number"}, Caps: can("arm:home,away", "disarm", "read")},
		{EntityID: "camera.porch", Category: "camera", Areas: []string{"porch"}, State: "idle", Readings: readings{"access_token": "secret", "entity_picture": "/api/camera_proxy/camera.porch?token=secret", "frontend_stream_type": "hls"}},
		{EntityID: "media_player.tv", Category: "media", State: "playing", Name: "TV", Readings: readings{"muted": false, "volume": 40, "entity_picture": "/api/media_player_proxy/media_player.tv?token=abc", "media_title": "News"}, Caps: can("pause", "play", "read", "set_volume")},
		{EntityID: "sensor.temperature", Category: "sensor", State: "21.5", Name: "Temperature", StateUnit: "°C", Readings: readings{"class": "temperature", "state_class": "measurement"}},
		{EntityID: "scene.evening", Category: "scene", State: "unknown", Name: "Evening"},
		{EntityID: "script.goodnight", Category: "script", State: "off", Name: "Good night"},
		{EntityID: "number.wallbox", Category: "other", State: "16", Readings: readings{"max": 32, "min": 6}},
	}
	out := map[string]testDevice{}
	for _, d := range devices {
		out[d.EntityID] = d
	}
	return out
}

// goldenHouse is a harness on the golden house; edit changes the mandate after
// goldenHouseMandate.
func goldenHouse(t *testing.T, edit func(map[string]any)) *harness {
	t.Helper()
	h := newHarness(t, func(d map[string]any) {
		goldenHouseMandate(d)
		if edit != nil {
			edit(d)
		}
	})
	h.catalog.mu.Lock()
	h.catalog.devices = goldenDevices()
	h.catalog.mu.Unlock()
	return h
}

// goldenCall is the full answer of a tool call as the agent gets it (content, structured
// content, isError) or the protocol error, with the service calls it made.
func (h *harness) goldenCall(s *sdk.ClientSession, tool string, args map[string]any) any {
	h.t.Helper()
	before := len(h.ha.recorded())
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	out := map[string]any{}
	if err != nil {
		out["protocol_error"] = err.Error()
	} else {
		out["result"] = res
	}
	if calls := h.ha.recorded()[before:]; len(calls) > 0 {
		out["ha_calls"] = serviceCalls(h.t, calls)
	}
	return out
}

// serviceCalls are the service calls the Home Assistant adapter makes of commands, by its
// record (platform/fake/recorded): the golden files show what reaches the platform. A
// command the record does not have fails the test: record it with the adapter first.
func serviceCalls(t testing.TB, commands []platform.Command) []any {
	t.Helper()
	out := make([]any, 0, len(commands))
	for _, c := range commands {
		call, ok := recorded.ServiceCall(c)
		if !ok {
			t.Fatalf("no recorded service call of %s %s %v", c.Target.ID, c.Action, c.Params)
		}
		out = append(out, call)
	}
	return out
}

// goldenCase is one call of a golden file.
type goldenCase struct {
	name string
	tool string
	args map[string]any
}

// runGolden makes the calls in order on one session and returns their normalised answers.
func (h *harness) runGolden(t *testing.T, cases []goldenCase) map[string]any {
	t.Helper()
	s := h.session()
	got := map[string]any{}
	for _, c := range cases {
		if _, dup := got[c.name]; dup {
			t.Fatalf("case %q twice", c.name)
		}
		got[c.name] = h.goldenCall(s, c.tool, c.args)
	}
	return normaliseGolden(generic(t, got), h.goldenKnown()).(map[string]any)
}

func act(entityID, action string, params map[string]any) map[string]any {
	args := map[string]any{"entity_id": entityID, "action": action}
	if params != nil {
		args["params"] = params
	}
	return args
}

// The tools an agent sees, with descriptions and schemas, against
// testdata/golden/tools_list.json: models read them, so a change of a word matters.
func TestGoldenToolList(t *testing.T) {
	h := newHarness(t, nil)
	res, err := h.session().ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	checkGolden(t, "tools_list.json", map[string]any{"tools/list": res})
}

// What get_state answers for every category of the golden house, and for devices the
// agent may not read or that do not exist.
func TestGoldenGetStateAnswers(t *testing.T) {
	h := goldenHouse(t, nil)
	devices := goldenDevices()
	var cases []goldenCase
	for _, id := range slices.Sorted(maps.Keys(devices)) {
		cases = append(cases, goldenCase{devices[id].Category + "/" + id, "get_state", map[string]any{"entity_id": id}})
	}
	cases = append(cases,
		goldenCase{"refused/missing", "get_state", map[string]any{"entity_id": "light.nowhere"}},
		goldenCase{"refused/malformed", "get_state", map[string]any{"entity_id": "light.kitchen lamp"}},
		goldenCase{"refused/no_entity_id", "get_state", map[string]any{}},
		goldenCase{"refused/unknown_member", "get_state", map[string]any{"entity_id": "light.kitchen", "extra": true}},
	)
	checkGolden(t, "answers_get_state.json", h.runGolden(t, cases))
}

// What perform_action answers per category of the golden house: executions with the
// service call Home Assistant gets, and the typical refusals (an action the device cannot
// do, with what it can; invalid parameters; denied; not found; a confirmation nobody can give).
func TestGoldenPerformActionAnswers(t *testing.T) {
	h := goldenHouse(t, nil)
	cases := []goldenCase{
		{"light/turn_on", "perform_action", act("light.kitchen", "turn_on", nil)},
		{"light/turn_off", "perform_action", act("light.kitchen", "turn_off", nil)},
		{"light/set_brightness", "perform_action", act("light.kitchen", "set", map[string]any{"brightness": 40})},
		{"light/set_brightness_old_name", "perform_action", act("light.kitchen", "set", map[string]any{"brightness_pct": 40})},
		{"light/set_colour_temperature_unsupported", "perform_action", act("light.kitchen", "set", map[string]any{"color_temp_kelvin": 3000})},
		{"light/set_brightness_out_of_range", "perform_action", act("light.kitchen", "set", map[string]any{"brightness": 150})},
		{"light/set_without_params", "perform_action", act("light.kitchen", "set", nil)},
		{"light/unknown_parameter", "perform_action", act("light.kitchen", "set", map[string]any{"flash": "long"})},
		{"light/action_of_another_category", "perform_action", act("light.kitchen", "open", nil)},
		{"switch/turn_on", "perform_action", act("switch.pump", "turn_on", nil)},
		{"switch/turn_off", "perform_action", act("switch.pump", "turn_off", nil)},
		{"switch/unreadable", "perform_action", act("switch.secret", "turn_off", nil)},
		{"climate/set_temperature", "perform_action", act("climate.living_room", "set_temperature", map[string]any{"temperature": 2150})},
		{"climate/set_temperature_in_degrees", "perform_action", act("climate.living_room", "set_temperature", map[string]any{"temperature": 21.5})},
		{"climate/set_temperature_in_whole_degrees", "perform_action", act("climate.living_room", "set_temperature", map[string]any{"temperature": 21})},
		{"climate/set_temperature_below_the_thermostat", "perform_action", act("climate.living_room", "set_temperature", map[string]any{"temperature": 600})},
		{"climate/set_temperature_range_unsupported", "perform_action", act("climate.living_room", "set_temperature",
			map[string]any{"temperature_low": 1900, "temperature_high": 2300})},
		{"climate/set_temperature_out_of_range", "perform_action", act("climate.living_room", "set_temperature", map[string]any{"temperature": 50000})},
		{"climate/set_mode", "perform_action", act("climate.living_room", "set_mode", map[string]any{"mode": "heat"})},
		{"climate/set_mode_unsupported", "perform_action", act("climate.living_room", "set_mode", map[string]any{"mode": "cool"})},
		{"climate/set_mode_auto_unsupported", "perform_action", act("climate.living_room", "set_mode", map[string]any{"mode": "auto"})},
		{"climate/set_mode_unknown", "perform_action", act("climate.living_room", "set_mode", map[string]any{"mode": "sauna"})},
		{"climate/set_mode_old_name", "perform_action", act("climate.living_room", "set_mode", map[string]any{"hvac_mode": "heat"})},
		{"cover/open", "perform_action", act("cover.blinds", "open", nil)},
		{"cover/close", "perform_action", act("cover.blinds", "close", nil)},
		{"cover/stop", "perform_action", act("cover.blinds", "stop", nil)},
		{"cover/set_position", "perform_action", act("cover.blinds", "set_position", map[string]any{"position": 30})},
		{"cover/set_position_out_of_range", "perform_action", act("cover.blinds", "set_position", map[string]any{"position": 101})},
		{"gate/open", "perform_action", act("cover.garage", "open", nil)},
		{"gate/close", "perform_action", act("cover.garage", "close", nil)},
		{"gate/stop_not_in_the_vocabulary", "perform_action", act("cover.garage", "stop", nil)},
		{"lock/lock", "perform_action", act("lock.front_door", "lock", nil)},
		{"lock/unlock_nobody_can_confirm", "perform_action", act("lock.front_door", "unlock", nil)},
		{"lock/open_unsupported", "perform_action", act("lock.front_door", "open", nil)},
		{"alarm/arm_away", "perform_action", act("alarm_control_panel.home", "arm", map[string]any{"mode": "away"})},
		{"alarm/arm_night_unsupported", "perform_action", act("alarm_control_panel.home", "arm", map[string]any{"mode": "night"})},
		{"alarm/arm_without_mode", "perform_action", act("alarm_control_panel.home", "arm", nil)},
		{"alarm/disarm_denied", "perform_action", act("alarm_control_panel.home", "disarm", nil)},
		{"camera/snapshot", "perform_action", act("camera.porch", "snapshot", nil)},
		{"media/play", "perform_action", act("media_player.tv", "play", nil)},
		{"media/pause", "perform_action", act("media_player.tv", "pause", nil)},
		{"media/set_volume", "perform_action", act("media_player.tv", "set_volume", map[string]any{"volume": 33})},
		{"media/set_volume_out_of_range", "perform_action", act("media_player.tv", "set_volume", map[string]any{"volume": 200})},
		{"media/set_volume_as_a_level", "perform_action", act("media_player.tv", "set_volume", map[string]any{"volume": 0.33})},
		{"media/turn_off_unsupported", "perform_action", act("media_player.tv", "turn_off", nil)},
		{"sensor/turn_on", "perform_action", act("sensor.temperature", "turn_on", nil)},
		{"scene/activate", "perform_action", act("scene.evening", "activate", nil)},
		{"script/run", "perform_action", act("script.goodnight", "run", nil)},
		{"other/set", "perform_action", act("number.wallbox", "set", nil)},
		{"other/set_with_a_parameter", "perform_action", act("number.wallbox", "set", map[string]any{"value": 10})},
		{"refused/missing_device", "perform_action", act("light.nowhere", "turn_on", nil)},
		{"refused/read_is_get_state", "perform_action", act("light.kitchen", "read", nil)},
		{"refused/malformed_action", "perform_action", act("light.kitchen", "TurnOn", nil)},
		{"refused/params_not_an_object", "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "params": "x"}},
		{"refused/bad_idempotency_key", "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "idempotency_key": "short"}},
		{"refused/unknown_tool", "unlock_everything", nil},
	}
	checkGolden(t, "answers_perform_action.json", h.runGolden(t, cases))
}

// What list_devices and list_my_permissions answer on the golden house, with filters
// and pages.
func TestGoldenListAnswers(t *testing.T) {
	h := goldenHouse(t, nil)
	var cases []goldenCase
	for _, tool := range []string{"list_devices", "list_my_permissions"} {
		cases = append(cases,
			goldenCase{tool + "/all", tool, nil},
			goldenCase{tool + "/category_lock", tool, map[string]any{"category": "lock"}},
			goldenCase{tool + "/area_kitchen", tool, map[string]any{"area": "kitchen"}},
			goldenCase{tool + "/floor", tool, map[string]any{"area": "floor:ground"}},
			goldenCase{tool + "/search", tool, map[string]any{"search": "DOOR"}},
			goldenCase{tool + "/first_page", tool, map[string]any{"limit": 3}},
			goldenCase{tool + "/next_page", tool, map[string]any{"limit": 3, "cursor": "climate.living_room"}},
			goldenCase{tool + "/unknown_category", tool, map[string]any{"category": "spaceship"}},
			goldenCase{tool + "/bad_cursor", tool, map[string]any{"cursor": "Not An ID"}},
			goldenCase{tool + "/limit_too_large", tool, map[string]any{"limit": 501}},
		)
	}
	checkGolden(t, "answers_lists.json", h.runGolden(t, cases))
}

// What approval_status and approval_cancel answer on the golden house for a request that
// is pending, withdrawn, executed, denied and failed, and for unknown requests. The
// requests are held by the fake approver until the test answers them.
func TestGoldenApprovalAnswers(t *testing.T) {
	f := &fakeApprover{hold: true}
	h := goldenHouse(t, nil)
	f.journal, h.approver, h.approvalWait = h.journal, f, 100*time.Millisecond
	h.url = h.serve(h.log)
	s := h.session()
	got := map[string]any{}
	call := func(name, tool string, args map[string]any) map[string]any {
		t.Helper()
		answer := h.goldenCall(s, tool, args)
		got[name] = answer
		res, _ := answer.(map[string]any)["result"].(*sdk.CallToolResult)
		if res == nil {
			return nil
		}
		out, _ := res.StructuredContent.(map[string]any)
		return out
	}
	// settled polls approval_status until the request is no longer pending.
	settled := func(name, ref string) {
		t.Helper()
		waitFor(t, func() bool {
			out := call(name, "approval_status", map[string]any{"approval_id": ref})
			return out == nil || out["status"] != "pending"
		})
	}
	// ask asks to unlock entityID and returns the approval ID and the held request's ID.
	ask := func(name, entityID string) (string, string) {
		t.Helper()
		out := call(name, "perform_action", map[string]any{"entity_id": entityID, "action": "unlock", "reason": "The parcel service is at the door"})
		ref, _ := out["approval_id"].(string)
		ids := f.heldIDs()
		if ref == "" || len(ids) != 1 {
			t.Fatalf("%s: %v, held %v", name, out, ids)
		}
		return ref, ids[0]
	}

	withdrawn, _ := ask("pending/perform_action", "lock.front_door")
	call("pending/approval_status", "approval_status", map[string]any{"approval_id": withdrawn})
	call("withdrawn/approval_cancel", "approval_cancel", map[string]any{"approval_id": withdrawn})
	settled("withdrawn/approval_status", withdrawn)
	call("withdrawn/approval_cancel_again", "approval_cancel", map[string]any{"approval_id": withdrawn})
	call("withdrawn/perform_action_again_cooling_down", "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"})

	executed, id := ask("executed/perform_action", "lock.back_door")
	f.end(id, approvedNow(h))
	waitFor(t, func() bool { return len(h.ha.recorded()) == 1 })
	settled("executed/approval_status", executed)
	call("executed/approval_cancel", "approval_cancel", map[string]any{"approval_id": executed})
	got["executed/ha_calls"] = serviceCalls(t, h.ha.recorded())

	denied, id := ask("denied/perform_action", "lock.garden_gate")
	f.end(id, approval.Result{Outcome: approval.OutcomeRejected, By: approverID, Via: approval.ViaPush, At: h.now.Now()})
	settled("denied/approval_status", denied)
	call("denied/approval_cancel", "approval_cancel", map[string]any{"approval_id": denied})

	failed, id := ask("failed/perform_action", "lock.cellar")
	h.ha.set(func(f *fakeHA) { f.fails = refusedByPlatform })
	f.end(id, approvedNow(h))
	settled("failed/approval_status", failed)

	unknown := "apr_" + strings.Repeat("0", 32)
	call("unknown/approval_status", "approval_status", map[string]any{"approval_id": unknown})
	call("unknown/approval_cancel", "approval_cancel", map[string]any{"approval_id": unknown})
	call("malformed/approval_status", "approval_status", map[string]any{"approval_id": "x"})
	call("malformed/approval_cancel", "approval_cancel", map[string]any{})
	checkGolden(t, "answers_approval.json", normaliseGolden(generic(t, got), h.goldenKnown()).(map[string]any))
}

// What every tool answers while the emergency stop is on, while Home Assistant is away,
// after the mandate was revoked, and beyond the rate limit.
func TestGoldenRefusalAnswers(t *testing.T) {
	calls := []goldenCase{
		{"get_state", "get_state", map[string]any{"entity_id": "light.kitchen"}},
		{"perform_action", "perform_action", act("light.kitchen", "turn_on", nil)},
		{"list_devices", "list_devices", nil},
		{"list_my_permissions", "list_my_permissions", nil},
		{"approval_status", "approval_status", map[string]any{"approval_id": "apr_" + strings.Repeat("0", 32)}},
		{"approval_cancel", "approval_cancel", map[string]any{"approval_id": "apr_" + strings.Repeat("0", 32)}},
	}
	got := map[string]any{}
	for _, cond := range []struct {
		name  string
		edit  func(map[string]any)
		setup func(h *harness)
	}{
		{"emergency_stop", nil, stopNow},
		{"ha_unavailable", nil, func(h *harness) { h.ha.set(func(f *fakeHA) { f.connected = false }) }},
		{"mandate_revoked", nil, func(h *harness) {
			if err := h.mandates.Revoke(context.Background(), "m-voice-assistant", admin); err != nil {
				h.t.Fatal(err)
			}
		}},
		{"rate_limited", func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 1} }, func(h *harness) {
			if _, errText := h.call(h.session(), "list_devices", nil); errText != "" {
				h.t.Fatal(errText)
			}
		}},
	} {
		h := goldenHouse(t, cond.edit)
		cond.setup(h)
		for name, answer := range h.runGolden(t, calls) {
			got[fmt.Sprintf("%s/%s", cond.name, name)] = answer
		}
	}
	checkGolden(t, "answers_refusals.json", got)
}
