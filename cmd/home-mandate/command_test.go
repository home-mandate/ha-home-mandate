// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"maps"
	"reflect"
	"slices"
	"testing"
	"time"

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

// oneResource is the directory of one entity.
type oneResource struct{ id, category, identity string }

func (o oneResource) Resource(id string) (string, string, bool) {
	return o.category, o.identity, id == o.id
}

// wire is a service call as the client sends it: no data is empty data.
func wire(domain, service, entityID string, data map[string]any) hass.ServiceCall {
	if data == nil {
		data = map[string]any{}
	}
	return hass.ServiceCall{Domain: domain, Service: service, EntityID: entityID, Data: data}
}

// equivalence compares, for one request of an agent, the old call with the call the core's
// command makes through the adapter; "" if they agree, else what differs.
func equivalence(t *testing.T, category, action string, params map[string]any, unit string) string {
	t.Helper()
	entity := equivalenceEntities[category]
	old, oldErr := oldBuildCall(entity, category, action, params, unit)
	target := platform.Target{ID: entity, Identity: "reg-1", Category: category}
	c, err := mcp.CommandFor(target, action, params, unit, time.Now().Add(time.Minute))
	switch {
	case oldErr != nil && err == nil:
		return "accepted, refused before: " + oldErr.Error()
	case oldErr == nil && err != nil:
		return "refused, accepted before: " + err.Error()
	case oldErr != nil:
		if len(params) <= 1 && oldErr.Error() != err.Error() {
			// With more parameters both name the first wrong one in a map's random order.
			return "refused with " + err.Error() + ", before " + oldErr.Error()
		}
		return ""
	}
	if err := platform.CheckCommand(c, oldVocabularyOf{}, time.Now()); err != nil {
		return "invalid command: " + err.Error()
	}
	rec := &recordedCall{}
	e := hass.NewExecutor(hass.ExecutorConfig{Calls: rec, Resources: oneResource{entity, category, "reg-1"},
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

// FuzzCommandEquivalence: for every request of an agent, the core's command carried out by
// the adapter makes exactly the service call the core made before, and the core refuses
// exactly what it refused before, with the same error.
func FuzzCommandEquivalence(f *testing.F) {
	actions := equivalenceActions()
	units := []string{"°C", oldFahrenheit, "", "K"}
	for _, seed := range []string{
		`{}`, `null`, `{"brightness_pct":40}`, `{"brightness_pct":40.0,"color_temp_kelvin":2700}`, `{"brightness_pct":0}`,
		`{"brightness_pct":100}`, `{"brightness_pct":1e2}`, `{"color_temp_kelvin":6500}`, `{"temperature":21.5}`,
		`{"temperature":-50}`, `{"temperature":212}`, `{"temperature":21.555}`, `{"target_temp_low":18,"target_temp_high":22}`,
		`{"target_temp_low":18}`, `{"temperature":20,"target_temp_low":18,"target_temp_high":22}`, `{"hvac_mode":"heat_cool"}`,
		`{"hvac_mode":"off"}`, `{"hvac_mode":"dry"}`, `{"mode":"night"}`, `{"mode":"custom_bypass"}`, `{"mode":"disarmed"}`,
		`{"volume_level":0.4}`, `{"volume_level":1}`, `{"volume_level":0.005}`, `{"position":0}`, `{"position":100}`,
		`{"position":50.5}`, `{"position":"50"}`, `{"entity_id":"light.x"}`, `{"x":1}`, `{"temperature":9007199254740993}`,
	} {
		for i := range actions {
			for u := range units {
				f.Add(uint8(i), uint8(u), "", []byte(seed))
			}
		}
	}
	f.Add(uint8(0), uint8(0), "turn_on_all", []byte(`{}`))
	f.Fuzz(func(t *testing.T, which, unitIndex uint8, otherAction string, data []byte) {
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
		if diff := equivalence(t, category, action, params, unit); diff != "" {
			t.Fatalf("%s %s %s in %q: %s", category, action, data, unit, diff)
		}
	})
}
