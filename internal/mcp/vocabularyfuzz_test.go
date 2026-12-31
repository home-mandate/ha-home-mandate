// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The core's plan and command against the service call the core made before commands
// (oldcall_test.go). commandOf says which command stands for an old call; the adapter
// makes exactly that call of it (hass.FuzzCommandCalls, with the same commandOf and the
// same inputs), so that both together do what the core did alone.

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
// with the same parameters of the evaluation and the same fingerprint, and the command
// stands for exactly the old service call. color_temp_kelvin is evaluated now
// and was not (S4-F1); heat_cool is auto in the fingerprint now and was heat_cool (S4-F2).
func equivalence(t *testing.T, category, action string, params map[string]any, unit string, modes []string) string {
	t.Helper()
	newParams, ok := asNew(category, action, params, unit, modes)
	if !ok {
		return ""
	}
	entity := fuzzEntities[category]
	old, oldErr := oldPlanFor(entity, category, action, params, unit, modes)
	target := platform.Target{ID: entity, Identity: "reg-1", Category: category}
	plan, err := PlanFor(target, capsOf(category, action, modes), action, newParams, unit, time.Now().Add(time.Minute))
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
	return sameCommand(plan.Command, old.call, target, action, unit)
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

// sameCommand compares the command with the one that stands for the old call.
func sameCommand(c platform.Command, old oldServiceCall, target platform.Target, action, unit string) string {
	if err := platform.CheckCommand(c, oldVocabularyOf{}, time.Now()); err != nil {
		return "invalid command: " + err.Error()
	}
	if want := commandOf(old, target, action, unit); !reflect.DeepEqual(
		platform.Command{Target: c.Target, Action: c.Action, Params: c.Params}, want) {
		return fmt.Sprintf("commands %+v, want %+v for the call before", c, want)
	}
	return ""
}

// commandOf is the command that stands for the service call old, made for action on target:
// each value under its name in the vocabulary (oldCommandNames), a number as the whole
// number of its steps, heat_cool as auto, and the arming mode, which ends the service. A
// copy of commandOf in internal/hass; nothing here may change.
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
		if unit == fahrenheit && n.fahrenheit != "" {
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
// with the same parameters of the evaluation and the same fingerprint, and the command
// stands for exactly the service call the core made before (S4-F1). It replaces
// FuzzCommandEquivalence, which sent the old names to the core now.
func FuzzVocabularyParams(f *testing.F) {
	actions := equivalenceActions()
	units := []string{"°C", fahrenheit, "", "K"}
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

// planOf is the core's plan of a request by the names of the vocabulary on a thermostat
// with modes.
func planOf(t *testing.T, category, action string, params map[string]any, unit string, modes []string) Plan {
	t.Helper()
	target := platform.Target{ID: fuzzEntities[category], Identity: "reg-1", Category: category}
	plan, err := PlanFor(target, capsOf(category, action, modes), action, params, unit, time.Now().Add(time.Minute))
	if err != nil {
		t.Fatalf("%s %s %v: %v", category, action, params, err)
	}
	return plan
}

// The requests FuzzVocabularyParams leaves out (S4-F2): auto on a thermostat that offers
// heat_cool is taken now, and the adapter makes heat_cool of it (the same test in
// internal/hass), also where it offers auto too (until home-mandate/spec#263); it was auto,
// or refused without auto. heat_cool is auto in the fingerprint now: a
// repeat of a heat_cool request from before the update is a new request.
func TestAutoOnAThermostatWithHeatCool(t *testing.T) {
	for _, modes := range [][]string{{"heat_cool"}, {"heat_cool", "auto"}, {"off", "heat_cool", "auto", "heat"}} {
		if got := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", modes).Command.Params["mode"].Text; got != "auto" {
			t.Errorf("auto on %v commands %q", modes, got)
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
		if got := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", modes).Command.Params["mode"].Text; got != "auto" {
			t.Errorf("auto on %v commands %q", modes, got)
		}
	}
	plan := planOf(t, "climate", "set_mode", map[string]any{"mode": "auto"}, "°C", []string{"heat_cool"})
	old, err := oldPlanFor("climate.hall", "climate", "set_mode", map[string]any{"hvac_mode": "heat_cool"}, "°C", []string{"heat_cool"})
	if err != nil || old.fingerprint == plan.Fingerprint {
		t.Errorf("heat_cool before: %q, %v; now %q: want another fingerprint", old.fingerprint, err, plan.Fingerprint)
	}
}

// The oracle compares what it should: a request taken before and now has the same
// fingerprint, evaluation and command, and a changed one tells.
func TestTheOracleSeesADifference(t *testing.T) {
	cases := []struct {
		category, action string
		params           map[string]any
		unit             string
	}{
		{"light", "set", map[string]any{"brightness_pct": json.Number("40")}, "°C"},
		{"climate", "set_temperature", map[string]any{"temperature": json.Number("21.5")}, fahrenheit},
		{"climate", "set_temperature", map[string]any{"target_temp_low": json.Number("18"), "target_temp_high": json.Number("22.25")}, "°C"},
		{"media", "set_volume", map[string]any{"volume_level": json.Number("0.33")}, ""},
		{"alarm", "arm", map[string]any{"mode": "night"}, "°C"},
		{"cover", "set_position", map[string]any{"position": json.Number("50")}, "°C"},
	}
	for _, c := range cases {
		if diff := equivalence(t, c.category, c.action, c.params, c.unit, nil); diff != "" {
			t.Errorf("%s %s %v: %s", c.category, c.action, c.params, diff)
		}
		old, err := oldPlanFor(fuzzEntities[c.category], c.category, c.action, c.params, c.unit, nil)
		newParams, _ := asNew(c.category, c.action, c.params, c.unit, nil)
		plan := planOf(t, c.category, c.action, newParams, c.unit, nil)
		if err != nil || old.fingerprint == "" || old.fingerprint != plan.Fingerprint || len(plan.Parameters) == 0 {
			t.Errorf("%s %s %v: before %q, %v; now %q, %v", c.category, c.action, c.params, old.fingerprint, err, plan.Fingerprint, plan.Parameters)
		}
	}
	// The same request with another value is another command: the oracle tells.
	lamp := platform.Target{ID: "light.kitchen", Identity: "reg-1", Category: "light"}
	if diff := sameCommand(platform.Command{ID: "cmd_x", Target: lamp, Action: "set", Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 41}},
		Deadline: time.Now().Add(time.Minute)}, oldServiceCall{Domain: "light", Service: "turn_on", EntityID: "light.kitchen", Data: map[string]any{"brightness_pct": 40}},
		lamp, "set", "°C"); diff == "" {
		t.Error("another brightness is the same command")
	}
	// The classes an agent is refused with are the ones of before, by their text.
	if got := errors.Join(errInvalidParams, errNotSupported, errTemperatureUnitUnknown).Error(); got != "invalid_params\nnot_supported\ntemperature_unit_unknown" {
		t.Errorf("classes %q", got)
	}
	if diff := sameEvaluation(map[string]evaluator.Value{"brightness": evaluator.IntegerValue(40)},
		map[string]evaluator.Value{"brightness": evaluator.IntegerValue(41)}, nil); diff == "" {
		t.Error("another evaluation is the same")
	}
}
