// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// freshSyncDiff describes how r's catalog differs from a catalog that loads src in one
// full sync through the adapter; empty if not at all. Critical marks and unresolved
// renames are not in Home Assistant, so a fresh catalog could not know them: it reads
// them from the catalog's marks and aliases, and the rest of every device is compared as
// well.
func freshSyncDiff(tb testing.TB, r *rig, src hass.DirectorySource) (string, error) {
	r.c.mu.RLock()
	marks, aliases := r.c.marks, r.c.aliases
	r.c.mu.RUnlock()
	fresh := connected(tb, src)
	fresh.c.marks, fresh.c.aliases = marks, aliases
	if err := fresh.refresh(); err != nil {
		return "", err
	}
	return catalogDiff(r.c, fresh.c), nil
}

// unseenDiff is freshSyncDiff, except that a device may be missing whose entity is not
// in the catalog's directory yet: the adapter has asked for the fetch that brings it,
// and until then it is denied; and the names may differ: a new name comes with the fetch
// the adapter asked for, and decides nothing. Everything else the catalog offers must
// match.
func unseenDiff(tb testing.TB, r *rig, src hass.DirectorySource) (string, error) {
	r.c.mu.RLock()
	marks, aliases := r.c.marks, r.c.aliases
	seen := make(map[string]bool, len(r.c.dir))
	for id := range r.c.dir {
		seen[id] = true
	}
	r.c.mu.RUnlock()
	fresh := connected(tb, src)
	fresh.c.marks, fresh.c.aliases = marks, aliases
	if err := fresh.refresh(); err != nil {
		return "", err
	}
	return devicesDiff(r.c, fresh.c, func(id string) bool { return !seen[id] }), nil
}

// catalogDiff lists the devices and areas in which got differs from want.
func catalogDiff(got, want *Catalog) string {
	return devicesDiff(got, want, nil)
}

// devicesDiff is catalogDiff, but with mayMiss set a device of want for which it holds
// may be missing in got, and so may an area only such devices are in; got may also keep
// an area no device of it is in (its devices were removed since the snapshot). The next
// fetch brings both up to date.
func devicesDiff(got, want *Catalog, mayMiss func(id string) bool) string {
	gotDevices, wantDevices := devicesByID(got.All()), devicesByID(want.All())
	ids := slices.Sorted(maps.Keys(gotDevices))
	for id := range wantDevices {
		if _, ok := gotDevices[id]; !ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var diffs []string
	// Areas that only missed devices are in (an area the registry does not list exists
	// through its devices) may be missing as well.
	onlyMissed := map[string]bool{}
	for id, w := range wantDevices {
		if _, gok := gotDevices[id]; !gok && mayMiss != nil && mayMiss(id) {
			for _, a := range w.Areas {
				onlyMissed[a] = true
			}
		}
	}
	for _, d := range got.All() {
		for _, a := range d.Areas {
			delete(onlyMissed, a)
		}
	}
	for _, id := range ids {
		g, gok := gotDevices[id]
		w, wok := wantDevices[id]
		switch {
		case !gok && mayMiss != nil && mayMiss(id):
		case !gok:
			diffs = append(diffs, fmt.Sprintf("%s missing, want %+v", id, w))
		case !wok:
			diffs = append(diffs, fmt.Sprintf("%s not in a fresh sync: %+v", id, g))
		case mayMiss != nil && !reflect.DeepEqual(unnamed(g), unnamed(w)), mayMiss == nil && !reflect.DeepEqual(g, w):
			diffs = append(diffs, fmt.Sprintf("%s = %+v\n\twant %+v", id, g, w))
		}
	}
	gotAreas, wantAreas := got.Areas(), want.Areas()
	if mayMiss != nil {
		inGot := map[string]bool{}
		for _, d := range got.All() {
			for _, a := range d.Areas {
				inGot[a] = true
			}
		}
		has := func(areas []Area, id string) bool {
			return slices.ContainsFunc(areas, func(a Area) bool { return a.ID == id })
		}
		wantAreas = slices.DeleteFunc(wantAreas, func(a Area) bool { return onlyMissed[a.ID] && !has(gotAreas, a.ID) })
		gotAreas = slices.DeleteFunc(gotAreas, func(a Area) bool { return !inGot[a.ID] && !has(want.Areas(), a.ID) })
	}
	if g, w := gotAreas, wantAreas; !slices.Equal(g, w) {
		diffs = append(diffs, fmt.Sprintf("areas = %+v\n\twant %+v", g, w))
	}
	return strings.Join(diffs, "\n")
}

// unnamed is d without its name.
func unnamed(d Device) Device {
	d.Name = ""
	return d
}

func devicesByID(devices []Device) map[string]Device {
	out := make(map[string]Device, len(devices))
	for _, d := range devices {
		out[d.EntityID] = d
	}
	return out
}

// withState returns a copy of states in which s replaces the state of its entity or is
// added. Copies, never changes in place: a refresh may still hold the old slice.
func withState(states []hass.State, s hass.State) []hass.State {
	out := slices.Clone(states)
	for i := range out {
		if out[i].EntityID == s.EntityID {
			out[i] = s
			return out
		}
	}
	return append(out, s)
}

// withoutState returns a copy of states without the state of id.
func withoutState(states []hass.State, id string) []hass.State {
	return slices.DeleteFunc(slices.Clone(states), func(s hass.State) bool { return s.EntityID == id })
}

// stateOf returns the state of id in states.
func stateOf(states []hass.State, id string) (hass.State, bool) {
	i := slices.IndexFunc(states, func(s hass.State) bool { return s.EntityID == id })
	if i < 0 {
		return hass.State{}, false
	}
	return states[i], true
}

// withEntry returns a copy of entries in which fn changed the entry of id.
func withEntry(entries []hass.EntityEntry, id string, fn func(*hass.EntityEntry)) []hass.EntityEntry {
	out := slices.Clone(entries)
	for i := range out {
		if out[i].EntityID == id {
			fn(&out[i])
		}
	}
	return out
}

// withDeviceArea returns a copy of devices in which device id is in area.
func withDeviceArea(devices []hass.Device, id, area string) []hass.Device {
	out := slices.Clone(devices)
	for i := range out {
		if out[i].ID == id {
			out[i].AreaID = area
		}
	}
	return out
}

func stateChanged(t testing.TB, s hass.State) hass.Event {
	t.Helper()
	return event(t, "state_changed", map[string]any{"entity_id": s.EntityID, "new_state": s})
}

func stateRemoved(t testing.TB, id string) hass.Event {
	t.Helper()
	return event(t, "state_changed", map[string]any{"entity_id": id, "new_state": nil})
}

// registeredHouse is house() with registry IDs, so that renames keep them, and with
// areas on floors.
func registeredHouse() *fakeSource {
	src := house()
	for i := range src.entities {
		src.entities[i].ID = "reg-" + src.entities[i].EntityID
	}
	src.areas = []hass.Area{{AreaID: "kitchen", Name: "Küche", FloorID: "ground"}, {AreaID: "hallway", Name: "Flur", FloorID: "ground"},
		{AreaID: "porch", Name: "Veranda"}, {AreaID: "garden", Name: "Garten"}}
	src.floors = []hass.Floor{{FloorID: "ground", Name: "Erdgeschoss"}}
	return src
}

// How the gateway brings the catalog up to date after a step of Home Assistant.
const (
	eventsOnly       = iota // the events apply; a change of the directory among them is fetched
	refreshAfterward        // a registry event requests a fetch, Run performs it
	reconnect               // the connection was lost and made again: a fetch on connect
)

// A catalog kept current by events must offer what a fresh full sync of the same Home
// Assistant offers, at every point it is ready: otherwise a decision depends on the
// history of events instead of on the household as it is.
func TestReplayedEventsMatchAFreshSync(t *testing.T) {
	src := registeredHouse()
	r := connected(t, src)
	r.c.SetAliases(newTestAliases())
	r.c.SetMarks(holdingMarks{"lock.front_door": true})
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name   string
		change func(*fakeSource)
		events func(*testing.T) []hass.Event
		sync   int
	}{{
		name: "states change",
		change: func(f *fakeSource) {
			f.states = withState(f.states, state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen", "brightness": 200.0}))
			f.states = withState(f.states, state("sensor.temperature", "22.0", map[string]any{"unit_of_measurement": "°C"}))
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{
				stateChanged(t, state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen", "brightness": 200.0})),
				stateChanged(t, state("sensor.temperature", "22.0", map[string]any{"unit_of_measurement": "°C"})),
			}
		},
	}, {
		name: "a new entity appears on a device",
		change: func(f *fakeSource) {
			f.entities = append(slices.Clone(f.entities), hass.EntityEntry{ID: "reg-light.hallway", EntityID: "light.hallway", DeviceID: "d-lock"})
			f.states = withState(f.states, state("light.hallway", "off", nil))
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{
				event(t, "entity_registry_updated", map[string]any{"action": "create", "entity_id": "light.hallway"}),
				stateChanged(t, state("light.hallway", "off", nil)),
			}
		},
		sync: refreshAfterward,
	}, {
		name:   "an entity without a registry entry is removed",
		change: func(f *fakeSource) { f.states = withoutState(f.states, "switch.pool_pump") },
		events: func(t *testing.T) []hass.Event { return []hass.Event{stateRemoved(t, "switch.pool_pump")} },
	}, {
		name: "a registered entity is deleted",
		change: func(f *fakeSource) {
			f.entities = slices.DeleteFunc(slices.Clone(f.entities), func(e hass.EntityEntry) bool { return e.EntityID == "camera.porch" })
			f.states = withoutState(f.states, "camera.porch")
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{
				event(t, "entity_registry_updated", map[string]any{"action": "remove", "entity_id": "camera.porch"}),
				stateRemoved(t, "camera.porch"),
			}
		},
		sync: refreshAfterward,
	}, {
		name: "two entities are renamed, their registry IDs kept",
		change: func(f *fakeSource) {
			for old, renamed := range map[string]string{"light.kitchen": "light.kitchen_ceiling", "lock.front_door": "lock.front_door_main"} {
				f.entities = withEntry(f.entities, old, func(e *hass.EntityEntry) { e.EntityID = renamed })
				s, _ := stateOf(f.states, old)
				s.EntityID = renamed
				f.states = withState(withoutState(f.states, old), s)
			}
		},
		events: func(t *testing.T) []hass.Event {
			var events []hass.Event
			for _, rename := range []Rename{{Old: "light.kitchen", New: "light.kitchen_ceiling"}, {Old: "lock.front_door", New: "lock.front_door_main"}} {
				s, _ := stateOf(src.states, rename.New)
				events = append(events,
					event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": rename.New,
						"old_entity_id": rename.Old, "changes": map[string]any{"entity_id": rename.Old}}),
					stateRemoved(t, rename.Old), stateChanged(t, s))
			}
			return events
		},
		sync: refreshAfterward,
	}, {
		name: "an entity moves to another area",
		change: func(f *fakeSource) {
			f.entities = withEntry(f.entities, "light.hallway", func(e *hass.EntityEntry) { e.AreaID = "kitchen" })
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.hallway",
				"changes": map[string]any{"area_id": nil}})}
		},
		sync: refreshAfterward,
	}, {
		name:   "a device moves to another area",
		change: func(f *fakeSource) { f.devices = withDeviceArea(f.devices, "d-lock", "garden") },
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{event(t, "device_registry_updated", map[string]any{"action": "update", "device_id": "d-lock",
				"changes": map[string]any{"area_id": "hallway"}})}
		},
		sync: refreshAfterward,
	}, {
		name: "an area moves to a new floor",
		change: func(f *fakeSource) {
			f.floors = append(slices.Clone(f.floors), hass.Floor{FloorID: "upstairs", Name: "Obergeschoss"})
			f.areas = slices.Clone(f.areas)
			f.areas[3].FloorID = "upstairs"
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{
				event(t, "floor_registry_updated", map[string]any{"action": "create", "floor_id": "upstairs"}),
				event(t, "area_registry_updated", map[string]any{"action": "update", "area_id": "garden"}),
			}
		},
		sync: refreshAfterward,
	}, {
		name: "an entity is disabled",
		change: func(f *fakeSource) {
			f.entities = withEntry(f.entities, "light.kitchen_ceiling", func(e *hass.EntityEntry) { e.DisabledBy = "user" })
			f.states = withoutState(f.states, "light.kitchen_ceiling")
		},
		events: func(t *testing.T) []hass.Event {
			return []hass.Event{
				event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.kitchen_ceiling",
					"changes": map[string]any{"disabled_by": nil}}),
				stateRemoved(t, "light.kitchen_ceiling"),
			}
		},
		sync: refreshAfterward,
	}, {
		name: "states change and an entity is renamed while disconnected",
		change: func(f *fakeSource) {
			f.states = withState(f.states, state("climate.living_room", "off", nil))
			f.states = withoutState(f.states, "media_player.tv")
			f.entities = withEntry(f.entities, "lock.front_door_main", func(e *hass.EntityEntry) { e.EntityID = "lock.entrance" })
			s, _ := stateOf(f.states, "lock.front_door_main")
			s.EntityID = "lock.entrance"
			f.states = withState(withoutState(f.states, "lock.front_door_main"), s)
		},
		events: func(*testing.T) []hass.Event { return nil },
		sync:   reconnect,
	}}
	for _, step := range steps {
		if step.sync == reconnect {
			r.dir.Disconnected()
		}
		src.set(step.change)
		r.handle(step.events(t)...)
		switch step.sync {
		case refreshAfterward:
			if r.c.Ready() {
				t.Fatalf("%s: ready before the refresh of a registry change", step.name)
			}
		case reconnect:
			r.dir.Reconnected(context.Background())
			if r.c.Ready() {
				t.Fatalf("%s: ready after a reconnect", step.name)
			}
		}
		if !r.c.Ready() { // Run performs the refresh that was requested
			if err := r.refresh(); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		if !r.c.Ready() {
			t.Fatalf("%s: not ready", step.name)
		}
		diff, err := freshSyncDiff(t, r, src)
		if err != nil {
			t.Fatal(err)
		}
		if diff != "" {
			t.Errorf("%s: replayed catalog differs from a fresh sync:\n%s", step.name, diff)
		}
	}

	// The comparison is not vacuous: the end state is the one the steps describe.
	c := r.c
	if d, ok := c.Lookup("lock.entrance"); !ok || !d.Critical || !slices.Contains(d.Formers, "lock.front_door_main") ||
		!slices.Equal(d.Areas, []string{"garden", "floor:upstairs"}) {
		t.Errorf("lock.entrance = %+v, %v; want critical, renamed from lock.front_door_main, in the garden upstairs", d, ok)
	}
	if d, ok := c.Lookup("light.hallway"); !ok || !slices.Equal(d.Areas, []string{"kitchen", "floor:ground"}) {
		t.Errorf("light.hallway = %+v, %v; want it in the kitchen on the ground floor", d, ok)
	}
	if d, ok := c.Lookup("climate.living_room"); !ok || stateText(d) != "off" {
		t.Errorf("climate.living_room = %+v, %v; want the state changed while disconnected", d, ok)
	}
	for _, id := range []string{"light.kitchen", "light.kitchen_ceiling", "switch.pool_pump", "camera.porch", "media_player.tv", "lock.front_door"} {
		if d, ok := c.Lookup(id); ok {
			t.Errorf("%s still found: %+v", id, d)
		}
	}
}

// refreshDuring runs a refresh of r on src and calls during while it fetches: the states
// are read, the registries are not yet.
func refreshDuring(r *rig, src blockingSource, during func()) error {
	done := make(chan error, 1)
	go func() { done <- r.refresh() }()
	<-src.entered
	during()
	src.release <- struct{}{}
	return <-done
}

// Events that arrive while the refresh of a registry change fetches must not be lost or
// overwritten by the older snapshot, and a registry change among them needs one more
// refresh: afterwards the catalog is what a fresh sync gives.
func TestEventsDuringARegistryRefreshMatchAFreshSync(t *testing.T) {
	src := blockingSource{fakeSource: registeredHouse(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	if err := refreshDuring(r, src, func() {}); err != nil {
		t.Fatal(err)
	}

	src.set(func(f *fakeSource) { f.devices = withDeviceArea(f.devices, "d-lock", "garden") })
	r.handle(event(t, "device_registry_updated", map[string]any{"action": "update", "device_id": "d-lock"}))
	err := refreshDuring(r, src, func() {
		on := state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen"})
		fan := state("fan.attic", "on", nil)
		src.set(func(f *fakeSource) {
			f.states = withoutState(withState(withState(f.states, on), fan), "switch.pool_pump")
			f.entities = withEntry(f.entities, "light.kitchen", func(e *hass.EntityEntry) { e.AreaID = "hallway" })
		})
		r.handle(stateChanged(t, on), stateChanged(t, fan), stateRemoved(t, "switch.pool_pump"),
			event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.kitchen"}))
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Fatal("ready although the registry changed during the refresh")
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" {
		t.Errorf("light.kitchen = %+v; want the event on top of the older read", d)
	}
	if err := refreshDuring(r, src, func() {}); err != nil || !r.c.Ready() {
		t.Fatalf("after the next refresh: err %v, ready %v", err, r.c.Ready())
	}
	diff, err := freshSyncDiff(t, r, src.fakeSource)
	if err != nil {
		t.Fatal(err)
	}
	if diff != "" {
		t.Errorf("catalog differs from a fresh sync:\n%s", diff)
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" || !slices.Equal(d.Areas, []string{"hallway", "floor:ground"}) {
		t.Errorf("light.kitchen = %+v; want on, in the hallway", d)
	}
}

// A state_changed event that does not decode, even if its new_state does, whose
// new_state is missing or for another entity, is malformed and may stand for a change the
// catalog missed: it is dropped, and the catalog is not ready until a refresh has read
// Home Assistant again.
func TestAMalformedStateEventInvalidatesTheCatalog(t *testing.T) {
	for name, data := range map[string]string{
		"no new_state":        `{"entity_id":"light.kitchen"}`,
		"unparseable":         `{`,
		"not an object":       `[]`,
		"entity_id no string": `{"entity_id":7,"new_state":null}`,
		"decodable new_state": `{"entity_id":7,"new_state":{"entity_id":"","state":"on"}}`,
		"new_state no object": `{"entity_id":"light.kitchen","new_state":"on"}`,
		"state no string":     `{"entity_id":"light.kitchen","new_state":{"entity_id":"light.kitchen","state":5}}`,
		"other entity":        `{"entity_id":"light.kitchen","new_state":{"entity_id":"light.hallway","state":"on"}}`,
	} {
		t.Run(name, func(t *testing.T) {
			src := house()
			r := loaded(t, src)
			if !r.c.Ready() {
				t.Fatal("not ready after loading")
			}
			r.handle(hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(data)})
			if d, ok := r.c.Lookup("light.kitchen"); !ok || stateText(d) != "off" {
				t.Errorf("light.kitchen = %+v, %v; want it unchanged", d, ok)
			}
			if _, ok := r.c.Lookup("light.hallway"); ok {
				t.Error("the event for another entity was applied")
			}
			if _, ok := r.c.Lookup(""); ok {
				t.Error("the new_state of an event that does not decode was applied")
			}
			if r.c.Ready() {
				t.Error("ready after a malformed state event")
			}
			if err := r.refresh(); err != nil || !r.c.Ready() {
				t.Fatalf("after the refresh: err %v, ready %v", err, r.c.Ready())
			}
			if diff, err := freshSyncDiff(t, r, src); err != nil || diff != "" {
				t.Errorf("catalog differs from a fresh sync: diff %q, err %v", diff, err)
			}
		})
	}
}

// new_state null removes the entity at once; the directory follows with the next
// snapshot. The removal changes no decision (an entity without a state is denied), so
// the catalog stays ready.
func TestAStateEventWithNullNewStateRemovesTheEntity(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.handle(stateRemoved(t, "light.kitchen"))
	if d, ok := r.c.Lookup("light.kitchen"); ok || !r.c.Ready() {
		t.Errorf("light.kitchen = %+v, %v, ready %v; want removed, ready", d, ok, r.c.Ready())
	}
	src.states = withoutState(src.states, "light.kitchen")
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	if diff, err := freshSyncDiff(t, r, src); err != nil || diff != "" {
		t.Errorf("catalog differs from a fresh sync: diff %q, err %v", diff, err)
	}
}

// A removed garage door that comes back with the class of a blind in its state stays a
// gate, before and after the next snapshot: the class comes from the registry (#276).
func TestARemovedEntityBackWithAnotherClass(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.handle(stateRemoved(t, "cover.garage_door"))
	r.handle(stateChanged(t, state("cover.garage_door", "closed", map[string]any{"device_class": "blind"})))
	if d, _ := r.c.Lookup("cover.garage_door"); !r.c.Ready() || d.Category != "gate" {
		t.Errorf("back as %+v, ready %v; want the gate", d, r.c.Ready())
	}
	src.states = withState(withoutState(src.states, "cover.garage_door"),
		state("cover.garage_door", "closed", map[string]any{"device_class": "blind"}))
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v, ready %v", err, r.c.Ready())
	}
	if d, _ := r.c.Lookup("cover.garage_door"); d.Category != "gate" {
		t.Errorf("lowered by the snapshot: %+v", d)
	}
}

// After a lost connection, events may be missing: the catalog must not be ready until a
// refresh has read Home Assistant after it. A connection lost while a refresh fetches
// counts like a registry change: that refresh no longer makes the catalog ready, the next
// one after the reconnect does.
func TestADisconnectDuringARefreshKeepsTheCatalogNotReady(t *testing.T) {
	src := blockingSource{fakeSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	err := refreshDuring(r, src, func() {
		r.dir.Disconnected()
		// While disconnected the light turns on; the event is lost.
		src.set(func(f *fakeSource) { f.states = withState(f.states, state("light.kitchen", "on", nil)) })
		r.dir.Reconnected(context.Background())
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready on the states fetched before the disconnect")
	}
	if err := refreshDuring(r, src, func() {}); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); !r.c.Ready() || stateText(d) != "on" {
		t.Errorf("after the next refresh: ready %v, light.kitchen %q; want ready, on", r.c.Ready(), stateText(d))
	}
}

// Reconnected runs once the subscriptions of a new connection are confirmed. A refresh
// that started before that (a retry or the periodic one, right after the connection came
// up) may have fetched states without the events that follow: it must not make the
// catalog ready.
func TestReconnectedDuringARefreshKeepsTheCatalogNotReady(t *testing.T) {
	src := blockingSource{fakeSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	if err := refreshDuring(r, src, func() { r.dir.Reconnected(context.Background()) }); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready on states fetched before the subscriptions were confirmed")
	}
}

// From a lost connection until the next one's subscriptions are confirmed, no refresh
// makes the catalog ready: a retry or the periodic refresh that starts in between reads
// Home Assistant while events are still missing. After Reconnected the next refresh does.
func TestNoRefreshBetweenDisconnectedAndReconnectedMakesTheCatalogReady(t *testing.T) {
	r := loaded(t, house())
	if !r.c.Ready() {
		t.Fatal("not ready")
	}
	r.dir.Disconnected()
	if r.c.Ready() {
		t.Error("ready after Disconnected")
	}
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("a refresh between Disconnected and Reconnected made the catalog ready")
	}
	r.dir.Reconnected(context.Background())
	if r.c.Ready() {
		t.Error("ready after Reconnected before a refresh")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after Reconnected: ready %v, %v", r.c.Ready(), err)
	}
}

// A new catalog has no connection yet whose subscriptions are confirmed: a refresh before
// the first Reconnected (one triggered by an early registry event, say) does not make it
// ready, the first refresh after it does.
func TestANewCatalogIsNotReadyBeforeItsFirstConnection(t *testing.T) {
	r := newRig(t, house())
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready before the first connection's subscriptions were confirmed")
	}
	r.dir.Reconnected(context.Background())
	if r.c.Ready() {
		t.Error("ready after Reconnected before a refresh")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after Reconnected: ready %v, %v", r.c.Ready(), err)
	}
}

// A connection lost and made again without a refresh in between leaves the catalog not
// ready: events may be missing from the snapshot read before the loss.
func TestAReconnectRightAfterADisconnectNeedsARefresh(t *testing.T) {
	r := loaded(t, house())
	r.dir.Disconnected()
	r.dir.Reconnected(context.Background())
	if r.c.Ready() {
		t.Error("ready on the snapshot read before the connection was lost")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after Reconnected: ready %v, %v", r.c.Ready(), err)
	}
}
