// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// blockingSource stops inside GetStates until released, to deliver events mid-refresh.
type blockingSource struct {
	*dirSource
	entered, release chan struct{}
}

func (b blockingSource) GetStates(ctx context.Context) ([]State, error) {
	states, err := b.dirSource.GetStates(ctx)
	b.entered <- struct{}{}
	<-b.release
	return states, err
}

func house() *dirSource {
	return &dirSource{
		states: []State{
			st("light.kitchen", "off", map[string]any{"friendly_name": "Kitchen"}),
			st("switch.pool_pump", "on", nil),
			st("climate.living_room", "heat", nil),
			st("cover.living_room_blinds", "open", map[string]any{"device_class": "blind"}),
			st("cover.garage_door", "closed", map[string]any{"device_class": "garage"}),
			st("cover.driveway", "closed", map[string]any{"device_class": "gate"}),
			st("cover.front_door", "closed", map[string]any{"device_class": "door"}),
			st("cover.side_entrance", "closed", nil),
			st("cover.all_covers", "open", map[string]any{"entity_id": []any{"cover.living_room_blinds"}}),
			st("cover.terrace_awning", "open", map[string]any{"device_class": "awning"}),
			st("lock.front_door", "locked", nil),
			st("alarm_control_panel.home", "armed_away", nil),
			st("camera.porch", "idle", nil),
			st("media_player.tv", "off", nil),
			st("sensor.temperature", "21.5", map[string]any{"unit_of_measurement": "°C"}),
			st("binary_sensor.window", "off", nil),
			st("scene.movie", "scening", nil),
			st("script.good_night", "off", nil),
			st("number.wallbox_current", "16", nil),
			st("person.anna", "home", map[string]any{"user_id": "u1"}),
		},
		entities: []EntityEntry{
			{EntityID: "light.kitchen", AreaID: "kitchen"},
			{EntityID: "lock.front_door", DeviceID: "d-lock"},
			{EntityID: "camera.porch", DeviceID: "d-cam", AreaID: "porch"},
			{EntityID: "switch.disabled", DisabledBy: "user"},
			{EntityID: "cover.living_room_blinds"},
			{EntityID: "cover.garage_door"},
			{EntityID: "cover.terrace_awning"},
		},
		devices: []Device{
			{ID: "d-lock", AreaID: "hallway"},
			{ID: "d-cam", AreaID: "garden"},
		},
		areas: []Area{{AreaID: "kitchen"}, {AreaID: "hallway"}, {AreaID: "porch"}, {AreaID: "garden"}},
		// The covers' classes come from the registry (#276): the other covers have no entry,
		// so they are gates whatever their states say.
		classes: map[string]RegistryClass{
			"cover.living_room_blinds": {EntityID: "cover.living_room_blinds", OriginalDeviceClass: "blind"},
			"cover.garage_door":        {EntityID: "cover.garage_door", OriginalDeviceClass: "garage"},
			"cover.terrace_awning":     {EntityID: "cover.terrace_awning", DeviceClass: "awning", OriginalDeviceClass: "garage"},
		},
	}
}

func TestAreaComesFromEntityThenDevice(t *testing.T) {
	c := loaded(t, house()).c
	for id, areas := range map[string][]string{
		"light.kitchen":    {"kitchen"}, // entity area
		"lock.front_door":  {"hallway"}, // device area
		"camera.porch":     {"porch"},   // entity area wins over device area
		"switch.pool_pump": nil,         // none
	} {
		if d, _ := c.Lookup(id); !slices.Equal(d.Areas, areas) {
			t.Errorf("%s: areas %q, want %q", id, d.Areas, areas)
		}
	}
}

// The Home Assistant profile: the set holds the area and, if it has a floor, floor:<id>,
// always prefixed, also where an area of the same name exists (the checks sort the set).
func TestAreasIncludeTheFloorOfTheArea(t *testing.T) {
	src := house()
	src.areas = []Area{{AreaID: "kitchen", Name: "Küche", FloorID: "ground_floor"}, {AreaID: "hallway", Name: "Flur"},
		{AreaID: "porch", Name: "Veranda", FloorID: "porch"}}
	src.floors = []Floor{{FloorID: "ground_floor", Name: "Erdgeschoss"}, {FloorID: "porch", Name: "Außen"}}
	c := loaded(t, src).c
	for id, areas := range map[string][]string{
		"light.kitchen":   {"floor:ground_floor", "kitchen"},
		"lock.front_door": {"hallway"},
		"camera.porch":    {"floor:porch", "porch"},
	} {
		if d, _ := c.Lookup(id); !slices.Equal(d.Areas, areas) {
			t.Errorf("%s: areas %q, want %q", id, d.Areas, areas)
		}
	}
	want := []platform.Area{{ID: "floor:ground_floor", Name: "Erdgeschoss", Floor: true}, {ID: "floor:porch", Name: "Außen", Floor: true},
		{ID: "hallway", Name: "Flur"}, {ID: "kitchen", Name: "Küche", Parent: "floor:ground_floor"}, {ID: "porch", Name: "Veranda", Parent: "floor:porch"}}
	if got := c.Areas(); !slices.Equal(got, want) {
		t.Errorf("Areas = %+v\nwant %+v", got, want)
	}
}

// A floor of an area that the floor registry does not list is still a floor of the area:
// its ID decides, the name only labels it.
func TestFloorWithoutRegistryEntryStillCounts(t *testing.T) {
	src := house()
	src.areas = []Area{{AreaID: "kitchen", FloorID: "attic"}}
	c := loaded(t, src).c
	if d, _ := c.Lookup("light.kitchen"); !slices.Equal(d.Areas, []string{"floor:attic", "kitchen"}) {
		t.Errorf("areas %q", d.Areas)
	}
	if got := c.Areas(); len(got) < 2 || got[0] != (platform.Area{ID: "floor:attic", Name: "attic", Floor: true}) {
		t.Errorf("Areas = %+v", got)
	}
}

func TestDisabledAndUnknownEntitiesAreNotFound(t *testing.T) {
	src := house()
	src.states = append(src.states, st("switch.disabled", "off", nil))
	c := loaded(t, src).c
	for _, id := range []string{"switch.disabled", "light.nowhere", "", "LIGHT.KITCHEN"} {
		if d, ok := c.Lookup(id); ok {
			t.Errorf("Lookup(%q) = %+v", id, d)
		}
	}
}

func TestNotReadyBeforeTheFirstRefresh(t *testing.T) {
	src := house()
	r := connected(t, src)
	if r.c.Ready() {
		t.Error("ready before refresh")
	}
	if _, ok := r.c.Lookup("light.kitchen"); ok {
		t.Error("lookup succeeded before refresh")
	}
	src.set(func(f *dirSource) { f.fail = "all" })
	if err := r.refresh(); err == nil || r.c.Ready() {
		t.Errorf("failed refresh: err %v, ready %v", err, r.c.Ready())
	}
}

func TestFailedRefreshKeepsTheLastSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	src.set(func(f *dirSource) { f.fail = "all" })
	if err := r.refresh(); err == nil {
		t.Fatal("refresh succeeded")
	}
	if _, ok := r.c.Lookup("light.kitchen"); !ok || !r.c.Ready() {
		t.Error("snapshot lost after a failed refresh")
	}
}

func TestStateChangedUpdatesStateOnly(t *testing.T) {
	r := loaded(t, house())
	c := r.c
	r.handle(haEvent(t, "state_changed", map[string]any{
		"entity_id": "light.kitchen",
		"new_state": map[string]any{"entity_id": "light.kitchen", "state": "on", "attributes": map[string]any{"brightness": 200}},
	}))
	d, _ := c.Lookup("light.kitchen")
	if stateText(d) != "on" || d.Readings["brightness"].Value.Number != 200.0*100/255 || !slices.Equal(d.Areas, []string{"kitchen"}) || d.Category != "light" || !c.Ready() {
		t.Errorf("after state_changed: %+v, ready %v", d, c.Ready())
	}
	// A removed entity (new_state null) disappears at once. Without a state it is
	// denied anyway, so the mirror stays ready; the directory waits for the next
	// snapshot.
	r.handle(haEvent(t, "state_changed", map[string]any{"entity_id": "light.kitchen", "new_state": nil}))
	if _, ok := c.Lookup("light.kitchen"); ok || !c.Ready() {
		t.Errorf("removed entity still found, or ready %v", c.Ready())
	}
	// A new entity is a device with the next snapshot, not before.
	r.handle(haEvent(t, "state_changed", map[string]any{
		"entity_id": "lock.back_door",
		"new_state": map[string]any{"entity_id": "lock.back_door", "state": "locked"},
	}))
	if d, ok := c.Lookup("lock.back_door"); ok {
		t.Errorf("new entity before the snapshot: %+v", d)
	}
	r.src.(*dirSource).set(func(f *dirSource) {
		f.states = withState(withoutState(f.states, "light.kitchen"), st("lock.back_door", "locked", nil))
	})
	if err := r.refresh(); err != nil || !c.Ready() {
		t.Fatalf("refresh: %v, ready %v", err, c.Ready())
	}
	if d, ok := c.Lookup("lock.back_door"); !ok || d.Category != "lock" {
		t.Errorf("new entity: %+v, %v", d, ok)
	}
	// Malformed events and events for disabled entities change nothing.
	r.handle(haEvent(t, "state_changed", map[string]any{"entity_id": "x", "new_state": map[string]any{"entity_id": "other.y", "state": "1"}}))
	if _, ok := c.Lookup("other.y"); ok {
		t.Error("event with mismatching entity_id was applied")
	}
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	r.handle(haEvent(t, "state_changed", map[string]any{
		"entity_id": "switch.disabled", "new_state": map[string]any{"entity_id": "switch.disabled", "state": "on"},
	}))
	if _, ok := c.Lookup("switch.disabled"); ok || !c.Ready() {
		t.Errorf("disabled entity appeared through an event, or ready %v", c.Ready())
	}
	// Events of other types change nothing.
	r.handle(haEvent(t, "call_service", map[string]any{"entity_id": "lock.back_door", "new_state": nil}))
	if _, ok := c.Lookup("lock.back_door"); !ok {
		t.Error("an event of another type was applied")
	}
}

// A cover whose class the registry changes to one of another category is not decided on
// until the snapshot brings the new category. A state that says another class changes
// nothing: the class comes from the registry (#276).
func TestACategoryChangeWaitsForTheSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.handle(stateChanged(t, st("cover.garage_door", "open", map[string]any{"device_class": "blind"})))
	if d, _ := r.c.Lookup("cover.garage_door"); !r.c.Ready() || d.Category != "gate" {
		t.Errorf("a state lowered the gate: %+v, ready %v", d, r.c.Ready())
	}
	src.set(func(f *dirSource) {
		f.classes["cover.living_room_blinds"] = RegistryClass{EntityID: "cover.living_room_blinds", DeviceClass: "garage"}
	})
	r.handle(haEvent(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "cover.living_room_blinds"}))
	if r.c.Ready() {
		t.Error("ready with the category changed")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	if d, _ := r.c.Lookup("cover.living_room_blinds"); d.Category != "gate" {
		t.Errorf("category %s", d.Category)
	}
}

func TestRegistryUpdatesTriggerARefresh(t *testing.T) {
	src := house()
	r := newRig(t, src)
	r.run(t, 5*time.Millisecond)
	r.dir.Reconnected(context.Background(), true)
	eventually(t, "first refresh", func() bool { return r.c.Ready() })

	src.set(func(f *dirSource) {
		f.entities = append(f.entities, EntityEntry{EntityID: "switch.pool_pump", AreaID: "garden"})
	})
	before := src.fetches()
	for range 5 { // a burst is coalesced into few refreshes
		r.handle(haEvent(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "switch.pool_pump"}))
	}
	eventually(t, "refresh after registry update", func() bool {
		d, _ := r.c.Lookup("switch.pool_pump")
		return slices.Equal(d.Areas, []string{"garden"}) && r.c.Ready()
	})
	if n := src.fetches() - before; n > 2 {
		t.Errorf("%d refreshes for one burst, want at most 2", n)
	}
}

func TestConcurrentLookupsAndEvents(t *testing.T) {
	r := loaded(t, house())
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			for range 200 {
				switch i % 3 {
				case 0:
					r.handle(haEvent(t, "state_changed", map[string]any{
						"entity_id": "light.kitchen",
						"new_state": map[string]any{"entity_id": "light.kitchen", "state": "on"},
					}))
				case 1:
					_, _ = r.c.Lookup("light.kitchen")
					_ = r.c.All()
					_ = r.c.Ready()
				default:
					_ = r.refresh()
				}
			}
		})
	}
	wg.Wait()
}

func TestEventsDuringARefreshAreNotLost(t *testing.T) {
	src := blockingSource{dirSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	done := make(chan error, 1)
	go func() { done <- r.refresh() }()
	<-src.entered // the snapshot (kitchen light "off") is fetched; now the light turns on
	r.handle(haEvent(t, "state_changed", map[string]any{
		"entity_id": "light.kitchen",
		"new_state": map[string]any{"entity_id": "light.kitchen", "state": "on"},
	}))
	close(src.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" {
		t.Errorf("light.kitchen is %q after the refresh, want the newer state on", stateText(d))
	}
}

// A malformed state event and a registry change each keep the mirror not ready, in
// either order: neither cancels the other.
func TestUnknownChangesAndARegistryChangeAddUp(t *testing.T) {
	registry := func(t *testing.T, r *rig) {
		r.handle(haEvent(t, "area_registry_updated", map[string]any{"action": "update", "area_id": "kitchen"}))
	}
	malformed := func(_ *testing.T, r *rig) {
		r.handle(Event{EventType: EventStateChanged, Data: json.RawMessage(`{`)})
	}
	for name, steps := range map[string][]func(*testing.T, *rig){
		"malformed first": {malformed, registry},
		"registry first":  {registry, malformed},
	} {
		t.Run(name, func(t *testing.T) {
			r := loaded(t, house())
			for _, step := range steps {
				step(t, r)
				if r.c.Ready() {
					t.Fatal("ready with a change pending")
				}
			}
			if err := r.refresh(); err != nil || !r.c.Ready() {
				t.Errorf("not ready after a refresh: %v", err)
			}
		})
	}
}

func TestAreasAndNames(t *testing.T) {
	src := house()
	src.areas = []Area{{AreaID: "living_room", Name: "Wohnzimmer"}, {AreaID: "kitchen", Name: "Küche"}, {AreaID: "", Name: "broken"}}
	src.entities = src.entities[:1]
	r := loaded(t, src)
	areas := r.c.Areas()
	if len(areas) != 2 || areas[0] != (platform.Area{ID: "kitchen", Name: "Küche"}) || areas[1].ID != "living_room" {
		t.Errorf("areas = %+v", areas)
	}
	areas[0].Name = "changed"
	if r.c.Areas()[0].Name != "Küche" {
		t.Error("Areas returned the mirror's own slice")
	}
	if d, _ := r.c.Lookup("light.kitchen"); d.Name != "Kitchen" {
		t.Errorf("Name = %q", d.Name)
	}
	if d, _ := r.c.Lookup("switch.pool_pump"); d.Name != "" {
		t.Errorf("Name without friendly_name = %q", d.Name)
	}
	src.set(func(f *dirSource) { f.fail = "areas" })
	if err := r.refresh(); err == nil {
		t.Error("Refresh succeeded without the area registry")
	}
	if len(r.c.Areas()) != 2 {
		t.Error("a failed refresh dropped the areas")
	}
}

// registered gives the entities of src registry IDs, so that renames keep them.
func registered(src *dirSource) *dirSource {
	src.entities = slices.Clone(src.entities)
	for i := range src.entities {
		src.entities[i].ID = "reg-" + src.entities[i].EntityID
	}
	return src
}

// renameEntity renames old to renamed in src, keeping its registry ID and state.
func renameEntity(src *dirSource, old, renamed string) {
	src.set(func(f *dirSource) {
		f.entities = withEntry(f.entities, old, func(e *EntityEntry) { e.EntityID = renamed })
		s, ok := stateOf(f.states, old)
		if ok {
			s.EntityID = renamed
			f.states = withState(withoutState(f.states, old), s)
		}
	})
}

// A renamed entity keeps its identity under its new ID, with the snapshot that brings it and
// not before, also if the state of the new ID arrives first.
func TestARenameKeepsTheIdentity(t *testing.T) {
	src := registered(house())
	r := loaded(t, src)
	renameEntity(src, "light.kitchen", "light.kitchen_ceiling")
	r.handle(haEvent(t, "entity_registry_updated", map[string]any{"action": "update",
		"entity_id": "light.kitchen_ceiling", "old_entity_id": "light.kitchen"}))
	r.handle(haEvent(t, "state_changed", map[string]any{"entity_id": "light.kitchen_ceiling",
		"new_state": map[string]any{"entity_id": "light.kitchen_ceiling", "state": "on"}}))
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); ok || r.c.Ready() {
		t.Errorf("renamed entity before the snapshot: %+v, ready %v", d, r.c.Ready())
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); !ok || d.Identity != "reg-light.kitchen" {
		t.Errorf("renamed entity = %+v, %v; want its identity", d, ok)
	}
	if d, ok := r.c.Lookup("light.kitchen"); ok {
		t.Errorf("the former ID still found: %+v", d)
	}
}

// Renames made while the connection was lost come with the first snapshot after.
func TestRenamesWhileAwayKeepTheIdentities(t *testing.T) {
	src := registered(house())
	r := loaded(t, src)
	r.dir.Disconnected()
	renameEntity(src, "light.kitchen", "light.kitchen_ceiling")
	renameEntity(src, "lock.front_door", "lock.entrance")
	r.dir.Reconnected(context.Background(), true)
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	for id, identity := range map[string]string{"light.kitchen_ceiling": "reg-light.kitchen", "lock.entrance": "reg-lock.front_door"} {
		if d, ok := r.c.Lookup(id); !ok || d.Identity != identity {
			t.Errorf("%s = %+v, %v; want the identity %s", id, d, ok, identity)
		}
	}
}

// A registry change makes the snapshot outdated: nothing is decided on it until the
// refresh that follows has succeeded, also when that refresh keeps failing.
func TestNotReadyWhileARegistryChangeIsPending(t *testing.T) {
	for _, typ := range []string{"entity_registry_updated", "device_registry_updated", "area_registry_updated", "floor_registry_updated"} {
		src := house()
		r := loaded(t, src)
		r.handle(haEvent(t, typ, map[string]any{"action": "update"}))
		if r.c.Ready() {
			t.Errorf("%s: ready with a pending registry change", typ)
		}
		src.set(func(f *dirSource) { f.fail = "all" })
		if err := r.refresh(); err == nil || r.c.Ready() {
			t.Errorf("%s: failed refresh: err %v, ready %v", typ, err, r.c.Ready())
		}
		src.set(func(f *dirSource) { f.fail = "" })
		if err := r.refresh(); err != nil || !r.c.Ready() {
			t.Errorf("%s: not ready after a refresh: %v", typ, err)
		}
	}
}

// A registry change during a refresh may be missing from what that refresh fetched: only
// the next one makes the mirror ready.
func TestRegistryChangeDuringARefreshNeedsAnother(t *testing.T) {
	src := blockingSource{dirSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	done := make(chan error, 1)
	go func() { done <- r.refresh() }()
	<-src.entered
	r.handle(haEvent(t, "device_registry_updated", map[string]any{"action": "update"}))
	close(src.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready although the registry changed during the refresh")
	}
	go func() { <-src.entered }() // released already
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("not ready after the next refresh: %v", err)
	}
}
