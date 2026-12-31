// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/mcp"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// The core's command and the adapter's mapping together against the call before them
// (oldcall_test.go): this package is the one that may import both, as serve wires them.

// equivalenceEntities is an entity of each category, of the domain Home Assistant gives it.
var equivalenceEntities = map[string]string{
	"light": "light.kitchen", "switch": "switch.pump", "climate": "climate.hall", "cover": "cover.blinds", "gate": "cover.garage",
	"lock": "lock.front", "alarm": "alarm_control_panel.home", "camera": "camera.porch", "media": "media_player.radio",
	"sensor": "sensor.x", "scene": "scene.evening", "script": "script.wake", "other": "number.wallbox",
}

// recordedCall records the service call the adapter makes and does nothing.
type recordedCall struct{ calls []hass.ServiceCall }

func (r *recordedCall) CallService(_ context.Context, call hass.ServiceCall) error {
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

// wire is a service call as the client sends it: no data is empty data.
func wire(domain, service, entityID string, data map[string]any) hass.ServiceCall {
	if data == nil {
		data = map[string]any{}
	}
	return hass.ServiceCall{Domain: domain, Service: service, EntityID: entityID, Data: data}
}

// errorClass is the code an error starts with: what the agent is told before the colon.
func errorClass(err error) string {
	class, _, _ := strings.Cut(err.Error(), ":")
	return class
}

// caps are the caps of a thermostat with modes for set_mode, the only caps the oracle
// varies; nil for any other action or unknown modes.
func capsOf(category, action string, modes []string) map[string]platform.ActionCap {
	if category != "climate" || action != "set_mode" || modes == nil {
		return nil
	}
	return map[string]platform.ActionCap{"set_mode": {Modes: modes}}
}

// equivalence compares, for one request of an agent by the names before (#238 step 4), the
// old core with the core now given the same request by the names of the vocabulary (asNew):
// "" if they agree, else what differs. They agree if they refuse alike, or take the request
// with the same parameters of the evaluation and the same fingerprint, and the command the
// adapter carries out is exactly the old service call. color_temp_kelvin is evaluated now
// and was not (S4-F1); heat_cool is auto in the fingerprint now and was heat_cool (S4-F2).
func equivalence(t *testing.T, category, action string, params map[string]any, unit string, modes []string) string {
	t.Helper()
	newParams, ok := asNew(category, action, params, unit, modes)
	if !ok {
		return ""
	}
	entity := equivalenceEntities[category]
	old, oldErr := oldPlanFor(entity, category, action, params, unit, modes)
	target := platform.Target{ID: entity, Identity: "reg-1", Category: category}
	plan, err := mcp.PlanFor(target, capsOf(category, action, modes), action, newParams, unit, time.Now().Add(time.Minute))
	switch {
	case oldErr != nil && err == nil:
		return "accepted " + fmt.Sprint(newParams) + ", refused before: " + oldErr.Error()
	case oldErr == nil && err != nil:
		return "refused " + fmt.Sprint(newParams) + ", accepted before: " + err.Error()
	case oldErr != nil:
		if errorClass(oldErr) != errorClass(err) {
			return "refused with " + err.Error() + ", before " + oldErr.Error()
		}
		return ""
	}
	if diff := sameEvaluation(old.parameters, plan.Parameters, params); diff != "" {
		return diff
	}
	if hvac, _ := params["hvac_mode"].(string); hvac != "heat_cool" && plan.Fingerprint != old.fingerprint {
		return "fingerprint " + plan.Fingerprint + ", before " + old.fingerprint
	}
	return sameCall(t, plan.Command, old.call, entity, category, unit, modes)
}

// sameEvaluation compares the parameters of the evaluation: color_temp_kelvin is new among
// them, as the agent gave it.
func sameEvaluation(old, now map[string]evaluator.Value, params map[string]any) string {
	now = maps.Clone(now)
	if k, ok := now["color_temp_kelvin"]; ok {
		n, isInteger := k.AsInteger()
		if want, _ := oldExactSteps(params["color_temp_kelvin"], 1); !isInteger || n != want {
			return fmt.Sprintf("color_temp_kelvin evaluated as %v", k)
		}
		delete(now, "color_temp_kelvin")
		if len(now) == 0 {
			now = nil
		}
	}
	if !reflect.DeepEqual(old, now) {
		return fmt.Sprintf("evaluates %v, before %v", now, old)
	}
	return ""
}

// sameCall carries out the command by the adapter and compares its service call with the
// old one.
func sameCall(t *testing.T, c platform.Command, old oldServiceCall, entity, category, unit string, modes []string) string {
	t.Helper()
	if err := platform.CheckCommand(c, oldVocabularyOf{}, time.Now()); err != nil {
		return "invalid command: " + err.Error()
	}
	rec := &recordedCall{}
	e := hass.NewExecutor(hass.ExecutorConfig{Calls: rec, Resources: oneResource{entity, category, "reg-1", modes},
		TemperatureUnit: func() string { return unit }})
	r := e.Execute(t.Context(), c)
	if r.Outcome != platform.OutcomeDone || len(rec.calls) != 1 {
		return "the adapter answered " + string(r.Outcome) + ": " + r.Detail
	}
	got := rec.calls[0]
	got = wire(got.Domain, got.Service, got.EntityID, got.Data)
	want := wire(old.Domain, old.Service, old.EntityID, old.Data)
	if !reflect.DeepEqual(got, want) {
		gotJSON, _ := json.Marshal(got)
		wantJSON, _ := json.Marshal(want)
		return "sends " + string(gotJSON) + ", before " + string(wantJSON)
	}
	return ""
}

// oldVocabularyOf is the old vocabulary's categories and actions for CheckCommand.
type oldVocabularyOf struct{}

func (oldVocabularyOf) Category(category string) bool { _, ok := oldVocabulary[category]; return ok }

func (oldVocabularyOf) Action(category, action string) bool {
	_, ok := oldVocabulary[category][action]
	return ok
}

// equivalenceActions are every category and action of the old vocabulary, in a fixed
// order.
func equivalenceActions() [][2]string {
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

// FuzzVocabularyParams: every request of an agent by the names before (#238 step 4), sent
// by the names and in the units of the vocabulary (asNew), is taken or refused as before,
// with the same parameters of the evaluation and the same fingerprint, and the adapter
// makes exactly the service call the core made before (S4-F1). It replaces
// FuzzCommandEquivalence, which sent the old names to the core now.
func FuzzVocabularyParams(f *testing.F) {
	actions := equivalenceActions()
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
		unit := units[int(unitIndex)%len(units)]
		if diff := equivalence(t, category, action, params, unit, modesOf(modeMask)); diff != "" {
			t.Fatalf("%s %s %s in %q, modes %v: %s", category, action, data, unit, modesOf(modeMask), diff)
		}
	})
}

// planOf is the core's plan of a request by the names of the vocabulary, and the service
// call the adapter makes of its command on a thermostat with modes.
func planOf(t *testing.T, category, action string, params map[string]any, unit string, modes []string) (mcp.Plan, hass.ServiceCall) {
	t.Helper()
	entity := equivalenceEntities[category]
	target := platform.Target{ID: entity, Identity: "reg-1", Category: category}
	plan, err := mcp.PlanFor(target, capsOf(category, action, modes), action, params, unit, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("%s %s %v: %v", category, action, params, err)
	}
	rec := &recordedCall{}
	e := hass.NewExecutor(hass.ExecutorConfig{Calls: rec, Resources: oneResource{entity, category, "reg-1", modes},
		TemperatureUnit: func() string { return unit }})
	if r := e.Execute(t.Context(), plan.Command); r.Outcome != platform.OutcomeDone || len(rec.calls) != 1 {
		t.Fatalf("the adapter answered %s: %s", r.Outcome, r.Detail)
	}
	return plan, rec.calls[0]
}

// The requests FuzzVocabularyParams leaves out (S4-F2): auto on a thermostat that offers
// heat_cool is heat_cool now, also where it offers auto too (until home-mandate/spec#263),
// and was auto, or refused without auto. heat_cool is auto in the fingerprint now: a
// repeat of a heat_cool request from before the update is a new request.
func TestAutoOnAThermostatWithHeatCool(t *testing.T) {
	for _, modes := range [][]string{{"heat_cool"}, {"heat_cool", "auto"}, {"off", "heat_cool", "auto", "heat"}} {
		_, call := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", modes)
		if call.Service != "set_hvac_mode" || call.Data["hvac_mode"] != "heat_cool" {
			t.Errorf("auto on %v sends %+v, want heat_cool", modes, call)
		}
		old, err := oldPlanFor("climate.hall", "climate", "set_mode", map[string]any{"hvac_mode": "auto"}, "°C", modes)
		if slices.Contains(modes, "auto") && (err != nil || old.call.Data["hvac_mode"] != "auto") {
			t.Errorf("auto on %v before: %+v, %v; want auto", modes, old.call, err)
		}
		if !slices.Contains(modes, "auto") && err == nil {
			t.Errorf("auto on %v before = %+v, want not_supported", modes, old.call)
		}
	}
	for _, modes := range [][]string{nil, {"auto"}, {"off", "auto"}} {
		if _, call := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", modes); call.Data["hvac_mode"] != "auto" {
			t.Errorf("auto on %v sends %+v, want auto", modes, call)
		}
	}
	plan, _ := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", []string{"heat_cool"})
	old, err := oldPlanFor("climate.hall", "climate", "set_mode", map[string]any{"hvac_mode": "heat_cool"}, "°C", []string{"heat_cool"})
	if err != nil || old.fingerprint == plan.Fingerprint {
		t.Errorf("heat_cool before: %q, %v; now %q: want another fingerprint", old.fingerprint, err, plan.Fingerprint)
	}
}

// The oracle compares what it should: a request taken before and now has the same
// fingerprint, evaluation and call, and a changed one tells.
func TestTheOracleSeesADifference(t *testing.T) {
	cases := []struct {
		category, action string
		params           map[string]any
		unit             string
	}{
		{"light", "set", map[string]any{"brightness_pct": json.Number("40")}, "°C"},
		{"climate", "set_temperature", map[string]any{"temperature": json.Number("21.5")}, oldFahrenheit},
		{"climate", "set_temperature", map[string]any{"target_temp_low": json.Number("18"), "target_temp_high": json.Number("22.25")}, "°C"},
		{"media", "set_volume", map[string]any{"volume_level": json.Number("0.33")}, ""},
		{"alarm", "arm", map[string]any{"mode": "night"}, "°C"},
		{"cover", "set_position", map[string]any{"position": json.Number("50")}, "°C"},
	}
	for _, c := range cases {
		if diff := equivalence(t, c.category, c.action, c.params, c.unit, nil); diff != "" {
			t.Errorf("%s %s %v: %s", c.category, c.action, c.params, diff)
		}
		old, err := oldPlanFor(equivalenceEntities[c.category], c.category, c.action, c.params, c.unit, nil)
		newParams, _ := asNew(c.category, c.action, c.params, c.unit, nil)
		plan, _ := planOf(t, c.category, c.action, newParams, c.unit, nil)
		if err != nil || old.fingerprint == "" || old.fingerprint != plan.Fingerprint || len(plan.Parameters) == 0 {
			t.Errorf("%s %s %v: before %q, %v; now %q, %v", c.category, c.action, c.params, old.fingerprint, err, plan.Fingerprint, plan.Parameters)
		}
	}
	// The same request with another value is another call: the oracle tells.
	if diff := sameCall(t, platform.Command{ID: "cmd_x", Target: platform.Target{ID: "light.kitchen", Identity: "reg-1", Category: "light"},
		Action: "set", Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 41}}, Deadline: time.Now().Add(time.Minute)},
		oldServiceCall{Domain: "light", Service: "turn_on", EntityID: "light.kitchen", Data: map[string]any{"brightness_pct": 40}},
		"light.kitchen", "light", "°C", nil); diff == "" {
		t.Error("another brightness is the same call")
	}
	if diff := sameEvaluation(map[string]evaluator.Value{"brightness": evaluator.IntegerValue(40)},
		map[string]evaluator.Value{"brightness": evaluator.IntegerValue(41)}, nil); diff == "" {
		t.Error("another evaluation is the same")
	}
}
