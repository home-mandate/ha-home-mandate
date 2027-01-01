// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"context"
	"encoding/json"
	cliflag "flag"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/recorded"
)

// updateRecorded rewrites the files of platform/fake/recorded:
// go test ./internal/hass -run Recorded -update-recorded.
var updateRecorded = cliflag.Bool("update-recorded", false, "rewrite the files of platform/fake/recorded")

// recordedSource is the house of platform/fake/recorded as Home Assistant reports it, with
// the attributes that must stay there: codes, tokens, pictures, titles.
func recordedSource() *dirSource {
	return &dirSource{
		states: []State{
			st("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen", "brightness": 180.0, "color_mode": "brightness",
				"supported_color_modes": []any{"brightness"}}),
			st("switch.pump", "off", map[string]any{"friendly_name": "Pump"}),
			st("switch.secret", "on", map[string]any{"friendly_name": "Secret"}),
			st("climate.living_room", "heat", map[string]any{"friendly_name": "Living room", "hvac_modes": []any{"off", "heat"},
				"hvac_action": "heating", "current_temperature": 20.5, "temperature": 21.0, "min_temp": 7.0, "max_temp": 35.0, "supported_features": 1.0}),
			st("cover.blinds", "open", map[string]any{"friendly_name": "Blinds", "current_position": 60.0, "current_tilt_position": 20.0,
				"supported_features": 15.0}),
			st("cover.garage", "closed", map[string]any{"friendly_name": "Garage door", "current_position": 0.0, "device_class": "garage",
				"supported_features": 3.0}),
			st("lock.front_door", "locked", map[string]any{"friendly_name": "Front door", "code_format": `^\d{4}$`, "changed_by": "Anna",
				"supported_features": 0.0}),
			st("lock.back_door", "locked", nil), st("lock.garden_gate", "locked", nil), st("lock.cellar", "locked", nil),
			st("alarm_control_panel.home", "disarmed", map[string]any{"code_format": "number", "changed_by": "Anna", "code_arm_required": true,
				"supported_features": 3.0}),
			st("camera.porch", "idle", map[string]any{"entity_picture": "/api/camera_proxy/camera.porch?token=secret", "access_token": "secret",
				"frontend_stream_type": "hls"}),
			st("media_player.tv", "playing", map[string]any{"friendly_name": "TV", "volume_level": 0.4, "is_volume_muted": false,
				"media_title": "News", "entity_picture": "/api/media_player_proxy/media_player.tv?token=abc", "supported_features": 16389.0}),
			st("sensor.temperature", "21.5", map[string]any{"friendly_name": "Temperature", "unit_of_measurement": "°C",
				"device_class": "temperature", "state_class": "measurement"}),
			st("scene.evening", "unknown", map[string]any{"friendly_name": "Evening", "entity_id": []any{"light.kitchen"}}),
			st("script.goodnight", "off", map[string]any{"friendly_name": "Good night"}),
			st("number.wallbox", "16", map[string]any{"min": 6.0, "max": 32.0}),
		},
		entities: []EntityEntry{{EntityID: "light.kitchen", AreaID: "kitchen"}, {EntityID: "switch.pump", AreaID: "garden"},
			{EntityID: "cover.blinds", AreaID: "kitchen"}, {EntityID: "cover.garage"}, {EntityID: "lock.front_door", AreaID: "hallway"},
			{EntityID: "lock.back_door", AreaID: "garden"}, {EntityID: "lock.garden_gate", AreaID: "garden"}, {EntityID: "camera.porch", AreaID: "porch"}},
		areas: []Area{{AreaID: "garden", Name: "Garden"}, {AreaID: "hallway", Name: "Hallway", FloorID: "ground"},
			{AreaID: "kitchen", Name: "Kitchen", FloorID: "ground"}, {AreaID: "porch", Name: "Porch"}},
		floors: []Floor{{FloorID: "ground", Name: "Ground floor"}},
		classes: map[string]RegistryClass{"cover.blinds": {EntityID: "cover.blinds", OriginalDeviceClass: "blind"},
			"cover.garage": {EntityID: "cover.garage", OriginalDeviceClass: "garage"}},
	}
}

// recordedDirectory is the adapter's directory of recordedSource, and its snapshot in the
// order of recorded.House.
func recordedDirectory(t *testing.T) (*Directory, platform.Snapshot) {
	t.Helper()
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: recordedSource(), TemperatureUnit: func() string { return "°C" }})
	d.Attach(r)
	d.Reconnected(t.Context(), true)
	if err := d.Refresh(t.Context()); err != nil {
		t.Fatal(err)
	}
	s := r.lastSnapshot()
	s.Rev, s.Started = 0, time.Time{}
	slices.SortFunc(s.Resources, func(a, b platform.Resource) int { return strings.Compare(a.ID, b.ID) })
	slices.SortFunc(s.States, func(a, b platform.State) int { return strings.Compare(a.ID, b.ID) })
	return d, s
}

// The adapter reports the recorded house: the tests of the gateway start from it.
func TestTheRecordedHouseIsWhatTheAdapterReports(t *testing.T) {
	_, s := recordedDirectory(t)
	compareRecorded(t, "house.json", s, recorded.House())
}

// recordedCommand is a command on the recorded house.
type recordedCommand struct {
	id, action string
	params     map[string]platform.Value
}

// recordedCommands are the commands of the recorded calls: every action the adapter carries
// out in the house.
var recordedCommands = []recordedCommand{
	{"light.kitchen", "turn_on", nil}, {"light.kitchen", "turn_off", nil}, {"light.kitchen", "set", map[string]platform.Value{"brightness": cnum(40)}},
	{"switch.pump", "turn_on", nil}, {"switch.pump", "turn_off", nil},
	{"climate.living_room", "set_temperature", map[string]platform.Value{"temperature": cnum(2150)}},
	{"climate.living_room", "set_mode", map[string]platform.Value{"mode": ctxt("heat")}},
	{"cover.blinds", "open", nil}, {"cover.blinds", "close", nil}, {"cover.blinds", "stop", nil},
	{"cover.blinds", "set_position", map[string]platform.Value{"position": cnum(30)}},
	{"cover.garage", "open", nil}, {"cover.garage", "close", nil},
	{"lock.front_door", "lock", nil}, {"lock.back_door", "unlock", nil},
	{"alarm_control_panel.home", "arm", map[string]platform.Value{"mode": ctxt("away")}},
	{"media_player.tv", "play", nil}, {"media_player.tv", "pause", nil},
	{"media_player.tv", "set_volume", map[string]platform.Value{"volume": cnum(33)}},
	{"scene.evening", "activate", nil}, {"script.goodnight", "run", nil},
}

// The adapter makes the recorded service calls of the commands.
func TestTheRecordedCallsAreWhatTheAdapterDoes(t *testing.T) {
	d, s := recordedDirectory(t)
	resources := byID(s)
	var got []recorded.Call
	for _, c := range recordedCommands {
		caller := &recordingCaller{connected: true}
		e := NewExecutor(ExecutorConfig{Calls: caller, Resources: d, TemperatureUnit: func() string { return "°C" }})
		r := resources[c.id]
		target := platform.Target{ID: r.ID, Identity: r.Identity, Category: r.Category}
		if res := e.Execute(context.Background(), platform.Command{ID: "cmd-1", Target: target, Action: c.action, Params: c.params,
			Deadline: time.Now().Add(time.Minute)}); res.Outcome != platform.OutcomeDone || len(caller.calls) != 1 {
			t.Fatalf("%s %s: %+v, %d calls", c.id, c.action, res, len(caller.calls))
		}
		call, err := json.Marshal(caller.calls[0])
		if err != nil {
			t.Fatal(err)
		}
		got = append(got, recorded.Call{Target: target, Action: c.action, Params: c.params, ServiceCall: call})
	}
	compareRecorded(t, "calls.json", got, recorded.Calls())
}

// compareRecorded compares got with the recorded want as JSON, or rewrites the file.
func compareRecorded(t *testing.T, file string, got, want any) {
	t.Helper()
	if *updateRecorded {
		path := filepath.Join("..", "..", "platform", "fake", "recorded", file)
		if err := os.WriteFile(path, indented(t, got), 0o644); err != nil {
			t.Fatal(err)
		}
		return
	}
	if g, w := indented(t, got), indented(t, want); !bytes.Equal(g, w) {
		t.Errorf("the adapter gives another %s (rewrite it with -update-recorded if intended):\n%s\nrecorded:\n%s", file, g, w)
	}
}

func indented(t *testing.T, v any) []byte {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", " ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}
