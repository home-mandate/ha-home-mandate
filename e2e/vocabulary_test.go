// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"bytes"
	"context"
	"encoding/json"
	"math"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// What an agent sends and what it reads (#238 steps 4 and 4b, docs/agents.md "What read
// returns" and "Names and IDs"), against Home Assistant's demo devices, as a human would
// check it with a real agent: every value it sets it reads back in the same names and
// units, the names before step 4 are refused and change nothing, the names of devices and
// areas come cleaned, and an ID outside SPEC-v0 section 3.4 is not_found. Every device
// these scenarios change is set back to how it was. The demo thermostats: climate.hvac
// takes a single setpoint and offers auto, climate.ecobee takes a range and offers
// heat_cool; climate.hvac keeps its setpoint in °C.

const (
	vocLight      = "light.ceiling_lights"
	vocHvac       = "climate.hvac"
	vocEcobee     = "climate.ecobee"
	vocMedia      = "media_player.living_room"
	vocCover      = "cover.hall_window"
	vocRenamed    = "switch.decorative_lights"
	vocRenameWait = 30 * time.Second
)

// vocabularyRules lets the agent read everything and use the parameters these scenarios
// send, without asking.
func vocabularyRules(d map[string]any) {
	d["rules"] = []any{
		map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		map[string]any{"id": "r-light", "resource": map[string]any{"entity_id": vocLight}, "actions": []any{"set"}, "decision": "allow"},
		map[string]any{"id": "r-climate", "resource": map[string]any{"category": "climate"},
			"actions": []any{"set_temperature", "set_mode"}, "decision": "allow"},
		map[string]any{"id": "r-media", "resource": map[string]any{"entity_id": vocMedia}, "actions": []any{"set_volume"}, "decision": "allow"},
		map[string]any{"id": "r-cover", "resource": map[string]any{"entity_id": vocCover}, "actions": []any{"set_position"}, "decision": "allow"},
	}
}

// haCall calls a Home Assistant service with data directly (test set-up and clean-up,
// not through Home-Mandate).
func haCall(t *testing.T, domain, service string, data map[string]any) {
	t.Helper()
	body, _ := json.Marshal(data)
	req, _ := http.NewRequest(http.MethodPost, env.haURL+"/api/services/"+domain+"/"+service, bytes.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+env.haToken)
	req.Header.Set("Content-Type", "application/json")
	resp, err := httpClient().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("%s.%s %v = %d", domain, service, data, resp.StatusCode)
	}
}

// haCommand sends one command over Home Assistant's WebSocket API as its administrator.
func haCommand(t *testing.T, cmd map[string]any) any {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	c, err := dialHA(ctx, env.haToken)
	if err != nil {
		t.Fatal(err)
	}
	defer c.conn.CloseNow()
	res, err := c.command(ctx, cmd)
	if err != nil {
		t.Fatal(err)
	}
	return res
}

// registryEntry is an entity's entry of Home Assistant's entity registry.
func registryEntry(t *testing.T, entityID string) map[string]any {
	t.Helper()
	entry, _ := haCommand(t, map[string]any{"type": "config/entity_registry/get", "entity_id": entityID}).(map[string]any)
	if entry == nil {
		t.Fatalf("%s has no entry in the entity registry", entityID)
	}
	return entry
}

// updateRegistry changes an entity's entry of the entity registry.
func updateRegistry(t *testing.T, entityID string, change map[string]any) {
	t.Helper()
	cmd := map[string]any{"type": "config/entity_registry/update", "entity_id": entityID}
	for k, v := range change {
		cmd[k] = v
	}
	haCommand(t, cmd)
}

// hundredths is a temperature of Home Assistant in hundredths, as the vocabulary has it.
func hundredths(v any) any {
	n, ok := v.(float64)
	if !ok {
		return v
	}
	return math.Round(n * 100)
}

// whole reports whether v is a JSON number without a fraction.
func whole(v any) bool {
	n, ok := v.(float64)
	return ok && n == math.Trunc(n)
}

// vocabularyModes are the modes of the vocabulary's set_mode of a thermostat.
var vocabularyModes = []string{"off", "auto", "cool", "heat", "emergency_heat", "precooling", "fan_only", "dry", "sleep"}

// modesOf are Home Assistant's HVAC modes as the vocabulary names them: heat_cool is auto,
// each once, only the vocabulary's.
func modesOf(hvacModes any) []any {
	list, _ := hvacModes.([]any)
	out := []any{}
	for _, m := range list {
		mode, _ := m.(string)
		if mode == "heat_cool" {
			mode = "auto"
		}
		if slices.Contains(vocabularyModes, mode) && !slices.Contains(out, any(mode)) {
			out = append(out, mode)
		}
	}
	return out
}

func TestAgentSendsAndReadsTheVocabulary(t *testing.T) {
	// The hall window has no class, so it is a gate, which has no position to set; the
	// class window in the registry makes it a cover (#276).
	token := newAgent(t, "Vocabulary helper", vocabularyRules)
	s := session(t, token)
	ready(t, s)
	coverClass := registryEntry(t, vocCover)["device_class"]
	oldCategory := listedField(t, s, vocCover, "category")
	updateRegistry(t, vocCover, map[string]any{"device_class": "window"})
	t.Cleanup(func() {
		updateRegistry(t, vocCover, map[string]any{"device_class": coverClass})
		taken(t, s, vocCover, "category", oldCategory)
	})
	taken(t, s, vocCover, "category", "cover")
	read := func(t *testing.T, entityID string) (string, map[string]any, map[string]any) {
		t.Helper()
		out, errText := call(t, s, "get_state", map[string]any{"entity_id": entityID})
		if errText != "" {
			t.Fatalf("get_state %s = %q", entityID, errText)
		}
		attrs, _ := out["attributes"].(map[string]any)
		state, _ := out["state"].(string)
		return state, attrs, out
	}
	// reads waits until get_state shows want under name.
	reads := func(t *testing.T, entityID, name string, want any) {
		t.Helper()
		var got any
		ok := false
		deadline := time.Now().Add(15 * time.Second)
		for !ok && time.Now().Before(deadline) {
			_, attrs, _ := read(t, entityID)
			got = attrs[name]
			if ok = got == want; !ok {
				time.Sleep(500 * time.Millisecond)
			}
		}
		if !ok {
			t.Errorf("get_state %s: %s = %v, want %v", entityID, name, got, want)
		}
	}
	perform := func(t *testing.T, entityID, action string, params map[string]any) {
		t.Helper()
		out, errText := call(t, s, "perform_action", map[string]any{"entity_id": entityID, "action": action, "params": params})
		if errText != "" || out["status"] != "executed" {
			t.Fatalf("%s %s %v = %v, %q", entityID, action, params, out, errText)
		}
	}

	t.Run("light brightness and color temperature read back as set", func(t *testing.T) {
		before := haAttributes(t, vocLight)
		if haState(t, vocLight) != "on" {
			t.Fatalf("%s is not on before the test (demo default)", vocLight)
		}
		t.Cleanup(func() {
			restore := map[string]any{"entity_id": vocLight, "brightness": before["brightness"]}
			if k, ok := before["color_temp_kelvin"].(float64); ok {
				restore["color_temp_kelvin"] = k
			}
			haCall(t, "light", "turn_on", restore)
		})
		for _, p := range []float64{1, 40, 99, 100} {
			perform(t, vocLight, "set", map[string]any{"brightness": p})
			reads(t, vocLight, "brightness", p)
		}
		low, _ := before["min_color_temp_kelvin"].(float64)
		high, _ := before["max_color_temp_kelvin"].(float64)
		if low == 0 || high <= low {
			t.Fatalf("%s has no color temperature range: %v", vocLight, before)
		}
		kelvin := math.Round((low+high)/2/100) * 100
		perform(t, vocLight, "set", map[string]any{"color_temp_kelvin": kelvin})
		reads(t, vocLight, "color_temp_kelvin", kelvin)
		eventually(t, "the color temperature in Home Assistant", 15*time.Second, func() bool {
			return haAttributes(t, vocLight)["color_temp_kelvin"] == kelvin
		})
	})

	t.Run("names before step 4 are refused and change nothing", func(t *testing.T) {
		light, hvac, media := haAttributes(t, vocLight)["brightness"], haState(t, vocHvac), haAttributes(t, vocMedia)["volume_level"]
		for _, tc := range []struct {
			entityID, action string
			params           map[string]any
			want             string
		}{
			{vocLight, "set", map[string]any{"brightness_pct": 10},
				"invalid_params: brightness_pct is no parameter of light.set; use brightness (percent, 0 to 100)"},
			{vocHvac, "set_mode", map[string]any{"hvac_mode": "heat"},
				"invalid_params: hvac_mode is no parameter of climate.set_mode; use mode (heat_cool is auto)"},
			{vocMedia, "set_volume", map[string]any{"volume_level": 0.9},
				"invalid_params: volume_level is no parameter of media.set_volume; use volume (percent, 0 to 100)"},
		} {
			if _, errText := call(t, s, "perform_action", map[string]any{"entity_id": tc.entityID, "action": tc.action, "params": tc.params}); errText != tc.want {
				t.Errorf("%s %v = %q, want %q", tc.entityID, tc.params, errText, tc.want)
			}
		}
		time.Sleep(2 * time.Second) // time for a command that should not exist to arrive
		if now := haAttributes(t, vocLight)["brightness"]; now != light {
			t.Errorf("%s brightness went from %v to %v", vocLight, light, now)
		}
		if now := haState(t, vocHvac); now != hvac {
			t.Errorf("%s went from %q to %q", vocHvac, hvac, now)
		}
		if now := haAttributes(t, vocMedia)["volume_level"]; now != media {
			t.Errorf("%s volume went from %v to %v", vocMedia, media, now)
		}
	})

	t.Run("climate reads in hundredths and sets in hundredths only", func(t *testing.T) {
		ha := haAttributes(t, vocHvac)
		t.Cleanup(func() {
			haCall(t, "climate", "set_temperature", map[string]any{"entity_id": vocHvac, "temperature": ha["temperature"]})
		})
		state, attrs, out := read(t, vocHvac)
		if out["temperature_unit"] != "°C" {
			t.Errorf("temperature_unit = %v, want °C", out["temperature_unit"])
		}
		for name, haName := range map[string]string{"temperature": "temperature", "current_temperature": "current_temperature",
			"min_temperature": "min_temp", "max_temperature": "max_temp"} {
			if !whole(attrs[name]) || attrs[name] != hundredths(ha[haName]) {
				t.Errorf("%s = %v, want %v (Home Assistant's %s %v in hundredths)", name, attrs[name], hundredths(ha[haName]), haName, ha[haName])
			}
		}
		for _, old := range []string{"min_temp", "max_temp", "hvac_modes", "hvac_action", "target_temp_low"} {
			if _, ok := attrs[old]; ok {
				t.Errorf("get_state still shows %s: %v", old, attrs)
			}
		}
		if !slices.Contains(vocabularyModes, state) || state != haState(t, vocHvac) {
			t.Errorf("state = %q, Home Assistant's %q", state, haState(t, vocHvac))
		}
		if want := modesOf(ha["hvac_modes"]); !slices.Equal(attrs["modes"].([]any), want) {
			t.Errorf("modes = %v, want %v", attrs["modes"], want)
		}
		_, ecobee, _ := read(t, vocEcobee)
		if want := modesOf(haAttributes(t, vocEcobee)["hvac_modes"]); !slices.Equal(ecobee["modes"].([]any), want) || !slices.Contains(want, any("auto")) {
			t.Errorf("modes of %s = %v, want %v with auto for heat_cool", vocEcobee, ecobee["modes"], want)
		}

		perform(t, vocHvac, "set_temperature", map[string]any{"temperature": 2150})
		eventually(t, "21.5 °C in Home Assistant", 15*time.Second, func() bool { return haAttributes(t, vocHvac)["temperature"] == 21.5 })
		reads(t, vocHvac, "temperature", 2150.0)

		_, errText := call(t, s, "perform_action", map[string]any{"entity_id": vocHvac, "action": "set_temperature", "params": map[string]any{"temperature": 21}})
		if !strings.HasPrefix(errText, "invalid_params: ") || !strings.Contains(errText, "21 °C is 2100") {
			t.Errorf("temperature 21 = %q, want invalid_params with 21 °C is 2100", errText)
		}
		const fraction = "invalid_params: temperature is in hundredths of a degree Celsius: 21.5 °C is 2150"
		if _, errText := call(t, s, "perform_action", map[string]any{"entity_id": vocHvac, "action": "set_temperature", "params": map[string]any{"temperature": 21.5}}); errText != fraction {
			t.Errorf("temperature 21.5 = %q, want %q", errText, fraction)
		}
		time.Sleep(2 * time.Second) // time for a command that should not exist to arrive
		if now := haAttributes(t, vocHvac)["temperature"]; now != 21.5 {
			t.Errorf("%s temperature is %v after the refused requests, want 21.5", vocHvac, now)
		}
	})

	t.Run("mode auto is heat_cool or auto as the thermostat offers it", func(t *testing.T) {
		ecobeeBefore, hvacBefore := haState(t, vocEcobee), haState(t, vocHvac)
		t.Cleanup(func() {
			haCall(t, "climate", "set_hvac_mode", map[string]any{"entity_id": vocEcobee, "hvac_mode": ecobeeBefore})
			haCall(t, "climate", "set_hvac_mode", map[string]any{"entity_id": vocHvac, "hvac_mode": hvacBefore})
		})
		// auto is heat_cool where the thermostat offers it, else Home Assistant's auto; the
		// demo has no thermostat with auto alone (climate.hvac offers both).
		for _, entityID := range []string{vocEcobee, vocHvac} {
			modes, _ := haAttributes(t, entityID)["hvac_modes"].([]any)
			want := "auto"
			if slices.Contains(modes, any("heat_cool")) {
				want = "heat_cool"
			}
			if !slices.Contains(modes, any(want)) || !slices.Contains(modes, any("cool")) {
				t.Fatalf("%s offers %v", entityID, modes)
			}
			// From cool, so that auto is a change.
			haCall(t, "climate", "set_hvac_mode", map[string]any{"entity_id": entityID, "hvac_mode": "cool"})
			eventually(t, entityID+" cool", 15*time.Second, func() bool { return haState(t, entityID) == "cool" })
			perform(t, entityID, "set_mode", map[string]any{"mode": "auto"})
			eventually(t, entityID+" "+want+" in Home Assistant", 15*time.Second, func() bool { return haState(t, entityID) == want })
			if state, _, _ := read(t, entityID); state != "auto" {
				t.Errorf("get_state %s in %s: state %q, want auto", entityID, want, state)
			}
			// Home Assistant's own auto reads as auto too.
			if want == "heat_cool" && slices.Contains(modes, any("auto")) {
				haCall(t, "climate", "set_hvac_mode", map[string]any{"entity_id": entityID, "hvac_mode": "auto"})
				eventually(t, entityID+" auto in Home Assistant", 15*time.Second, func() bool { return haState(t, entityID) == "auto" })
				eventually(t, "get_state "+entityID+" auto", 15*time.Second, func() bool { state, _, _ := read(t, entityID); return state == "auto" })
			}
		}
	})

	t.Run("a range reads back in hundredths", func(t *testing.T) {
		ha := haAttributes(t, vocEcobee)
		if haState(t, vocEcobee) != "heat_cool" {
			t.Fatalf("%s is %q, want heat_cool (demo default)", vocEcobee, haState(t, vocEcobee))
		}
		t.Cleanup(func() {
			haCall(t, "climate", "set_temperature", map[string]any{"entity_id": vocEcobee,
				"target_temp_low": ha["target_temp_low"], "target_temp_high": ha["target_temp_high"]})
		})
		perform(t, vocEcobee, "set_temperature", map[string]any{"temperature_low": 2050, "temperature_high": 2450})
		eventually(t, "the range in Home Assistant", 15*time.Second, func() bool {
			attrs := haAttributes(t, vocEcobee)
			return attrs["target_temp_low"] == 20.5 && attrs["target_temp_high"] == 24.5
		})
		reads(t, vocEcobee, "temperature_low", 2050.0)
		reads(t, vocEcobee, "temperature_high", 2450.0)
	})

	t.Run("volume and position read back in percent", func(t *testing.T) {
		volume := haAttributes(t, vocMedia)["volume_level"]
		position := haAttributes(t, vocCover)["current_position"]
		if _, ok := volume.(float64); !ok {
			t.Fatalf("%s has no volume_level: %v", vocMedia, haAttributes(t, vocMedia))
		}
		if _, ok := position.(float64); !ok || position == 40.0 {
			t.Fatalf("%s has position %v, want one other than 40", vocCover, position)
		}
		t.Cleanup(func() {
			haCall(t, "media_player", "volume_set", map[string]any{"entity_id": vocMedia, "volume_level": volume})
			haCall(t, "cover", "set_cover_position", map[string]any{"entity_id": vocCover, "position": position})
			eventually(t, vocCover+" back", 30*time.Second, func() bool { return haAttributes(t, vocCover)["current_position"] == position })
		})
		perform(t, vocMedia, "set_volume", map[string]any{"volume": 33})
		eventually(t, "volume 0.33 in Home Assistant", 15*time.Second, func() bool { return haAttributes(t, vocMedia)["volume_level"] == 0.33 })
		reads(t, vocMedia, "volume", 33.0)

		perform(t, vocCover, "set_position", map[string]any{"position": 40})
		eventually(t, "position 40 in Home Assistant", 30*time.Second, func() bool { return haAttributes(t, vocCover)["current_position"] == 40.0 })
		reads(t, vocCover, "position", 40.0)
	})

	t.Run("names of devices and areas come cleaned", func(t *testing.T) {
		const tail = "Zauberwortxq"
		// Forbidden code points, a newline, runs of spaces and more than 64 code points.
		const deviceName = "\u202eE2E\u200b Deko\nLicht   im    Flur und noch viel mehr Text bis weit hinter die Grenze " + tail
		const cleanedDevice = "E2E Deko Licht im Flur und noch viel mehr Text bis weit hinter die Grenze " + tail
		const areaName = "\u202eE2E\u200b Bereich\nmit   Lücken    und einem Namen der viel zu lang ist für jedes Agentenfenster"
		const cleanedArea = "E2E Bereich mit Lücken und einem Namen der viel zu lang ist für jedes Agentenfenster"
		cut := func(s string) string { return string([]rune(s)[:63]) + "…" }

		entry := registryEntry(t, vocRenamed)
		oldName := listedField(t, s, vocRenamed, "name")
		created, _ := haCommand(t, map[string]any{"type": "config/area_registry/create", "name": areaName}).(map[string]any)
		areaID, _ := created["area_id"].(string)
		if areaID == "" || created["name"] != areaName {
			t.Fatalf("area created as %v", created)
		}
		t.Cleanup(func() {
			updateRegistry(t, vocRenamed, map[string]any{"name": entry["name"], "area_id": entry["area_id"]})
			haCommand(t, map[string]any{"type": "config/area_registry/delete", "area_id": areaID})
			taken(t, s, vocRenamed, "name", oldName)
		})
		updateRegistry(t, vocRenamed, map[string]any{"name": deviceName, "area_id": areaID})
		if got := haAttributes(t, vocRenamed)["friendly_name"]; got != deviceName {
			t.Fatalf("friendly_name in Home Assistant = %q, want the new name", got)
		}

		clean := func(t *testing.T, what, name string) {
			t.Helper()
			if strings.ContainsAny(name, "\u202e\u200b\n") || strings.Contains(name, "  ") || utf8.RuneCountInString(name) > 64 || !strings.HasSuffix(name, "…") {
				t.Errorf("%s %q is not cleaned", what, name)
			}
		}
		var device map[string]any
		var areas []any
		eventually(t, "the new names in list_devices", vocRenameWait, func() bool {
			list, errText := call(t, s, "list_devices", nil)
			if errText != "" {
				return false // unavailable while the gateway fetches the registry anew
			}
			devices, _ := list["devices"].([]any)
			for _, d := range devices {
				if dev, _ := d.(map[string]any); dev["entity_id"] == vocRenamed {
					device = dev
				}
			}
			areas, _ = list["areas"].([]any)
			name, _ := device["name"].(string)
			return strings.HasPrefix(name, "E2E")
		})
		name, _ := device["name"].(string)
		clean(t, "device name", name)
		if want := cut(cleanedDevice); name != want {
			t.Errorf("device name = %q, want %q", name, want)
		}
		if strings.Contains(name, tail) {
			t.Errorf("device name %q keeps the tail beyond 64 code points", name)
		}
		// Home Assistant's ID of the area, slugified from the name, is longer than the 64
		// characters of SPEC-v0 section 3.4: the gateway shortens it stably.
		ids, _ := device["areas"].([]any)
		shortID, _ := slices.Concat(ids, []any{""})[0].(string)
		if len(ids) != 1 || len(shortID) > 64 || !strings.HasPrefix(shortID, areaID[:40]) {
			t.Errorf("device areas = %v, want the area %s, shortened to 64 characters", ids, areaID)
		}
		var area map[string]any
		for _, a := range areas {
			if m, _ := a.(map[string]any); m["id"] == shortID {
				area = m
			}
		}
		areaShown, _ := area["name"].(string)
		clean(t, "area name", areaShown)
		if want := cut(cleanedArea); areaShown != want {
			t.Errorf("area name = %q, want %q (areas %v)", areaShown, want, areas)
		}

		// Search matches the whole name as Home Assistant has it.
		var found string
		eventually(t, "the search for "+tail, vocRenameWait, func() bool {
			list, errText := call(t, s, "list_devices", map[string]any{"search": tail})
			found = string(mustJSON(t, list)) + errText
			return errText == ""
		})
		if !strings.Contains(found, `"entity_id":"`+vocRenamed+`"`) {
			t.Errorf("search %q = %s, want %s", tail, found, vocRenamed)
		}
	})

	t.Run("IDs outside section 3.4 are not_found", func(t *testing.T) {
		ready(t, s) // the names' clean-up makes the gateway fetch anew
		malformed := []string{"light.bed light", "light." + strings.Repeat("a", 250), "light.küche"}
		if n := len(malformed[1]); n != 256 {
			t.Fatalf("the long ID has %d characters", n)
		}
		for _, id := range append(malformed, "light.e2e_does_not_exist") {
			if _, errText := call(t, s, "get_state", map[string]any{"entity_id": id}); errText != "not_found" {
				t.Errorf("get_state %q = %q, want not_found", id, errText)
			}
		}
		log := auditLog(t)
		for _, id := range malformed {
			if strings.Contains(log, id) {
				t.Errorf("%q is in the audit log", id)
			}
		}
	})

	// Last: it restarts the gateway, and every other scenario uses °C.
	t.Run("Fahrenheit names in read and in set", func(t *testing.T) {
		celsius := haAttributes(t, vocHvac)["temperature"]
		setUnits := func(units string) {
			t.Helper()
			haCommand(t, map[string]any{"type": "config/core/update", "unit_system": units})
			// The demo thermostats write their state again in the new unit; the gateway reads
			// the household's unit when it connects.
			haCall(t, "homeassistant", "update_entity", map[string]any{"entity_id": []string{vocHvac, vocEcobee, "climate.heatpump"}})
			killGateway(t)
		}
		t.Cleanup(func() {
			setUnits("metric")
			haCall(t, "climate", "set_temperature", map[string]any{"entity_id": vocHvac, "temperature": celsius})
			ready(t, session(t, token))
		})
		setUnits("us_customary")
		f := session(t, token)
		ready(t, f)
		ha := haAttributes(t, vocHvac)
		if n, _ := ha["max_temp"].(float64); n < 50 {
			t.Fatalf("Home Assistant did not switch to °F: %v", ha)
		}
		out, errText := call(t, f, "get_state", map[string]any{"entity_id": vocHvac})
		attrs, _ := out["attributes"].(map[string]any)
		if errText != "" || out["temperature_unit"] != "°F" {
			t.Fatalf("get_state in °F = %v, %q", out, errText)
		}
		for name, haName := range map[string]string{"temperature_f": "temperature", "current_temperature_f": "current_temperature",
			"min_temperature_f": "min_temp", "max_temperature_f": "max_temp"} {
			if !whole(attrs[name]) || attrs[name] != hundredths(ha[haName]) {
				t.Errorf("%s = %v, want %v (Home Assistant's %s %v in hundredths)", name, attrs[name], hundredths(ha[haName]), haName, ha[haName])
			}
		}
		for _, name := range []string{"temperature", "current_temperature", "min_temperature", "max_temperature"} {
			if _, ok := attrs[name]; ok {
				t.Errorf("get_state in °F shows %s: %v", name, attrs)
			}
		}
		if _, errText := call(t, f, "perform_action", map[string]any{"entity_id": vocHvac, "action": "set_temperature",
			"params": map[string]any{"temperature": 2150}}); !strings.HasPrefix(errText, "invalid_params: ") || !strings.Contains(errText, "use temperature_f") {
			t.Errorf("temperature in a °F household = %q, want invalid_params naming temperature_f", errText)
		}
		if out, errText := call(t, f, "perform_action", map[string]any{"entity_id": vocHvac, "action": "set_temperature",
			"params": map[string]any{"temperature_f": 7100}}); errText != "" || out["status"] != "executed" {
			t.Fatalf("temperature_f 7100 = %v, %q", out, errText)
		}
		eventually(t, "71 °F in Home Assistant", 15*time.Second, func() bool { return haAttributes(t, vocHvac)["temperature"] == 71.0 })
		eventually(t, "get_state reads 7100", 15*time.Second, func() bool {
			out, _ := call(t, f, "get_state", map[string]any{"entity_id": vocHvac})
			attrs, _ := out["attributes"].(map[string]any)
			return attrs["temperature_f"] == 7100.0
		})
	})
}
