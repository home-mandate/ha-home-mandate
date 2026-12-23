// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// fakeSource is a scriptable Home Assistant.
type fakeSource struct {
	mu       sync.Mutex
	states   []hass.State
	entities []hass.EntityEntry
	devices  []hass.Device
	areas    []hass.Area
	floors   []hass.Floor
	err      error
	areaErr  error
	calls    int
}

func (f *fakeSource) ListAreas(context.Context) ([]hass.Area, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	return f.areas, f.areaErr
}

func (f *fakeSource) ListFloors(context.Context) ([]hass.Floor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.floors, f.err
}

func (f *fakeSource) GetStates(context.Context) ([]hass.State, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.calls++
	return f.states, f.err
}

func (f *fakeSource) ListEntities(context.Context) ([]hass.EntityEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entities, f.err
}

func (f *fakeSource) ListDevices(context.Context) ([]hass.Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.devices, f.err
}

func (f *fakeSource) set(fn func(*fakeSource)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *fakeSource) refreshes() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

func state(id, s string, attrs map[string]any) hass.State {
	return hass.State{EntityID: id, State: s, Attributes: attrs}
}

func house() *fakeSource {
	return &fakeSource{
		states: []hass.State{
			state("light.kitchen", "off", map[string]any{"friendly_name": "Kitchen"}),
			state("switch.pool_pump", "on", nil),
			state("climate.living_room", "heat", nil),
			state("cover.living_room_blinds", "open", map[string]any{"device_class": "blind"}),
			state("cover.garage_door", "closed", map[string]any{"device_class": "garage"}),
			state("cover.driveway", "closed", map[string]any{"device_class": "gate"}),
			state("cover.front_door", "closed", map[string]any{"device_class": "door"}),
			state("cover.side_entrance", "closed", nil),
			state("cover.all_covers", "open", map[string]any{"entity_id": []any{"cover.living_room_blinds"}}),
			state("cover.terrace_awning", "open", map[string]any{"device_class": "awning"}),
			state("lock.front_door", "locked", nil),
			state("alarm_control_panel.home", "armed_away", nil),
			state("camera.porch", "idle", nil),
			state("media_player.tv", "off", nil),
			state("sensor.temperature", "21.5", map[string]any{"unit_of_measurement": "°C"}),
			state("binary_sensor.window", "off", nil),
			state("scene.movie", "scening", nil),
			state("script.good_night", "off", nil),
			state("number.wallbox_current", "16", nil),
			state("person.anna", "home", map[string]any{"user_id": "u1"}),
		},
		entities: []hass.EntityEntry{
			{EntityID: "light.kitchen", AreaID: "kitchen"},
			{EntityID: "lock.front_door", DeviceID: "d-lock"},
			{EntityID: "camera.porch", DeviceID: "d-cam", AreaID: "porch"},
			{EntityID: "switch.disabled", DisabledBy: "user"},
		},
		devices: []hass.Device{
			{ID: "d-lock", AreaID: "hallway"},
			{ID: "d-cam", AreaID: "garden"},
		},
		areas: []hass.Area{{AreaID: "kitchen"}, {AreaID: "hallway"}, {AreaID: "porch"}, {AreaID: "garden"}},
	}
}

// rig is a catalog that the Home Assistant adapter fills from src, as in the gateway:
// every message of the directory passes through JSON (fake.JSON), the states go to the
// catalog directly, and events go to the adapter first, then to the catalog. The adapter
// fetches only when the test says so (refresh).
type rig struct {
	tb  testing.TB
	src hass.DirectorySource
	dir *hass.Directory
	c   *Catalog
}

// newRig returns the rig of a new catalog, without a confirmed connection.
func newRig(tb testing.TB, src hass.DirectorySource) *rig {
	c := New(nil)
	dir := hass.NewDirectory(hass.DirectoryConfig{Source: src, States: c})
	dir.Attach(fake.JSON(tb, c))
	return &rig{tb: tb, src: src, dir: dir, c: c}
}

// connected is newRig with the subscriptions of its first connection confirmed
// (Reconnected), as Home-Mandate's onConnect does.
func connected(tb testing.TB, src hass.DirectorySource) *rig {
	r := newRig(tb, src)
	r.dir.Reconnected()
	return r
}

// loaded is connected and refreshed.
func loaded(t *testing.T, src hass.DirectorySource) *rig {
	t.Helper()
	r := connected(t, src)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) refresh() error { return r.dir.Refresh(context.Background()) }

// handle delivers events as the gateway does.
func (r *rig) handle(events ...hass.Event) {
	for _, e := range events {
		r.dir.HandleEvent(e)
		r.c.HandleEvent(e)
	}
}

// run runs the adapter until the test ends.
func (r *rig) run(t *testing.T, debounce time.Duration) {
	t.Helper()
	dir := hass.NewDirectory(hass.DirectoryConfig{Source: r.src, States: r.c, Debounce: debounce})
	r.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = dir.Run(ctx, fake.JSON(t, r.c))
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// setStates puts states in force on c, for tests that drive the directory without Home
// Assistant; the next snapshot makes devices of them.
func setStates(c *Catalog, states ...hass.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, s := range states {
		c.states[s.EntityID] = s
	}
}

func TestCategoriesFollowTheVocabulary(t *testing.T) {
	c := loaded(t, house()).c
	want := map[string]string{
		"light.kitchen":            "light",
		"switch.pool_pump":         "switch",
		"climate.living_room":      "climate",
		"cover.living_room_blinds": "cover",
		"cover.garage_door":        "gate",
		"cover.driveway":           "gate",
		"cover.front_door":         "gate",
		"cover.side_entrance":      "gate",
		"cover.all_covers":         "gate",
		"cover.terrace_awning":     "cover",
		"lock.front_door":          "lock",
		"alarm_control_panel.home": "alarm",
		"camera.porch":             "camera",
		"media_player.tv":          "media",
		"sensor.temperature":       "sensor",
		"binary_sensor.window":     "sensor",
		"scene.movie":              "scene",
		"script.good_night":        "script",
		"number.wallbox_current":   "other",
		"person.anna":              "other",
	}
	for id, category := range want {
		d, ok := c.Lookup(id)
		if !ok || d.Category != category {
			t.Errorf("%s: %+v, %v; want category %s", id, d, ok, category)
		}
	}
	if len(c.All()) != len(want) {
		t.Errorf("All() = %d devices, want %d", len(c.All()), len(want))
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
// always prefixed, also where an area of the same name exists; the room comes first.
func TestAreasIncludeTheFloorOfTheArea(t *testing.T) {
	src := house()
	src.areas = []hass.Area{{AreaID: "kitchen", Name: "Küche", FloorID: "ground_floor"}, {AreaID: "hallway", Name: "Flur"},
		{AreaID: "porch", Name: "Veranda", FloorID: "porch"}}
	src.floors = []hass.Floor{{FloorID: "ground_floor", Name: "Erdgeschoss"}, {FloorID: "porch", Name: "Außen"}}
	c := loaded(t, src).c
	for id, areas := range map[string][]string{
		"light.kitchen":   {"kitchen", "floor:ground_floor"},
		"lock.front_door": {"hallway"},
		"camera.porch":    {"porch", "floor:porch"},
	} {
		if d, _ := c.Lookup(id); !slices.Equal(d.Areas, areas) {
			t.Errorf("%s: areas %q, want %q", id, d.Areas, areas)
		}
	}
	want := []Area{{ID: "floor:ground_floor", Name: "Erdgeschoss", Floor: true}, {ID: "floor:porch", Name: "Außen", Floor: true},
		{ID: "hallway", Name: "Flur"}, {ID: "kitchen", Name: "Küche", FloorID: "floor:ground_floor"}, {ID: "porch", Name: "Veranda", FloorID: "floor:porch"}}
	if got := c.Areas(); !slices.Equal(got, want) {
		t.Errorf("Areas = %+v\nwant %+v", got, want)
	}
}

// A floor of an area that the floor registry does not list is still a floor of the area:
// its ID decides, the name only labels it.
func TestFloorWithoutRegistryEntryStillCounts(t *testing.T) {
	src := house()
	src.areas = []hass.Area{{AreaID: "kitchen", FloorID: "attic"}}
	c := loaded(t, src).c
	if d, _ := c.Lookup("light.kitchen"); !slices.Equal(d.Areas, []string{"kitchen", "floor:attic"}) {
		t.Errorf("areas %q", d.Areas)
	}
	if got := c.Areas(); len(got) < 2 || got[0] != (Area{ID: "floor:attic", Name: "attic", Floor: true}) {
		t.Errorf("Areas = %+v", got)
	}
}

func TestRoom(t *testing.T) {
	for _, tt := range []struct {
		areas []string
		want  string
	}{{nil, ""}, {[]string{"floor:a"}, ""}, {[]string{"floor:a", "kitchen"}, "kitchen"}, {[]string{"kitchen", "floor:a"}, "kitchen"}} {
		if got := Room(tt.areas); got != tt.want {
			t.Errorf("Room(%q) = %q, want %q", tt.areas, got, tt.want)
		}
	}
}

func TestDisabledAndUnknownEntitiesAreNotFound(t *testing.T) {
	src := house()
	src.states = append(src.states, state("switch.disabled", "off", nil))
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
	src.set(func(f *fakeSource) { f.err = errors.New("not connected") })
	if err := r.refresh(); err == nil || r.c.Ready() {
		t.Errorf("failed refresh: err %v, ready %v", err, r.c.Ready())
	}
}

func TestFailedRefreshKeepsTheLastSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	src.set(func(f *fakeSource) { f.err = errors.New("not connected") })
	if err := r.refresh(); err == nil {
		t.Fatal("refresh succeeded")
	}
	if _, ok := r.c.Lookup("light.kitchen"); !ok || !r.c.Ready() {
		t.Error("snapshot lost after a failed refresh")
	}
}

func event(t testing.TB, typ string, data any) hass.Event {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return hass.Event{EventType: typ, Data: raw}
}

func TestStateChangedUpdatesStateOnly(t *testing.T) {
	r := loaded(t, house())
	c := r.c
	r.handle(event(t, "state_changed", map[string]any{
		"entity_id": "light.kitchen",
		"new_state": map[string]any{"entity_id": "light.kitchen", "state": "on", "attributes": map[string]any{"brightness": 200}},
	}))
	d, _ := c.Lookup("light.kitchen")
	if d.State != "on" || d.Attributes["brightness"] != 200.0 || !slices.Equal(d.Areas, []string{"kitchen"}) || d.Category != "light" || !c.Ready() {
		t.Errorf("after state_changed: %+v, ready %v", d, c.Ready())
	}
	// A removed entity (new_state null) disappears at once. Without a state it is
	// denied anyway, so the catalog stays ready; the directory waits for the next
	// snapshot.
	r.handle(event(t, "state_changed", map[string]any{"entity_id": "light.kitchen", "new_state": nil}))
	if _, ok := c.Lookup("light.kitchen"); ok || !c.Ready() {
		t.Errorf("removed entity still found, or ready %v", c.Ready())
	}
	// A new entity is a device with the next snapshot, not before.
	r.handle(event(t, "state_changed", map[string]any{
		"entity_id": "lock.back_door",
		"new_state": map[string]any{"entity_id": "lock.back_door", "state": "locked"},
	}))
	if d, ok := c.Lookup("lock.back_door"); ok {
		t.Errorf("new entity before the snapshot: %+v", d)
	}
	r.src.(*fakeSource).set(func(f *fakeSource) {
		f.states = withState(withoutState(f.states, "light.kitchen"), state("lock.back_door", "locked", nil))
	})
	if err := r.refresh(); err != nil || !c.Ready() {
		t.Fatalf("refresh: %v, ready %v", err, c.Ready())
	}
	if d, ok := c.Lookup("lock.back_door"); !ok || d.Category != "lock" {
		t.Errorf("new entity: %+v, %v", d, ok)
	}
	// Malformed events and events for disabled entities change nothing.
	r.c.HandleEvent(hass.Event{EventType: "state_changed", Data: json.RawMessage(`{`)})
	r.c.HandleEvent(event(t, "state_changed", map[string]any{"entity_id": "x", "new_state": map[string]any{"entity_id": "other.y", "state": "1"}}))
	if _, ok := c.Lookup("other.y"); ok {
		t.Error("event with mismatching entity_id was applied")
	}
	r.handle(event(t, "state_changed", map[string]any{
		"entity_id": "switch.disabled", "new_state": map[string]any{"entity_id": "switch.disabled", "state": "on"},
	}))
	if _, ok := c.Lookup("switch.disabled"); ok || !c.Ready() {
		t.Errorf("disabled entity appeared through an event, or ready %v", c.Ready())
	}
	// Events of other types are the adapter's.
	r.c.HandleEvent(event(t, "call_service", map[string]any{"entity_id": "lock.back_door", "new_state": nil}))
	if _, ok := c.Lookup("lock.back_door"); !ok {
		t.Error("an event of another type was applied")
	}
}

// A cover that changes its class to one of another category is not decided on until the
// snapshot brings the new category.
func TestACategoryChangeWaitsForTheSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	garage := state("cover.living_room_blinds", "open", map[string]any{"device_class": "garage"})
	r.handle(stateChanged(t, garage))
	if r.c.Ready() {
		t.Error("ready with the category changed")
	}
	src.set(func(f *fakeSource) { f.states = withState(f.states, garage) })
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
	r.dir.Reconnected()
	waitFor(t, "first refresh", func() bool { return r.c.Ready() })

	src.set(func(f *fakeSource) {
		f.entities = append(f.entities, hass.EntityEntry{EntityID: "switch.pool_pump", AreaID: "garden"})
	})
	before := src.refreshes()
	for range 5 { // a burst is coalesced into few refreshes
		r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "switch.pool_pump"}))
	}
	waitFor(t, "refresh after registry update", func() bool {
		d, _ := r.c.Lookup("switch.pool_pump")
		return slices.Equal(d.Areas, []string{"garden"}) && r.c.Ready()
	})
	if n := src.refreshes() - before; n > 2 {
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
					r.handle(event(t, "state_changed", map[string]any{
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

func TestReturnedDevicesAreCopies(t *testing.T) {
	c := loaded(t, house()).c
	d, _ := c.Lookup("light.kitchen")
	d.Attributes["friendly_name"] = "changed"
	d.Areas[0] = "changed"
	again, _ := c.Lookup("light.kitchen")
	if again.Attributes["friendly_name"] != "Kitchen" || again.Areas[0] != "kitchen" {
		t.Error("caller changed the catalog through a returned map or slice")
	}
	all := c.All()
	i := slices.IndexFunc(all, func(d Device) bool { return d.EntityID == "light.kitchen" })
	all[i].Attributes["friendly_name"] = "changed"
	if again, _ := c.Lookup("light.kitchen"); again.Attributes["friendly_name"] != "Kitchen" {
		t.Error("All returned the catalog's own map")
	}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	waitWithin(t, 5*time.Second, what, cond)
}

// waitWithin is waitFor with its own limit, for work that is slow under -race on a busy
// machine. The limit only ends a hang; it is not a speed check.
func waitWithin(t *testing.T, limit time.Duration, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(limit)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// blockingSource stops inside GetStates until released, to deliver events mid-refresh.
type blockingSource struct {
	*fakeSource
	entered, release chan struct{}
}

func (b blockingSource) GetStates(ctx context.Context) ([]hass.State, error) {
	states, err := b.fakeSource.GetStates(ctx)
	b.entered <- struct{}{}
	<-b.release
	return states, err
}

func TestEventsDuringARefreshAreNotLost(t *testing.T) {
	src := blockingSource{fakeSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	done := make(chan error, 1)
	go func() { done <- r.refresh() }()
	<-src.entered // the snapshot (kitchen light "off") is fetched; now the light turns on
	r.handle(event(t, "state_changed", map[string]any{
		"entity_id": "light.kitchen",
		"new_state": map[string]any{"entity_id": "light.kitchen", "state": "on"},
	}))
	close(src.release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); d.State != "on" {
		t.Errorf("light.kitchen is %q after the refresh, want the newer state on", d.State)
	}
}

// A malformed state event and a registry change each keep the catalog not ready, in
// either order: neither cancels the other.
func TestUnknownChangesAndARegistryChangeAddUp(t *testing.T) {
	registry := func(t *testing.T, r *rig) {
		r.handle(event(t, "area_registry_updated", map[string]any{"action": "update", "area_id": "kitchen"}))
	}
	malformed := func(_ *testing.T, r *rig) {
		r.handle(hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(`{`)})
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
	src.areas = []hass.Area{{AreaID: "living_room", Name: "Wohnzimmer"}, {AreaID: "kitchen", Name: "Küche"}, {AreaID: "", Name: "broken"}}
	src.entities = src.entities[:1]
	r := loaded(t, src)
	areas := r.c.Areas()
	if len(areas) != 2 || areas[0] != (Area{ID: "kitchen", Name: "Küche"}) || areas[1].ID != "living_room" {
		t.Errorf("areas = %+v", areas)
	}
	areas[0].Name = "changed"
	if r.c.Areas()[0].Name != "Küche" {
		t.Error("Areas returned the catalog's own slice")
	}
	if d, _ := r.c.Lookup("light.kitchen"); d.Name() != "Kitchen" {
		t.Errorf("Name = %q", d.Name())
	}
	if d, _ := r.c.Lookup("switch.pool_pump"); d.Name() != "" {
		t.Errorf("Name without friendly_name = %q", d.Name())
	}
	src.set(func(f *fakeSource) { f.areaErr = errors.New("area registry down") })
	if err := r.refresh(); err == nil {
		t.Error("Refresh succeeded without the area registry")
	}
	if len(r.c.Areas()) != 2 {
		t.Error("a failed refresh dropped the areas")
	}
}

// registered gives the entities of src registry IDs, so that renames keep them.
func registered(src *fakeSource) *fakeSource {
	src.entities = slices.Clone(src.entities)
	for i := range src.entities {
		src.entities[i].ID = "reg-" + src.entities[i].EntityID
	}
	return src
}

// renameEntity renames old to renamed in src, keeping its registry ID and state.
func renameEntity(src *fakeSource, old, renamed string) {
	src.set(func(f *fakeSource) {
		f.entities = withEntry(f.entities, old, func(e *hass.EntityEntry) { e.EntityID = renamed })
		s, ok := stateOf(f.states, old)
		if ok {
			s.EntityID = renamed
			f.states = withState(withoutState(f.states, old), s)
		}
	})
}

func TestRenamesAreReportedAfterTheRefresh(t *testing.T) {
	src := registered(house())
	r := newRig(t, src)
	r.c.SetAliases(newTestAliases())
	reports := make(chan []Rename, 4)
	r.c.OnRefresh(func(renames []Rename) { reports <- renames })
	r.run(t, 5*time.Millisecond)
	r.dir.Reconnected()
	if got := <-reports; len(got) != 0 {
		t.Fatalf("first refresh reported renames %v", got)
	}

	renameEntity(src, "light.kitchen", "light.kitchen_ceiling")
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update",
		"entity_id": "light.kitchen_ceiling", "old_entity_id": "light.kitchen", "changes": map[string]any{"entity_id": "light.kitchen"}}))
	got := <-reports
	if len(got) != 1 || got[0] != (Rename{Old: "light.kitchen", New: "light.kitchen_ceiling", Identity: "reg-light.kitchen"}) {
		t.Fatalf("renames = %v", got)
	}
	if _, ok := r.c.Lookup("light.kitchen_ceiling"); !ok {
		t.Error("the hook ran before the new snapshot")
	}

	// A registry change without a rename reports an empty list: the directory changed.
	r.handle(event(t, "area_registry_updated", map[string]any{"action": "remove", "area_id": "garden"}))
	if got := <-reports; len(got) != 0 {
		t.Errorf("area change reported renames %v", got)
	}
}

// A rename is reported once; renames that share only their old or new ID are two.
func TestRenamesAreReportedOnce(t *testing.T) {
	c := New(nil)
	c.mu.Lock()
	for _, rn := range []Rename{{Old: "a.a", New: "a.b"}, {Old: "a.a", New: "a.b"}, {Old: "a.a", New: "a.c"}, {Old: "a.d", New: "a.b"}} {
		c.holdLocked(rn)
	}
	got := slices.Clone(c.renames)
	c.mu.Unlock()
	if want := []Rename{{Old: "a.a", New: "a.b"}, {Old: "a.a", New: "a.c"}, {Old: "a.d", New: "a.b"}}; !slices.Equal(got, want) {
		t.Errorf("renames %v", got)
	}
}

func TestRenamesAreBounded(t *testing.T) {
	c := New(nil)
	c.mu.Lock()
	for i := range maxRenames + 10 {
		c.holdLocked(Rename{Old: fmt.Sprintf("light.old_%d", i), New: fmt.Sprintf("light.new_%d", i)})
	}
	c.holdLocked(Rename{Old: "light.old_0", New: "light.new_0"})
	n := len(c.renames)
	c.mu.Unlock()
	if n != maxRenames {
		t.Errorf("kept %d renames, want %d", n, maxRenames)
	}
}

type holdingMarks map[string]bool

func (h holdingMarks) Critical(id string) bool { return h[id] }
func (h holdingMarks) Hold(oldID, newID string) bool {
	if !h[oldID] || h[newID] {
		return false
	}
	h[newID] = true
	return true
}

// newTestAliases returns renames held in memory only, as Renames without a database.
func newTestAliases() *Renames { return &Renames{open: map[edge]string{}} }

// The renamed entity is never decided on without its mark or its former ID: both move
// with the snapshot that brings the new ID, before it can be looked up.
func TestRenameMovesTheMarkWithTheSnapshot(t *testing.T) {
	src := registered(house())
	r := loaded(t, src)
	marks := holdingMarks{"light.kitchen": true}
	r.c.SetMarks(marks)
	aliases := newTestAliases()
	r.c.SetAliases(aliases)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	renameEntity(src, "light.kitchen", "light.kitchen_ceiling")
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update",
		"entity_id": "light.kitchen_ceiling", "old_entity_id": "light.kitchen"}))
	// The state of the new ID may arrive before the snapshot.
	r.handle(event(t, "state_changed", map[string]any{"entity_id": "light.kitchen_ceiling",
		"new_state": map[string]any{"entity_id": "light.kitchen_ceiling", "state": "on"}}))
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); ok || r.c.Ready() {
		t.Errorf("renamed entity before the snapshot: %+v, ready %v", d, r.c.Ready())
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); !ok || !d.Critical || !slices.Equal(d.Formers, []string{"light.kitchen"}) {
		t.Errorf("renamed entity = %+v, %v; want it critical, with its former ID", d, ok)
	}
}

// Renames found while Home-Mandate was away take effect with the first snapshot after.
func TestRenamesWhileAwayTakeEffect(t *testing.T) {
	src := registered(house())
	r := loaded(t, src)
	aliases := newTestAliases()
	r.c.SetAliases(aliases)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	r.dir.Disconnected()
	renameEntity(src, "light.kitchen", "light.kitchen_ceiling")
	renameEntity(src, "lock.front_door", "lock.entrance")
	r.dir.Reconnected()
	reports := make(chan []Rename, 1)
	r.c.OnRefresh(func(r []Rename) { reports <- r })
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	got := <-reports
	want := []Rename{{Old: "light.kitchen", New: "light.kitchen_ceiling", Identity: "reg-light.kitchen"},
		{Old: "lock.front_door", New: "lock.entrance", Identity: "reg-lock.front_door"}}
	if !slices.Equal(got, want) {
		t.Errorf("reported = %v", got)
	}
	if d, ok := r.c.Lookup("lock.entrance"); !ok || !slices.Equal(d.Formers, []string{"lock.front_door"}) {
		t.Errorf("after the refresh: %+v, %v", d, ok)
	}
}

type overflowAliases struct {
	*Renames
	overflow bool
}

func (o *overflowAliases) Overflowing() bool { return o.overflow }

// Renames that can no longer be held would be forgotten: the catalog is not ready then.
func TestNotReadyWhileRenamesOverflow(t *testing.T) {
	r := loaded(t, house())
	aliases := &overflowAliases{Renames: newTestAliases()}
	r.c.SetAliases(aliases)
	if !r.c.Ready() {
		t.Fatal("not ready")
	}
	aliases.overflow = true
	if r.c.Ready() {
		t.Error("ready while renames overflow")
	}
}

// A registry change makes the snapshot outdated: nothing is decided on it until the
// refresh that follows has succeeded, also when that refresh keeps failing.
func TestNotReadyWhileARegistryChangeIsPending(t *testing.T) {
	for _, typ := range []string{"entity_registry_updated", "device_registry_updated", "area_registry_updated", "floor_registry_updated"} {
		src := house()
		r := loaded(t, src)
		r.handle(event(t, typ, map[string]any{"action": "update"}))
		if r.c.Ready() {
			t.Errorf("%s: ready with a pending registry change", typ)
		}
		src.set(func(f *fakeSource) { f.err = errors.New("not connected") })
		if err := r.refresh(); err == nil || r.c.Ready() {
			t.Errorf("%s: failed refresh: err %v, ready %v", typ, err, r.c.Ready())
		}
		src.set(func(f *fakeSource) { f.err = nil })
		if err := r.refresh(); err != nil || !r.c.Ready() {
			t.Errorf("%s: not ready after a refresh: %v", typ, err)
		}
	}
}

// A registry change during a refresh may be missing from what that refresh fetched: only
// the next one makes the catalog ready.
func TestRegistryChangeDuringARefreshNeedsAnother(t *testing.T) {
	src := blockingSource{fakeSource: house(), entered: make(chan struct{}), release: make(chan struct{})}
	r := connected(t, src)
	done := make(chan error, 1)
	go func() { done <- r.refresh() }()
	<-src.entered
	r.handle(event(t, "device_registry_updated", map[string]any{"action": "update"}))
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

// A snapshot older than MaxAge is not decided on: events alone cannot tell that none
// was missed.
func TestNotReadyWhenTheSnapshotIsTooOld(t *testing.T) {
	r := loaded(t, house())
	r.c.mu.RLock()
	loadedAt := r.c.loaded
	r.c.mu.RUnlock()
	now := loadedAt.Add(MaxAge)
	r.c.now = func() time.Time { return now }
	if !r.c.Ready() {
		t.Error("not ready at MaxAge")
	}
	now = now.Add(time.Second)
	if r.c.Ready() {
		t.Error("ready with a snapshot older than MaxAge")
	}
	now = time.Now()
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("not ready after a refresh: %v", err)
	}
}

// devicesOf returns the devices of c by ID, for comparisons.
func devicesOf(c *Catalog) map[string]Device {
	out := map[string]Device{}
	for _, d := range c.All() {
		out[d.EntityID] = d
	}
	return out
}

// sameCatalog reports whether a and b offer the same devices and areas.
func sameCatalog(a, b *Catalog) bool {
	return maps.EqualFunc(devicesOf(a), devicesOf(b), func(x, y Device) bool { return fmt.Sprint(x) == fmt.Sprint(y) }) &&
		slices.Equal(a.Areas(), b.Areas())
}

var _ platform.Host = (*Catalog)(nil)
