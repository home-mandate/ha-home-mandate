// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"encoding/json"
	"math"
	"reflect"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func text(s string) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: s}, Quality: platform.QualityReported}
}

func num(n float64) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported}
}

func flag(b bool) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindBool, Bool: b}, Quality: platform.QualityReported}
}

// celsius is a number reading in degrees Celsius.
func celsius(n float64) platform.Reading {
	r := num(n)
	r.Unit = "°C"
	return r
}

var unknown = platform.Reading{Quality: platform.QualityUnknown}

func TestStateOfReadings(t *testing.T) {
	for _, tc := range []struct {
		name     string
		in       State
		category string
		want     platform.State
	}{
		{"light", State{EntityID: "light.kitchen", State: "on", Attributes: map[string]any{
			"friendly_name": "Kitchen", "brightness": 128.0, "color_mode": "color_temp", "color_temp_kelvin": 3000,
			"supported_color_modes": []any{"color_temp", "hs"}, "device_class": "dimmer", "effect": "rainbow",
		}}, "light", platform.State{ID: "light.kitchen", Available: true, Readings: map[string]platform.Reading{
			"state": text("on"), "brightness": num(128.0 * 100 / 255), "color_mode": text("color_temp"), "color_temp_kelvin": num(3000),
			"class": text("dimmer"),
		}, Caps: map[string]platform.ActionCap{"read": {}, "turn_on": {}, "turn_off": {}, "set": {Modes: []string{"color_temp", "hs"}}}}},
		{"light off: null attributes are unknown readings", State{EntityID: "light.kitchen", State: "off", Attributes: map[string]any{
			"brightness": nil, "color_mode": nil,
		}}, "light", platform.State{ID: "light.kitchen", Available: true, Readings: map[string]platform.Reading{
			"state": text("off"), "brightness": unknown, "color_mode": unknown,
		}}},
		{"climate: temperatures carry the unit", State{EntityID: "climate.living", State: "heat_cool", Attributes: map[string]any{
			"hvac_action": "heating", "current_temperature": 20.5, "temperature": 21.0, "target_temp_low": 19, "target_temp_high": int64(23),
			"min_temp": 7.0, "max_temp": 35.0, "hvac_modes": []any{"off", "heat"}, "preset_mode": "eco",
		}}, "climate", platform.State{ID: "climate.living", Available: true, Readings: map[string]platform.Reading{
			"state": text("heat_cool"), "action": text("heating"), "current_temperature": celsius(20.5), "setpoint": celsius(21),
			"setpoint_low": celsius(19), "setpoint_high": celsius(23), "min_setpoint": celsius(7), "max_setpoint": celsius(35),
		}, Caps: map[string]platform.ActionCap{"read": {}, "set_temperature": {}, "set_mode": {Modes: []string{"off", "heat"}}}}},
		{"climate: an unknown temperature keeps the unit", State{EntityID: "climate.x", State: "off", Attributes: map[string]any{
			"temperature": nil, "hvac_action": nil,
		}}, "climate", platform.State{ID: "climate.x", Available: true, Readings: map[string]platform.Reading{
			"state": text("off"), "setpoint": {Quality: platform.QualityUnknown, Unit: "°C"}, "action": unknown,
		}}},
		// The class of a cover comes from the registry (TestTheClassOfACoverComesFromTheRegistry).
		{"cover: no class from the state", State{EntityID: "cover.blinds", State: "open", Attributes: map[string]any{"current_position": 60.0, "current_tilt_position": 20.0, "device_class": "blind"}},
			"cover", platform.State{ID: "cover.blinds", Available: true, Readings: map[string]platform.Reading{
				"state": text("open"), "position": num(60)}}},
		{"gate", State{EntityID: "cover.garage", State: "closed", Attributes: map[string]any{"current_position": 0.0}},
			"gate", platform.State{ID: "cover.garage", Available: true, Readings: map[string]platform.Reading{"state": text("closed"), "position": num(0)}}},
		{"media", State{EntityID: "media_player.tv", State: "playing", Attributes: map[string]any{"volume_level": 0.3, "is_volume_muted": false, "media_title": "x"}},
			"media", platform.State{ID: "media_player.tv", Available: true, Readings: map[string]platform.Reading{
				"state": text("playing"), "volume": num(0.3 * 100), "muted": flag(false)}}},
		{"sensor: the unit with the state", State{EntityID: "sensor.t", State: "21.5", Attributes: map[string]any{"unit_of_measurement": "°C", "device_class": "temperature"}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{
				"state": {Value: platform.Value{Kind: platform.KindText, Text: "21.5"}, Quality: platform.QualityReported, Unit: "°C"},
				"class": text("temperature")}}},
		{"sensor unknown keeps the unit", State{EntityID: "sensor.t", State: "unknown", Attributes: map[string]any{"unit_of_measurement": "°C"}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{
				"state": {Quality: platform.QualityUnknown, Unit: "°C"}}}},
		{"sensor unavailable keeps the unit", State{EntityID: "sensor.t", State: "unavailable", Attributes: map[string]any{"unit_of_measurement": "W"}},
			"sensor", platform.State{ID: "sensor.t", Readings: map[string]platform.Reading{
				"state": {Quality: platform.QualityUnknown, Unit: "W"}}}},
		{"sensor: a unit that is no string is none", State{EntityID: "sensor.t", State: "1", Attributes: map[string]any{"unit_of_measurement": 5.0}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{"state": text("1")}}},
		{"sensor: a unit too long for the contract is none, the state stays", State{EntityID: "sensor.t", State: "1",
			Attributes: map[string]any{"unit_of_measurement": strings.Repeat("u", platform.MaxUnitBytes+1)}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{"state": text("1")}}},
		{"sensor: a unit with a control character is none", State{EntityID: "sensor.t", State: "1",
			Attributes: map[string]any{"unit_of_measurement": "k\u0007W"}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{"state": text("1")}}},
		{"sensor: a unit with a bidirectional override is none", State{EntityID: "sensor.t", State: "1",
			Attributes: map[string]any{"unit_of_measurement": "\u202ekW"}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{"state": text("1")}}},
		{"sensor: a unit of invalid UTF-8 is none", State{EntityID: "sensor.t", State: "1",
			Attributes: map[string]any{"unit_of_measurement": "k\xffW"}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{"state": text("1")}}},
		{"sensor: a unit as long as the contract allows stays", State{EntityID: "sensor.t", State: "1",
			Attributes: map[string]any{"unit_of_measurement": strings.Repeat("u", platform.MaxUnitBytes)}},
			"sensor", platform.State{ID: "sensor.t", Available: true, Readings: map[string]platform.Reading{
				"state": {Value: platform.Value{Kind: platform.KindText, Text: "1"}, Quality: platform.QualityReported, Unit: strings.Repeat("u", platform.MaxUnitBytes)}}}},
		{"switch unavailable", State{EntityID: "switch.pump", State: "unavailable"},
			"switch", platform.State{ID: "switch.pump", Readings: map[string]platform.Reading{"state": unknown}}},
		{"switch unknown", State{EntityID: "switch.pump", State: "unknown"},
			"switch", platform.State{ID: "switch.pump", Available: true, Readings: map[string]platform.Reading{"state": unknown}}},
		{"assumed state", State{EntityID: "switch.rf", State: "on", Attributes: map[string]any{"assumed_state": true}},
			"switch", platform.State{ID: "switch.rf", Available: true, Readings: map[string]platform.Reading{
				"state": {Value: platform.Value{Kind: platform.KindText, Text: "on"}, Quality: platform.QualityAssumed}}}},
		{"assumed_state no bool", State{EntityID: "switch.rf", State: "on", Attributes: map[string]any{"assumed_state": "yes"}},
			"switch", platform.State{ID: "switch.rf", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
		{"assumed, but unknown", State{EntityID: "switch.rf", State: "unknown", Attributes: map[string]any{"assumed_state": true}},
			"switch", platform.State{ID: "switch.rf", Available: true, Readings: map[string]platform.Reading{"state": unknown}}},
		{"other: listed domain", State{EntityID: "number.wallbox", State: "16", Attributes: map[string]any{"min": 6.0}},
			"other", platform.State{ID: "number.wallbox", Available: true, Readings: map[string]platform.Reading{"state": text("16")}}},
		{"other: unlisted domain has no state", State{EntityID: "person.anna", State: "home", Attributes: map[string]any{"latitude": 52.5, "device_class": "x"}},
			"other", platform.State{ID: "person.anna", Available: true, Readings: map[string]platform.Reading{"class": text("x")}}},
		{"other: unlisted domain unavailable", State{EntityID: "update.core", State: "unavailable"},
			"other", platform.State{ID: "update.core", Readings: map[string]platform.Reading{}}},
		{"wrong JSON types give no reading", State{EntityID: "light.x", State: "on", Attributes: map[string]any{
			"brightness": "128", "color_mode": 3.0, "color_temp_kelvin": []any{1.0}, "device_class": true,
		}}, "light", platform.State{ID: "light.x", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
		{"numbers of Go and JSON", State{EntityID: "media_player.x", State: "on", Attributes: map[string]any{
			"volume_level": json.Number("0.5"), "is_volume_muted": 1.0,
		}}, "media", platform.State{ID: "media_player.x", Available: true, Readings: map[string]platform.Reading{
			"state": text("on"), "volume": num(50)}}},
		{"a JSON number that is none", State{EntityID: "media_player.x", State: "on", Attributes: map[string]any{"volume_level": json.Number("x")}},
			"media", platform.State{ID: "media_player.x", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
		{"no number beyond float64", State{EntityID: "media_player.x", State: "on", Attributes: map[string]any{"volume_level": json.Number("1e999")}},
			"media", platform.State{ID: "media_player.x", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
		{"no infinity", State{EntityID: "media_player.x", State: "on", Attributes: map[string]any{"volume_level": math.Inf(1)}},
			"media", platform.State{ID: "media_player.x", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
		{"no NaN", State{EntityID: "media_player.x", State: "on", Attributes: map[string]any{"volume_level": math.NaN()}},
			"media", platform.State{ID: "media_player.x", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := StateOf(tc.in, tc.category, "", "°C")
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("StateOf =\n%+v\nwant\n%+v", got, tc.want)
			}
		})
	}
}

// The reading "class" of a cover (cover or gate) is its class in the entity registry,
// never its state attribute (#276); every other category keeps the attribute, and the
// registry class does not reach it.
func TestTheClassOfACoverComesFromTheRegistry(t *testing.T) {
	forged := map[string]any{"device_class": "blind"}
	for _, tc := range []struct {
		id, category, registry string
		want                   *platform.Reading
	}{
		{"cover.garage", "gate", "garage", &platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "garage"}, Quality: platform.QualityReported}},
		{"cover.blinds", "cover", "shutter", &platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "shutter"}, Quality: platform.QualityReported}},
		{"cover.none", "gate", "", nil},
		{"sensor.t", "sensor", "garage", &platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "blind"}, Quality: platform.QualityReported}},
		{"light.x", "light", "", &platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "blind"}, Quality: platform.QualityReported}},
	} {
		got, ok := StateOf(State{EntityID: tc.id, State: "open", Attributes: forged}, tc.category, tc.registry, "").Readings["class"]
		switch {
		case tc.want == nil && ok:
			t.Errorf("%s: class %+v, want none", tc.id, got)
		case tc.want != nil && got != *tc.want:
			t.Errorf("%s: class %+v, want %+v", tc.id, got, *tc.want)
		}
	}
}

func TestStateOfWithoutATemperatureUnit(t *testing.T) {
	got := StateOf(State{EntityID: "climate.x", State: "heat", Attributes: map[string]any{"temperature": 20.0}}, "climate", "", "")
	if r := got.Readings["setpoint"]; r != num(20) {
		t.Errorf("setpoint %+v, want no unit", r)
	}
}

// The readings carry the vocabulary's units (#238 step 4b): a brightness from 0 to 255 and
// a volume from 0 to 1 become percent, unrounded; a position, a color temperature and the
// temperatures stay as Home Assistant reports them.
func TestStateOfConvertsToTheVocabularysUnits(t *testing.T) {
	for _, tc := range []struct {
		category, id, attribute, reading string
		value, want                      float64
	}{
		{"light", "light.x", "brightness", "brightness", 0, 0},
		{"light", "light.x", "brightness", "brightness", 102, 40},
		{"light", "light.x", "brightness", "brightness", 255, 100},
		{"light", "light.x", "brightness", "brightness", 1, 100.0 / 255},
		{"light", "light.x", "color_temp_kelvin", "color_temp_kelvin", 2700, 2700},
		{"media", "media_player.x", "volume_level", "volume", 0, 0},
		{"media", "media_player.x", "volume_level", "volume", 0.33, 33.00000000000000},
		{"media", "media_player.x", "volume_level", "volume", 1, 100},
		{"cover", "cover.x", "current_position", "position", 60, 60},
		{"climate", "climate.x", "temperature", "setpoint", 21.5, 21.5},
	} {
		got := StateOf(State{EntityID: tc.id, State: "on", Attributes: map[string]any{tc.attribute: tc.value}}, tc.category, "", "").Readings[tc.reading]
		if got.Value.Kind != platform.KindNumber || math.Abs(got.Value.Number-tc.want) > 1e-12 {
			t.Errorf("%s %v: reading %s = %+v, want %v", tc.attribute, tc.value, tc.reading, got, tc.want)
		}
	}
	// Outside Home Assistant's scale the number is converted all the same, and the platform
	// takes it: the core shows it as out of range (null) or rounds it into the range. Too
	// large for a float64 once converted, there is no reading.
	for _, tc := range []struct {
		category, id, attribute, reading string
		value, want                      float64
	}{
		{"light", "light.x", "brightness", "brightness", -1, -100.0 / 255},
		{"light", "light.x", "brightness", "brightness", 300, 30000.0 / 255},
		{"media", "media_player.x", "volume_level", "volume", -0.5, -50},
		{"media", "media_player.x", "volume_level", "volume", 2, 200},
	} {
		st := StateOf(State{EntityID: tc.id, State: "on", Attributes: map[string]any{tc.attribute: tc.value}}, tc.category, "", "")
		checked, _, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{st}},
			func(string) (string, bool) { return tc.category, true }, nil)
		got := checked.States[0].Readings[tc.reading]
		if err != nil || got.Value.Kind != platform.KindNumber || math.Abs(got.Value.Number-tc.want) > 1e-12 {
			t.Errorf("%s %v: checked reading %s = %+v (%v), want %v", tc.attribute, tc.value, tc.reading, got, err, tc.want)
		}
	}
	for _, tc := range []struct{ category, id, attribute, reading string }{
		{"light", "light.x", "brightness", "brightness"},
		{"media", "media_player.x", "volume_level", "volume"},
	} {
		st := StateOf(State{EntityID: tc.id, State: "on", Attributes: map[string]any{tc.attribute: 1e307}}, tc.category, "", "")
		if got, ok := st.Readings[tc.reading]; ok {
			t.Errorf("%s 1e307: reading %s = %+v, want none", tc.attribute, tc.reading, got)
		}
	}
	// A reading nobody knows stays one, unconverted.
	if got := StateOf(State{EntityID: "light.x", State: "off", Attributes: map[string]any{"brightness": nil}}, "light", "", "").Readings["brightness"]; got != unknown {
		t.Errorf("null brightness = %+v, want a reading nobody knows", got)
	}
}

func TestCapsOf(t *testing.T) {
	all := func(actions ...string) map[string]platform.ActionCap {
		out := map[string]platform.ActionCap{}
		for _, a := range actions {
			out[a] = platform.ActionCap{}
		}
		return out
	}
	with := func(caps map[string]platform.ActionCap, action string, modes ...string) map[string]platform.ActionCap {
		if modes == nil {
			modes = []string{}
		}
		caps[action] = platform.ActionCap{Modes: modes}
		return caps
	}
	for _, tc := range []struct {
		name     string
		category string
		attrs    map[string]any
		want     map[string]platform.ActionCap
	}{
		{"nothing reported", "lock", map[string]any{"friendly_name": "Door"}, nil},
		{"features not a number", "lock", map[string]any{"supported_features": "1"}, nil},
		{"features negative", "lock", map[string]any{"supported_features": -1.0}, nil},
		{"features beyond uint32", "lock", map[string]any{"supported_features": float64(math.MaxUint32) + 1}, nil},
		{"features at the largest uint32", "lock", map[string]any{"supported_features": float64(math.MaxUint32)}, all("read", "lock", "unlock", "open")},
		{"features not whole", "lock", map[string]any{"supported_features": 1.5}, nil},
		{"lock without open", "lock", map[string]any{"supported_features": 0.0}, all("read", "lock", "unlock")},
		{"lock with open", "lock", map[string]any{"supported_features": 1}, all("read", "lock", "unlock", "open")},
		{"cover open and position", "cover", map[string]any{"supported_features": 5.0}, all("read", "open", "set_position")},
		{"cover all", "cover", map[string]any{"supported_features": 15.0}, all("read", "open", "close", "stop", "set_position")},
		{"gate close only", "gate", map[string]any{"supported_features": 2.0}, all("read", "close")},
		{"media", "media", map[string]any{"supported_features": float64(1 | 4 | 16384)}, all("read", "pause", "set_volume", "play")},
		{"media none", "media", map[string]any{"supported_features": 0.0}, all("read")},
		{"switch has no caps", "switch", map[string]any{"supported_features": 0.0}, nil},
		{"sensor has no caps", "sensor", map[string]any{"supported_features": 0.0}, nil},
		{"alarm modes in order", "alarm", map[string]any{"supported_features": float64(1 | 2 | 4 | 16 | 32)},
			with(all("read", "disarm"), "arm", "home", "away", "night", "vacation", "custom_bypass")},
		{"alarm away", "alarm", map[string]any{"supported_features": 2.0}, with(all("read", "disarm"), "arm", "away")},
		{"alarm trigger only cannot arm", "alarm", map[string]any{"supported_features": 8.0}, all("read", "disarm")},
		{"alarm without features", "alarm", map[string]any{}, nil},
		{"light modes as reported", "light", map[string]any{"supported_color_modes": []any{"hs", "color_temp", 3.0, "hs", "on off", ""}},
			with(all("read", "turn_on", "turn_off"), "set", "hs", "color_temp")},
		{"light empty modes", "light", map[string]any{"supported_color_modes": []any{}}, with(all("read", "turn_on", "turn_off"), "set")},
		{"light modes not a list", "light", map[string]any{"supported_color_modes": "hs"}, nil},
		{"light with features, no modes", "light", map[string]any{"supported_features": 44.0}, all("read", "turn_on", "turn_off", "set")},
		{"climate single", "climate", map[string]any{"supported_features": 1.0}, with(all("read", "set_mode"), "set_temperature", "setpoint")},
		{"climate range", "climate", map[string]any{"supported_features": 2.0}, with(all("read", "set_mode"), "set_temperature", "setpoint_range")},
		{"climate both", "climate", map[string]any{"supported_features": 3.0}, with(all("read", "set_mode"), "set_temperature", "setpoint", "setpoint_range")},
		{"climate neither", "climate", map[string]any{"supported_features": 0.0}, all("read", "set_mode")},
		{"climate modes only", "climate", map[string]any{"hvac_modes": []any{"off", "heat", "heat"}}, with(all("read", "set_temperature"), "set_mode", "off", "heat")},
		{"climate no modes", "climate", map[string]any{"hvac_modes": []any{}, "supported_features": 0.0}, with(all("read"), "set_mode")},
		{"climate modes not a list", "climate", map[string]any{"hvac_modes": map[string]any{}}, nil},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := capsOf(tc.category, tc.attrs)
			if !reflect.DeepEqual(got, tc.want) {
				t.Errorf("capsOf = %+v, want %+v", got, tc.want)
			}
		})
	}
}

// StateOf gives only what platform.CheckStates keeps for a valid state of Home Assistant.
func TestStateOfPassesTheChecks(t *testing.T) {
	v := testVocabulary{}
	for _, category := range []string{"light", "climate", "cover", "gate", "lock", "alarm", "media", "sensor", "switch", "other"} {
		st := StateOf(State{EntityID: "x.y", State: "on", Attributes: map[string]any{
			"supported_features": 65535.0, "supported_color_modes": []any{"hs"}, "hvac_modes": []any{"heat"}, "device_class": "c",
			"brightness": 1.0, "color_mode": "hs", "color_temp_kelvin": 2000.0, "hvac_action": "idle", "current_temperature": 1.0,
			"temperature": 1.0, "target_temp_low": 1.0, "target_temp_high": 2.0, "min_temp": 1.0, "max_temp": 2.0,
			"current_position": 3.0, "volume_level": 0.1, "is_volume_muted": true, "unit_of_measurement": "W",
		}}, category, "c", "°C")
		out, rejected, err := platform.CheckStates(platform.StateUpdate{States: []platform.State{st}},
			func(string) (string, bool) { return category, true }, v)
		if err != nil || len(rejected) != 0 || !reflect.DeepEqual(out.States[0], st) {
			t.Errorf("%s: CheckStates = %+v, %v, %v; sent %+v", category, out.States, rejected, err, st)
		}
	}
}

// testVocabulary has the actions of capActions in every category.
type testVocabulary struct{}

func (testVocabulary) Category(string) bool { return true }

func (testVocabulary) Action(category, action string) bool {
	for _, a := range capActions[category] {
		if a == action {
			return true
		}
	}
	return false
}
