// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/ha"
)

// freshSyncDiff describes how c differs from a catalog that loads src in one full sync;
// empty if not at all. Critical marks and unresolved renames are not in Home Assistant,
// so a fresh catalog could not know them: it reads them from c's marks and aliases, and
// the rest of every device is compared as well. Call it after c's refresh has taken the
// renames a fakeAliases was scripted to observe, or the fresh catalog takes them.
func freshSyncDiff(c *Catalog, src Source) (string, error) {
	c.mu.RLock()
	marks, aliases := c.marks, c.aliases
	c.mu.RUnlock()
	fresh := New(src, nil)
	fresh.marks, fresh.aliases = marks, aliases
	if err := fresh.Refresh(context.Background()); err != nil {
		return "", err
	}
	return catalogDiff(c, fresh), nil
}

// catalogDiff lists the devices and areas in which got differs from want.
func catalogDiff(got, want *Catalog) string {
	gotDevices, wantDevices := devicesByID(got.All()), devicesByID(want.All())
	ids := slices.Sorted(maps.Keys(gotDevices))
	for id := range wantDevices {
		if _, ok := gotDevices[id]; !ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	var diffs []string
	for _, id := range ids {
		g, gok := gotDevices[id]
		w, wok := wantDevices[id]
		switch {
		case !gok:
			diffs = append(diffs, fmt.Sprintf("%s missing, want %+v", id, w))
		case !wok:
			diffs = append(diffs, fmt.Sprintf("%s not in a fresh sync: %+v", id, g))
		case !reflect.DeepEqual(g, w):
			diffs = append(diffs, fmt.Sprintf("%s = %+v\n\twant %+v", id, g, w))
		}
	}
	if g, w := got.Areas(), want.Areas(); !reflect.DeepEqual(g, w) {
		diffs = append(diffs, fmt.Sprintf("areas = %+v\n\twant %+v", g, w))
	}
	return strings.Join(diffs, "\n")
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
func withState(states []ha.State, s ha.State) []ha.State {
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
func withoutState(states []ha.State, id string) []ha.State {
	return slices.DeleteFunc(slices.Clone(states), func(s ha.State) bool { return s.EntityID == id })
}

// stateOf returns the state of id in states.
func stateOf(states []ha.State, id string) (ha.State, bool) {
	i := slices.IndexFunc(states, func(s ha.State) bool { return s.EntityID == id })
	if i < 0 {
		return ha.State{}, false
	}
	return states[i], true
}

// withEntry returns a copy of entries in which fn changed the entry of id.
func withEntry(entries []ha.EntityEntry, id string, fn func(*ha.EntityEntry)) []ha.EntityEntry {
	out := slices.Clone(entries)
	for i := range out {
		if out[i].EntityID == id {
			fn(&out[i])
		}
	}
	return out
}

// withDeviceArea returns a copy of devices in which device id is in area.
func withDeviceArea(devices []ha.Device, id, area string) []ha.Device {
	out := slices.Clone(devices)
	for i := range out {
		if out[i].ID == id {
			out[i].AreaID = area
		}
	}
	return out
}

func stateChanged(t *testing.T, s ha.State) ha.Event {
	t.Helper()
	return event(t, "state_changed", map[string]any{"entity_id": s.EntityID, "new_state": s})
}

func stateRemoved(t *testing.T, id string) ha.Event {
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
	src.areas = []ha.Area{{AreaID: "kitchen", Name: "Küche", FloorID: "ground"}, {AreaID: "hallway", Name: "Flur", FloorID: "ground"},
		{AreaID: "porch", Name: "Veranda"}, {AreaID: "garden", Name: "Garten"}}
	src.floors = []ha.Floor{{FloorID: "ground", Name: "Erdgeschoss"}}
	return src
}

// How the gateway brings the catalog up to date after a step of Home Assistant.
const (
	eventsOnly       = iota // state events apply at once
	refreshAfterward        // a registry event requests a refresh, Run performs it
	reconnect               // the connection was lost: Invalidate, and a refresh on connect
)

// A catalog kept current by events must offer what a fresh full sync of the same Home
// Assistant offers, at every point it is ready: otherwise a decision depends on the
// history of events instead of on the household as it is.
func TestReplayedEventsMatchAFreshSync(t *testing.T) {
	src := registeredHouse()
	c := New(src, nil)
	aliases := &fakeAliases{}
	c.SetAliases(aliases)
	c.SetMarks(holdingMarks{"lock.front_door": true})
	if err := c.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	steps := []struct {
		name   string
		change func(*fakeSource)
		events func(*testing.T) []ha.Event
		sync   int
	}{{
		name: "states change",
		change: func(f *fakeSource) {
			f.states = withState(f.states, state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen", "brightness": 200.0}))
			f.states = withState(f.states, state("sensor.temperature", "22.0", map[string]any{"unit_of_measurement": "°C"}))
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{
				stateChanged(t, state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen", "brightness": 200.0})),
				stateChanged(t, state("sensor.temperature", "22.0", map[string]any{"unit_of_measurement": "°C"})),
			}
		},
	}, {
		name: "a new entity appears on a device",
		change: func(f *fakeSource) {
			f.entities = append(slices.Clone(f.entities), ha.EntityEntry{ID: "reg-light.hallway", EntityID: "light.hallway", DeviceID: "d-lock"})
			f.states = withState(f.states, state("light.hallway", "off", nil))
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{
				event(t, "entity_registry_updated", map[string]any{"action": "create", "entity_id": "light.hallway"}),
				stateChanged(t, state("light.hallway", "off", nil)),
			}
		},
		sync: refreshAfterward,
	}, {
		name:   "an entity without a registry entry is removed",
		change: func(f *fakeSource) { f.states = withoutState(f.states, "switch.pool_pump") },
		events: func(t *testing.T) []ha.Event { return []ha.Event{stateRemoved(t, "switch.pool_pump")} },
	}, {
		name: "a registered entity is deleted",
		change: func(f *fakeSource) {
			f.entities = slices.DeleteFunc(slices.Clone(f.entities), func(e ha.EntityEntry) bool { return e.EntityID == "camera.porch" })
			f.states = withoutState(f.states, "camera.porch")
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{
				event(t, "entity_registry_updated", map[string]any{"action": "remove", "entity_id": "camera.porch"}),
				stateRemoved(t, "camera.porch"),
			}
		},
		sync: refreshAfterward,
	}, {
		name: "two entities are renamed, their registry IDs kept",
		change: func(f *fakeSource) {
			for old, renamed := range map[string]string{"light.kitchen": "light.kitchen_ceiling", "lock.front_door": "lock.front_door_main"} {
				f.entities = withEntry(f.entities, old, func(e *ha.EntityEntry) { e.EntityID = renamed })
				s, _ := stateOf(f.states, old)
				s.EntityID = renamed
				f.states = withState(withoutState(f.states, old), s)
			}
		},
		events: func(t *testing.T) []ha.Event {
			var events []ha.Event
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
			f.entities = withEntry(f.entities, "light.hallway", func(e *ha.EntityEntry) { e.AreaID = "kitchen" })
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.hallway",
				"changes": map[string]any{"area_id": nil}})}
		},
		sync: refreshAfterward,
	}, {
		name:   "a device moves to another area",
		change: func(f *fakeSource) { f.devices = withDeviceArea(f.devices, "d-lock", "garden") },
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{event(t, "device_registry_updated", map[string]any{"action": "update", "device_id": "d-lock",
				"changes": map[string]any{"area_id": "hallway"}})}
		},
		sync: refreshAfterward,
	}, {
		name: "an area moves to a new floor",
		change: func(f *fakeSource) {
			f.floors = append(slices.Clone(f.floors), ha.Floor{FloorID: "upstairs", Name: "Obergeschoss"})
			f.areas = slices.Clone(f.areas)
			f.areas[3].FloorID = "upstairs"
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{
				event(t, "floor_registry_updated", map[string]any{"action": "create", "floor_id": "upstairs"}),
				event(t, "area_registry_updated", map[string]any{"action": "update", "area_id": "garden"}),
			}
		},
		sync: refreshAfterward,
	}, {
		name: "an entity is disabled",
		change: func(f *fakeSource) {
			f.entities = withEntry(f.entities, "light.kitchen_ceiling", func(e *ha.EntityEntry) { e.DisabledBy = "user" })
			f.states = withoutState(f.states, "light.kitchen_ceiling")
		},
		events: func(t *testing.T) []ha.Event {
			return []ha.Event{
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
			f.entities = withEntry(f.entities, "lock.front_door_main", func(e *ha.EntityEntry) { e.EntityID = "lock.entrance" })
			s, _ := stateOf(f.states, "lock.front_door_main")
			s.EntityID = "lock.entrance"
			f.states = withState(withoutState(f.states, "lock.front_door_main"), s)
			// What Renames.Observe finds by the registry ID.
			aliases.mu.Lock()
			aliases.observe = []Rename{{Old: "lock.front_door_main", New: "lock.entrance", Registry: "reg-lock.front_door"}}
			aliases.mu.Unlock()
		},
		events: func(*testing.T) []ha.Event { return nil },
		sync:   reconnect,
	}}
	for _, step := range steps {
		src.set(step.change)
		for _, e := range step.events(t) {
			c.HandleEvent(e)
		}
		switch step.sync {
		case refreshAfterward:
			if c.Ready() {
				t.Fatalf("%s: ready before the refresh of a registry change", step.name)
			}
		case reconnect:
			c.Invalidate()
			if c.Ready() {
				t.Fatalf("%s: ready after Invalidate", step.name)
			}
		}
		if step.sync != eventsOnly {
			if err := c.Refresh(context.Background()); err != nil {
				t.Fatalf("%s: %v", step.name, err)
			}
		}
		if !c.Ready() {
			t.Fatalf("%s: not ready", step.name)
		}
		diff, err := freshSyncDiff(c, src)
		if err != nil {
			t.Fatal(err)
		}
		if diff != "" {
			t.Errorf("%s: replayed catalog differs from a fresh sync:\n%s", step.name, diff)
		}
	}

	// The comparison is not vacuous: the end state is the one the steps describe.
	if d, ok := c.Lookup("lock.entrance"); !ok || !d.Critical || !slices.Contains(d.Formers, "lock.front_door_main") ||
		!slices.Equal(d.Areas, []string{"garden", "floor:upstairs"}) {
		t.Errorf("lock.entrance = %+v, %v; want critical, renamed from lock.front_door_main, in the garden upstairs", d, ok)
	}
	if d, ok := c.Lookup("light.hallway"); !ok || !slices.Equal(d.Areas, []string{"kitchen", "floor:ground"}) {
		t.Errorf("light.hallway = %+v, %v; want it in the kitchen on the ground floor", d, ok)
	}
	if d, ok := c.Lookup("climate.living_room"); !ok || d.State != "off" {
		t.Errorf("climate.living_room = %+v, %v; want the state changed while disconnected", d, ok)
	}
	for _, id := range []string{"light.kitchen", "light.kitchen_ceiling", "switch.pool_pump", "camera.porch", "media_player.tv", "lock.front_door"} {
		if d, ok := c.Lookup(id); ok {
			t.Errorf("%s still found: %+v", id, d)
		}
	}
}

// Events that arrive while the refresh of a registry change fetches must not be lost or
// overwritten by the older snapshot, and a registry change among them needs one more
// refresh: afterwards the catalog is what a fresh sync gives.
func TestEventsDuringARegistryRefreshMatchAFreshSync(t *testing.T) {
	src := blockingSource{fakeSource: registeredHouse(), entered: make(chan struct{}), release: make(chan struct{})}
	c := New(src, nil)
	refreshDuring := func(during func()) error {
		done := make(chan error, 1)
		go func() { done <- c.Refresh(context.Background()) }()
		<-src.entered // the states are fetched, the registries are not yet
		during()
		src.release <- struct{}{}
		return <-done
	}
	if err := refreshDuring(func() {}); err != nil {
		t.Fatal(err)
	}

	src.set(func(f *fakeSource) { f.devices = withDeviceArea(f.devices, "d-lock", "garden") })
	c.HandleEvent(event(t, "device_registry_updated", map[string]any{"action": "update", "device_id": "d-lock"}))
	err := refreshDuring(func() {
		on := state("light.kitchen", "on", map[string]any{"friendly_name": "Kitchen"})
		fan := state("fan.attic", "on", nil)
		src.set(func(f *fakeSource) {
			f.states = withoutState(withState(withState(f.states, on), fan), "switch.pool_pump")
			f.entities = withEntry(f.entities, "light.kitchen", func(e *ha.EntityEntry) { e.AreaID = "hallway" })
		})
		c.HandleEvent(stateChanged(t, on))
		c.HandleEvent(stateChanged(t, fan))
		c.HandleEvent(stateRemoved(t, "switch.pool_pump"))
		c.HandleEvent(event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.kitchen"}))
	})
	if err != nil {
		t.Fatal(err)
	}
	if c.Ready() {
		t.Fatal("ready although the registry changed during the refresh")
	}
	if err := refreshDuring(func() {}); err != nil || !c.Ready() {
		t.Fatalf("after the next refresh: err %v, ready %v", err, c.Ready())
	}
	diff, err := freshSyncDiff(c, src.fakeSource)
	if err != nil {
		t.Fatal(err)
	}
	if diff != "" {
		t.Errorf("catalog differs from a fresh sync:\n%s", diff)
	}
	if d, _ := c.Lookup("light.kitchen"); d.State != "on" || !slices.Equal(d.Areas, []string{"hallway", "floor:ground"}) {
		t.Errorf("light.kitchen = %+v; want on, in the hallway", d)
	}
}

// Home Assistant always sends new_state, null for a removed entity; an event without it
// is malformed.
//
// Known gap (0c): today a state_changed event without new_state removes the entity as if
// new_state were null (catalog.go HandleEvent, the decoded NewState is nil either way); it
// should be ignored as malformed. It fails closed: the entity is unknown until its next
// event or refresh, but the catalog then differs from a fresh sync while ready.
func TestAStateEventWithoutNewStateRemovesTheEntity(t *testing.T) {
	src := house()
	c := loaded(t, src)
	c.HandleEvent(event(t, "state_changed", map[string]any{"entity_id": "light.kitchen"}))
	if d, ok := c.Lookup("light.kitchen"); ok || !c.Ready() {
		t.Errorf("light.kitchen = %+v, %v, ready %v; today the entity is gone and the catalog ready", d, ok, c.Ready())
	}
	if diff, err := freshSyncDiff(c, src); err != nil || diff == "" {
		t.Errorf("today the catalog differs from a fresh sync: diff %q, err %v", diff, err)
	}
}

// After a lost connection, events may be missing: the catalog must not be ready until a
// refresh has read Home Assistant after it.
//
// Known gap (0c): today an Invalidate while a refresh is fetching is overwritten when that
// refresh ends (catalog.go Refresh sets ready unconditionally, Invalidate only clears it),
// so the catalog is ready on states fetched before the connection was lost; it should stay
// not ready until a refresh that started after the Invalidate, e.g. by counting Invalidate
// like a registry change. The refresh requested on connect repairs it after the debounce.
func TestAnInvalidateDuringARefreshIsOverwritten(t *testing.T) {
	src := blockingSource{fakeSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	c := New(src, nil)
	done := make(chan error, 1)
	go func() { done <- c.Refresh(context.Background()) }()
	<-src.entered // the states are fetched with the kitchen light off
	c.Invalidate()
	// While disconnected the light turns on; the event is lost.
	src.set(func(f *fakeSource) { f.states = withState(f.states, state("light.kitchen", "on", nil)) })
	src.release <- struct{}{}
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	d, _ := c.Lookup("light.kitchen")
	if !c.Ready() || d.State != "off" {
		t.Errorf("ready %v, light.kitchen %q; today ready on the state from before the Invalidate", c.Ready(), d.State)
	}
}
