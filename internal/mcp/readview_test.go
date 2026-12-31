// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"fmt"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// put adds or replaces a device of the fake directory.
func (f *fakeCatalog) put(d testDevice) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.devices[d.EntityID] = d
}

// readView returns only the state values the Home Assistant profile lists for a category
// (SPEC-v0 section 11.8, profiles/home-assistant.md "What read returns"), with readings an
// adapter could send beyond it (a leak).
func TestReadViewReturnsOnlyTheProfileValues(t *testing.T) {
	exact := strings.Repeat("ab ", maxReadState/3) + strings.Repeat("a", maxReadState%3)
	long := exact + "a"
	tests := []struct {
		name      string
		dev       testDevice
		wantState string
		wantAttrs map[string]any
	}{
		{"light", testDevice{EntityID: "light.kitchen", Category: "light", State: "on", Name: "Kitchen", Readings: readings{"brightness": 70.58823529411765, "color_mode": "color_temp", "color_temp_kelvin": 2700, "entity_picture": "/api/image/x?token=abc"}, Caps: can("read", "set:color_temp,hs", "turn_off", "turn_on")}, "on", map[string]any{"brightness": 71, "color_mode": "color_temp", "color_temp_kelvin": 2700, "color_modes": []any{"color_temp", "hs"}}},
		{"switch", testDevice{EntityID: "switch.pump", Category: "switch", State: "off", Name: "Pump", Readings: readings{"current_power_w": 3}}, "off", nil},
		{"climate", testDevice{EntityID: "climate.living_room", Category: "climate", State: "heat_cool", Name: "Living room", Readings: readings{"action": "heating", "current_temperature": 20.5, "max_setpoint": 35, "min_setpoint": 7, "setpoint": nil, "setpoint_high": 23, "setpoint_low": 19}, Caps: can("read", "set_mode:off,heat_cool", "set_temperature")}, "auto", map[string]any{"action": "heating", "current_temperature": 2050, "temperature": nil, "temperature_low": 1900,
			"temperature_high": 2300, "modes": []any{"off", "auto"}, "min_temperature": 700, "max_temperature": 3500}},
		{"cover", testDevice{EntityID: "cover.blinds", Category: "cover", State: "open", Readings: readings{"position": 60, "current_tilt_position": 20}},
			"open", map[string]any{"position": 60}},
		{"gate", testDevice{EntityID: "cover.garage", Category: "gate", State: "closed", Readings: readings{"class": "garage", "position": 0}},
			"closed", map[string]any{"position": 0}},
		{"lock: no code format, no user", testDevice{EntityID: "lock.front_door", Category: "lock", State: "locked", Name: "Front door", Readings: readings{"changed_by": "Anna", "code_format": "^\\d{4}$"}}, "locked", nil},
		{"alarm: no code format, no user", testDevice{EntityID: "alarm_control_panel.home", Category: "alarm", State: "armed_away", Readings: readings{"changed_by": "Anna", "code_arm_required": true, "code_format": "number"}}, "armed_away", nil},
		{"camera: no picture, no stream token", testDevice{EntityID: "camera.porch", Category: "camera", State: "idle", Readings: readings{"access_token": "secret", "brand": "X", "entity_picture": "/api/camera_proxy/camera.porch?token=secret", "frontend_stream_type": "hls"}}, "idle", nil},
		{"media: no cover, no content URL", testDevice{EntityID: "media_player.tv", Category: "media", State: "playing", Readings: readings{"muted": false, "volume": 40, "entity_picture": "/api/media_player_proxy/media_player.tv?token=abc", "media_content_id": "https://cdn.example/stream.m3u8?sig=abc", "media_title": "News"}}, "playing", map[string]any{"volume": 40, "muted": false}},
		{"sensor", testDevice{EntityID: "sensor.temperature", Category: "sensor", State: "21.5", Name: "Temperature", StateUnit: "°C", Readings: readings{"class": "temperature", "state_class": "measurement"}}, "21.5", map[string]any{"unit": "°C", "class": "temperature"}},
		{"binary sensor", testDevice{EntityID: "binary_sensor.door", Category: "sensor", State: "on", Readings: readings{"class": "door"}},
			"on", map[string]any{"class": "door"}},
		{"sensor: URL with credentials", testDevice{EntityID: "sensor.snapshot", Category: "sensor", State: "https://user:pass@nvr.local/snap.jpg", Readings: readings{"class": "url"}},
			"", map[string]any{"class": "url"}},
		{"sensor: secret in a parameter", testDevice{EntityID: "sensor.feed", Category: "sensor", State: "http://feed.example/x?api_key=abc"}, "", nil},
		{"sensor: longer than the limit", testDevice{EntityID: "sensor.text", Category: "sensor", State: long}, "", nil},
		{"sensor: exactly the limit", testDevice{EntityID: "sensor.text", Category: "sensor", State: exact}, exact, nil},
		{"scene", testDevice{EntityID: "scene.evening", Category: "scene", State: "2026-11-16T18:00:00+00:00"},
			"2026-11-16T18:00:00+00:00", nil},
		{"script", testDevice{EntityID: "script.goodnight", Category: "script", State: "off", Readings: readings{"last_triggered": "2026-11-15T22:00:00+00:00"}}, "off", nil},
		{"other: listed domain, state only", testDevice{EntityID: "number.wallbox", Category: "other", State: "16", Readings: readings{"max": 32, "min": 6}}, "16", nil},
		{"other: fan", testDevice{EntityID: "fan.bathroom", Category: "other", State: "on", Readings: readings{"percentage": 50}}, "on", nil},
		{"other: person", testDevice{EntityID: "person.anna", Category: "other", State: "home", Readings: readings{"gps_accuracy": 10, "latitude": 52.52, "longitude": 13.4, "source": "device_tracker.phone"}}, "", nil},
		{"other: device tracker", testDevice{EntityID: "device_tracker.phone", Category: "other", State: "not_home", Readings: readings{"ip": "192.0.2.7", "latitude": 52.5}}, "", nil},
		{"other: update", testDevice{EntityID: "update.core", Category: "other", State: "on", Readings: readings{"entity_picture": "https://brands.example/x.png", "release_url": "https://example/release"}}, "", nil},
		{"other: text", testDevice{EntityID: "input_text.note", Category: "other", State: "the code is 1234"}, "", nil},
		{"other: unknown domain", testDevice{EntityID: "vendor_thing.x", Category: "other", State: "ok"}, "", nil},
		{"unknown category", testDevice{EntityID: "light.x", Category: "future", State: "on"}, "", nil},
		{"listed attribute with a URL", testDevice{EntityID: "light.x", Category: "light", State: "on", Readings: readings{"color_mode": "http://x/?token=a"}}, "on", nil},
		{"listed attribute as an object", testDevice{EntityID: "light.x", Category: "light", State: "on"}, "on", nil},
		{"listed list with an object", testDevice{EntityID: "light.x", Category: "light", State: "on", Caps: can("read", "set:hs", "turn_off", "turn_on")}, "on",
			// Since #238 step 2b the modes are the strings of the list (accepted difference).
			map[string]any{"color_modes": []any{"hs"}}},
		{"listed list with a URL", testDevice{EntityID: "light.x", Category: "light", State: "on", Caps: can("read", "set:hs,https://x", "turn_off", "turn_on")}, "on", nil},
		// Since #238 step 4b a thermostat shows only the modes of the vocabulary.
		{"modes outside the vocabulary", testDevice{EntityID: "climate.x", Category: "climate", State: "heat", Caps: can("read", "set_mode:heat,https://x,boost", "set_temperature")},
			"heat", map[string]any{"modes": []any{"heat"}}},
		{"state with a URL in any category", testDevice{EntityID: "switch.x", Category: "switch", State: "rtsp://cam.local/live"}, "", nil},
		{"state: URL without a scheme", testDevice{EntityID: "sensor.x", Category: "sensor", State: "//nvr.local/snap?key=abc"}, "", nil},
		{"state: credentials without a scheme", testDevice{EntityID: "sensor.x", Category: "sensor", State: "admin:secret@nvr.local"}, "", nil},
		{"state: e-mail address", testDevice{EntityID: "sensor.x", Category: "sensor", State: "anna@example.org"}, "", nil},
		{"state: network share", testDevice{EntityID: "sensor.x", Category: "sensor", State: `\\nas\backup`}, "", nil},
		{"state: bare key", testDevice{EntityID: "sensor.x", Category: "sensor", State: "a1b2c3d4e5f6a7b8c9d0e1f2"}, "", nil},
		{"state: bare key in base64", testDevice{EntityID: "select.x", Category: "other", State: "dGhpcyBpcyBhIHNlY3JldCBrZXk="}, "", nil},
		{"state: timestamp", testDevice{EntityID: "sensor.last_boot", Category: "sensor", State: "2026-11-16T06:12:00+00:00", Readings: readings{"class": "timestamp"}},
			"2026-11-16T06:12:00+00:00", map[string]any{"class": "timestamp"}},
		{"state: short token", testDevice{EntityID: "sensor.x", Category: "sensor", State: "firmware_1_2_3_stable"}, "firmware_1_2_3_stable", nil},
		{"state: sentence", testDevice{EntityID: "sensor.x", Category: "sensor", State: "Waschgang beendet, bitte ausräumen"}, "Waschgang beendet, bitte ausräumen", nil},
		{"unit with symbols", testDevice{EntityID: "sensor.price", Category: "sensor", State: "0.31", StateUnit: "€/kWh", Readings: readings{"class": "monetary"}},
			"0.31", map[string]any{"unit": "€/kWh", "class": "monetary"}},
		{"attribute with a colon", testDevice{EntityID: "sensor.x", Category: "sensor", State: "1", StateUnit: "key:abc"}, "1", nil},
		{"attribute with a parameter", testDevice{EntityID: "sensor.x", Category: "sensor", State: "1", Readings: readings{"class": "x?k=v"}}, "1", nil},
		{"attribute longer than the limit", testDevice{EntityID: "sensor.x", Category: "sensor", State: "1", Readings: readings{"class": strings.Repeat("a", maxReadAttribute+1)}}, "1", nil},
		{"attribute list longer than the limit", testDevice{EntityID: "light.x", Category: "light", State: "on", Caps: can("read", "set:"+manyModes(maxReadList+1))}, "on", nil},
		{"attribute list at the limit", testDevice{EntityID: "light.x", Category: "light", State: "on", Caps: can("read", "set:"+manyModes(maxReadList))},
			"on", map[string]any{"color_modes": strings.Split(manyModes(maxReadList), ",")}},
		{"nested list", testDevice{EntityID: "light.x", Category: "light", State: "on", Caps: can("read", "set:", "turn_off", "turn_on")}, "on",
			map[string]any{"color_modes": []any{}}},
		{"typed values", testDevice{EntityID: "light.x", Category: "light", State: "on", Readings: readings{"brightness": 4.705882352941177, "color_temp_kelvin": 3000}},
			"on", map[string]any{"brightness": 5, "color_temp_kelvin": 3000}},
		{"no attributes", testDevice{EntityID: "light.x", Category: "light", State: "on"}, "on", nil},
		{"other without an entity ID", testDevice{Category: "other", State: "on"}, "", nil},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			state, attrs := readView(tt.dev.device())
			if state != tt.wantState {
				t.Errorf("state = %q, want %q", state, tt.wantState)
			}
			// Agents see JSON: a number is the same whatever Go type held it.
			if len(attrs) != 0 || len(tt.wantAttrs) != 0 {
				if got, want := mustJSON(attrs), mustJSON(tt.wantAttrs); got != want {
					t.Errorf("attributes = %s, want %s", got, want)
				}
			}
		})
	}
}

// manyModes are n modes, as can takes them.
func manyModes(n int) string {
	out := make([]string, n)
	for i := range out {
		out[i] = fmt.Sprintf("m%d", i)
	}
	return strings.Join(out, ",")
}

// readView never changes the directory's map.
func TestReadViewDoesNotModifyTheDevice(t *testing.T) {
	dev := testDevice{EntityID: "light.x", Category: "light", State: "on", Readings: readings{"brightness": 10.0, "entity_picture": "x"}, Critical: true}.device()
	dev.Caps = map[string]platform.ActionCap{"set": {Modes: []string{"hs"}}}
	before := fmt.Sprint(dev)
	readView(dev)
	if fmt.Sprint(dev) != before {
		t.Errorf("device changed: %v", dev)
	}
}

func readAll(d map[string]any) {
	d["rules"] = []any{map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"}}
}

// get_state returns no attribute and no state outside the profile.
func TestGetStateReturnsOnlyTheProfileValues(t *testing.T) {
	h := newHarness(t, readAll)
	h.catalog.put(testDevice{EntityID: "person.anna", Category: "other", State: "home", Readings: readings{"latitude": 52.52, "longitude": 13.4}})
	h.catalog.put(testDevice{EntityID: "sensor.snapshot", Category: "sensor", State: "https://user:pass@nvr.local/snap.jpg", Readings: readings{"class": "url"}})
	h.catalog.put(testDevice{EntityID: "media_player.tv", Category: "media", State: "playing", Readings: readings{"volume": 40, "entity_picture": "/api/media_player_proxy/media_player.tv?token=abc", "media_content_id": "https://cdn.example/stream.m3u8?sig=abc"}})
	for id, leak := range map[string]string{"person.anna": "52.52", "sensor.snapshot": "user:pass", "media_player.tv": "sig=abc"} {
		out, errText := h.call(h.session(), "get_state", map[string]any{"entity_id": id})
		if errText != "" {
			t.Fatalf("get_state %s: %q", id, errText)
		}
		if s := mustJSON(out); strings.Contains(s, leak) || strings.Contains(s, "token=") {
			t.Errorf("get_state %s leaks: %s", id, s)
		}
	}
	out, _ := h.call(h.session(), "get_state", map[string]any{"entity_id": "media_player.tv"})
	if attrs, _ := out["attributes"].(map[string]any); out["state"] != "playing" || attrs["volume"] != 40.0 || len(attrs) != 1 || attrs["friendly_name"] != nil {
		t.Errorf("get_state media_player.tv = %v", out)
	}
}

// A read a human confirmed returns the same values as one without a confirmation.
func TestConfirmedReadReturnsOnlyTheProfileValues(t *testing.T) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h := askReadHarness(t, f, 0)
	h.catalog.put(testDevice{EntityID: "lock.front_door", Category: "lock", Areas: []string{"hallway", "floor:ground"}, State: "locked",
		Readings: readings{"changed_by": "Anna", "code_format": "^\\d{4}$"}})
	out, errText := readLock(h)
	if errText != "" || out["state"] != "locked" {
		t.Fatalf("get_state = %v, %q", out, errText)
	}
	if s := mustJSON(out); strings.Contains(s, "code_format") || strings.Contains(s, "Anna") {
		t.Errorf("confirmed read leaks: %s", s)
	}
}

// list_devices shows a state only where read would return it.
func TestListDevicesShowsOnlyTheProfileState(t *testing.T) {
	h := newHarness(t, readAll)
	h.catalog.put(testDevice{EntityID: "person.anna", Category: "other", State: "home"})
	h.catalog.put(testDevice{EntityID: "input_text.note", Category: "other", State: "https://x/?api_key=abc"})
	out, errText := h.call(h.session(), "list_devices", map[string]any{"category": "other"})
	if errText != "" {
		t.Fatal(errText)
	}
	s := mustJSON(out)
	if strings.Contains(s, `"home"`) || strings.Contains(s, "api_key") {
		t.Errorf("list_devices leaks: %s", s)
	}
	if !strings.Contains(s, `"state":"16"`) {
		t.Errorf("list_devices lost the state of a listed domain: %s", s)
	}
}

// Defence in depth: read gives the state of a device of category other only for the
// domains the profile lists, also if an adapter sends a state for another domain.
func TestReadOfOtherKeepsToTheListedDomains(t *testing.T) {
	stateOf := func(id, state string) catalog.Device {
		return catalog.Device{EntityID: id, Category: "other", Available: true, Readings: map[string]platform.Reading{
			"state": {Value: platform.Value{Kind: platform.KindText, Text: state}, Quality: platform.QualityReported}}}
	}
	for _, tc := range []struct {
		dev  catalog.Device
		want string
	}{
		{stateOf("person.x", "home"), ""},
		{stateOf("device_tracker.x", "not_home"), ""},
		{stateOf("text.x", "the code is 1234"), ""},
		{stateOf("update.x", "on"), ""},
		{stateOf("nodomain", "on"), ""},
		{stateOf("input_boolean.guest", "on"), "on"},
		{stateOf("number.wallbox", "16"), "16"},
	} {
		if state, attrs := readView(tc.dev); state != tc.want || attrs != nil {
			t.Errorf("%s: read %q %v, want %q", tc.dev.EntityID, state, attrs, tc.want)
		}
	}
}
