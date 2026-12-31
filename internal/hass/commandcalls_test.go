// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The executor against the service call the core made before commands (oldcall_test.go).
// commandOf says which command stands for an old call; the core makes exactly that command
// of the same request (mcp.FuzzVocabularyParams, with the same commandOf and the same
// inputs), so that both together do what the core did alone.

// callEntities is an entity of each category, of the domain Home Assistant gives it.
var callEntities = map[string]string{
	"light": "light.kitchen", "switch": "switch.pump", "climate": "climate.hall", "cover": "cover.blinds", "gate": "cover.garage",
	"lock": "lock.front", "alarm": "alarm_control_panel.home", "camera": "camera.porch", "media": "media_player.radio",
	"sensor": "sensor.x", "scene": "scene.evening", "script": "script.wake", "other": "number.wallbox",
}

// recordedCall records the service calls the executor makes and does nothing.
type recordedCall struct{ calls []ServiceCall }

func (r *recordedCall) CallService(_ context.Context, call ServiceCall) error {
	r.calls = append(r.calls, call)
	return nil
}

func (r *recordedCall) Connected() bool { return true }

// oneResource is the directory of one entity, with the HVAC modes of its caps (nil: they
// do not say).
type oneResource struct {
	id, category, identity string
	modes                  []string
}

func (o oneResource) Resource(id string) (string, string, bool) {
	return o.category, o.identity, id == o.id
}

func (o oneResource) Modes(id, action string) []string {
	if id != o.id || action != "set_mode" {
		return nil
	}
	return o.modes
}

// oldCommandName is the name of a parameter of an old call in a command, in a household
// that uses degrees Fahrenheit, and the steps per unit of its value (zero: a text).
type oldCommandName struct {
	name, fahrenheit string
	steps            int64
}

// oldCommandNames: category => action => parameter of the service data; the same table as
// in internal/mcp.
var oldCommandNames = map[string]map[string]map[string]oldCommandName{
	"light": {"set": {
		"brightness_pct":    {name: "brightness", steps: 1},
		"color_temp_kelvin": {name: "color_temp_kelvin", steps: 1},
	}},
	"climate": {
		"set_temperature": {
			"temperature":      {name: "temperature", fahrenheit: "temperature_f", steps: 100},
			"target_temp_low":  {name: "temperature_low", fahrenheit: "temperature_low_f", steps: 100},
			"target_temp_high": {name: "temperature_high", fahrenheit: "temperature_high_f", steps: 100},
		},
		"set_mode": {"hvac_mode": {name: "mode"}},
	},
	"cover": {"set_position": {"position": {name: "position", steps: 1}}},
	"alarm": {"arm": {"mode": {name: "mode"}}},
	"media": {"set_volume": {"volume_level": {name: "volume", steps: 100}}},
}

// commandOf is the command that stands for the service call old, made for action on target:
// each value under its name in the vocabulary (oldCommandNames), a number as the whole
// number of its steps, heat_cool as auto, and the arming mode, which ends the service. A
// copy of commandOf in internal/mcp; nothing here may change.
func commandOf(old oldServiceCall, target platform.Target, action, unit string) platform.Command {
	c := platform.Command{Target: target, Action: action}
	data := old.Data
	if mode, ok := strings.CutPrefix(old.Service, "alarm_arm_"); ok {
		data = map[string]any{"mode": mode}
	}
	for agentName, value := range data {
		if c.Params == nil {
			c.Params = map[string]platform.Value{}
		}
		n := oldCommandNames[target.Category][action][agentName]
		name := n.name
		if unit == oldFahrenheit && n.fahrenheit != "" {
			name = n.fahrenheit
		}
		if n.steps == 0 {
			text, _ := value.(string)
			if agentName == "hvac_mode" && text == "heat_cool" {
				text = "auto"
			}
			c.Params[name] = platform.Value{Kind: platform.KindText, Text: text}
			continue
		}
		steps, _ := oldExactSteps(value, n.steps)
		c.Params[name] = platform.Value{Kind: platform.KindNumber, Number: float64(steps)}
	}
	return c
}

// wire is a service call as the client sends it: no data is empty data.
func wire(domain, service, entityID string, data map[string]any) ServiceCall {
	if data == nil {
		data = map[string]any{}
	}
	return ServiceCall{Domain: domain, Service: service, EntityID: entityID, Data: data}
}

// carriedOut are the calls the executor makes of c on a thermostat with modes, and its
// answer.
func carriedOut(ctx context.Context, c platform.Command, unit string, modes []string) ([]ServiceCall, platform.Result) {
	rec := &recordedCall{}
	e := NewExecutor(ExecutorConfig{Calls: rec, Resources: oneResource{c.Target.ID, c.Target.Category, c.Target.Identity, modes},
		TemperatureUnit: func() string { return unit }})
	c.ID, c.Deadline = "cmd_x", time.Now().Add(time.Minute)
	r := e.Execute(ctx, c)
	return rec.calls, r
}

// sameCall carries out c and compares its service call with the old one: "" if they are
// the same, else what differs.
func sameCall(ctx context.Context, c platform.Command, old oldServiceCall, unit string, modes []string) string {
	calls, r := carriedOut(ctx, c, unit, modes)
	if r.Outcome != platform.OutcomeDone || len(calls) != 1 {
		return "the adapter answered " + string(r.Outcome) + ": " + r.Detail
	}
	got := wire(calls[0].Domain, calls[0].Service, calls[0].EntityID, calls[0].Data)
	want := wire(old.Domain, old.Service, old.EntityID, old.Data)
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		return "sends " + string(gotJSON) + ", before " + string(wantJSON)
	}
	return ""
}

// hasCommand tells whether the old call has a command that stands for it on a thermostat
// with modes (nil: unknown): not for an HVAC mode the thermostat does not offer, which the
// core refuses, nor where auto means heat_cool now (S4-F2, TestAutoOnAThermostatWithHeatCool),
// nor for heat_cool where the adapter does not know that it is offered.
func hasCommand(old oldServiceCall, modes []string) bool {
	mode, isMode := old.Data["hvac_mode"].(string)
	switch {
	case !isMode:
		return true
	case mode == "auto":
		return !slices.Contains(modes, "heat_cool") && (modes == nil || slices.Contains(modes, "auto"))
	case mode == "heat_cool":
		return slices.Contains(modes, "heat_cool")
	}
	return modes == nil || slices.Contains(modes, mode)
}

// callActions are every category and action of the old vocabulary, in a fixed order.
func callActions() [][2]string {
	var out [][2]string
	for _, c := range slices.Sorted(maps.Keys(oldVocabulary)) {
		for _, a := range slices.Sorted(maps.Keys(oldVocabulary[c])) {
			out = append(out, [2]string{c, a})
		}
	}
	return out
}

// hvacModes are the HVAC modes of Home Assistant a thermostat may offer.
var hvacModes = []string{"off", "heat", "cool", "heat_cool", "auto", "dry", "fan_only"}

// modesOf are the HVAC modes of a thermostat picked by mask: nil for 0 (the caps do not
// say), else those whose bit is set, maybe none.
func modesOf(mask uint8) []string {
	if mask == 0 {
		return nil
	}
	modes := []string{}
	for i, m := range hvacModes {
		if mask&(1<<i) != 0 {
			modes = append(modes, m)
		}
	}
	return modes
}

// FuzzCommandCalls: of the command that stands for a request the core took before (#238
// step 4), the executor makes exactly the service call the core made then (S4-F1). The
// inputs are those of mcp.FuzzVocabularyParams, which proves that the core makes this
// command of the request.
func FuzzCommandCalls(f *testing.F) {
	actions := callActions()
	units := []string{"°C", oldFahrenheit, "", "K"}
	for _, seed := range []string{
		`{}`, `null`, `{"brightness_pct":40}`, `{"brightness_pct":40.0,"color_temp_kelvin":2700}`, `{"brightness_pct":0}`,
		`{"brightness_pct":100}`, `{"brightness_pct":1e2}`, `{"color_temp_kelvin":6500}`, `{"temperature":21.5}`,
		`{"temperature":-50}`, `{"temperature":212}`, `{"temperature":21.555}`, `{"target_temp_low":18,"target_temp_high":22}`,
		`{"target_temp_low":18}`, `{"temperature":20,"target_temp_low":18,"target_temp_high":22}`, `{"hvac_mode":"heat_cool"}`,
		`{"hvac_mode":"auto"}`, `{"hvac_mode":"off"}`, `{"hvac_mode":"dry"}`, `{"mode":"night"}`, `{"mode":"custom_bypass"}`,
		`{"mode":"disarmed"}`, `{"volume_level":0.4}`, `{"volume_level":1}`, `{"volume_level":0.005}`, `{"position":0}`,
		`{"position":100}`, `{"position":50.5}`, `{"position":"50"}`, `{"entity_id":"light.x"}`, `{"x":1}`,
		`{"temperature":9007199254740993}`, `{"hue":10}`, `{"temperature":"21"}`, `{"volume_level":1e-2}`,
	} {
		for i := range actions {
			for u := range units {
				f.Add(uint8(i), uint8(u), uint8(0), "", []byte(seed))
			}
		}
	}
	for _, mask := range []uint8{0b0000001, 0b0001000, 0b0010000, 0b0011000, 0b1111111, 0b10000000} {
		f.Add(uint8(slices.Index(actions, [2]string{"climate", "set_mode"})), uint8(0), mask, "", []byte(`{"hvac_mode":"heat_cool"}`))
		f.Add(uint8(slices.Index(actions, [2]string{"climate", "set_mode"})), uint8(0), mask, "", []byte(`{"hvac_mode":"auto"}`))
	}
	f.Add(uint8(0), uint8(0), uint8(0), "turn_on_all", []byte(`{}`))
	f.Fuzz(func(t *testing.T, which, unitIndex, modeMask uint8, otherAction string, data []byte) {
		ca := actions[int(which)%len(actions)]
		category, action := ca[0], ca[1]
		if otherAction != "" {
			action = otherAction
		}
		var params map[string]any
		dec := json.NewDecoder(bytes.NewReader(data))
		dec.UseNumber()
		if dec.Decode(&params) != nil {
			return
		}
		unit, modes := units[int(unitIndex)%len(units)], modesOf(modeMask)
		if category == "climate" && action == "set_temperature" && unit != "°C" && unit != oldFahrenheit {
			return // refused by the core: it knows no unit for the value
		}
		old, err := oldBuildCall(callEntities[category], category, action, params, unit)
		if err != nil || !hasCommand(old, modes) {
			return
		}
		target := platform.Target{ID: callEntities[category], Identity: "reg-1", Category: category}
		if diff := sameCall(t.Context(), commandOf(old, target, action, unit), old, unit, modes); diff != "" {
			t.Fatalf("%s %s %s in %q, modes %v: %s", category, action, data, unit, modes, diff)
		}
	})
}

// auto on a thermostat that offers heat_cool is heat_cool (S4-F2), also where it offers auto
// too (until home-mandate/spec#263), and auto anywhere else.
func TestAutoOnAThermostatWithHeatCool(t *testing.T) {
	auto := platform.Command{Target: platform.Target{ID: "climate.hall", Identity: "reg-1", Category: "climate"}, Action: "set_mode",
		Params: map[string]platform.Value{"mode": {Kind: platform.KindText, Text: "auto"}}}
	for _, tc := range []struct {
		modes []string
		want  string
	}{
		{[]string{"heat_cool"}, "heat_cool"}, {[]string{"heat_cool", "auto"}, "heat_cool"}, {[]string{"off", "heat_cool", "auto", "heat"}, "heat_cool"},
		{nil, "auto"}, {[]string{"auto"}, "auto"}, {[]string{"off", "auto"}, "auto"},
	} {
		calls, r := carriedOut(t.Context(), auto, "°C", tc.modes)
		if len(calls) != 1 || calls[0].Service != "set_hvac_mode" || calls[0].Data["hvac_mode"] != tc.want {
			t.Errorf("auto on %v sends %+v (%+v), want %s", tc.modes, calls, r, tc.want)
		}
	}
}

// The oracle compares what it should: the command of an old call makes it, one with another
// value does not.
func TestTheOracleSeesADifference(t *testing.T) {
	for _, c := range []struct {
		category, action string
		params           map[string]any
		unit             string
		data             map[string]any
	}{
		{"light", "set", map[string]any{"brightness_pct": json.Number("40")}, "°C", map[string]any{"brightness_pct": 40}},
		{"climate", "set_temperature", map[string]any{"temperature": json.Number("21.5")}, oldFahrenheit, map[string]any{"temperature": 21.5}},
		{"climate", "set_temperature", map[string]any{"target_temp_low": json.Number("18"), "target_temp_high": json.Number("22.25")}, "°C",
			map[string]any{"target_temp_low": 18.0, "target_temp_high": 22.25}},
		{"media", "set_volume", map[string]any{"volume_level": json.Number("0.33")}, "", map[string]any{"volume_level": 0.33}},
		{"alarm", "arm", map[string]any{"mode": "night"}, "°C", nil},
		{"cover", "set_position", map[string]any{"position": json.Number("50")}, "°C", map[string]any{"position": 50}},
	} {
		entity := callEntities[c.category]
		old, err := oldBuildCall(entity, c.category, c.action, c.params, c.unit)
		if err != nil || !reflect.DeepEqual(old.Data, c.data) {
			t.Fatalf("%s %s %v before: %+v, %v", c.category, c.action, c.params, old, err)
		}
		command := commandOf(old, platform.Target{ID: entity, Identity: "reg-1", Category: c.category}, c.action, c.unit)
		if diff := sameCall(t.Context(), command, old, c.unit, nil); diff != "" {
			t.Errorf("%s %s %v: %s", c.category, c.action, c.params, diff)
		}
	}
	lamp := platform.Command{Target: platform.Target{ID: "light.kitchen", Identity: "reg-1", Category: "light"},
		Action: "set", Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 41}}}
	if diff := sameCall(t.Context(), lamp, oldServiceCall{Domain: "light", Service: "turn_on", EntityID: "light.kitchen", Data: map[string]any{"brightness_pct": 40}}, "°C", nil); diff == "" {
		t.Error("another brightness is the same call")
	}
}
