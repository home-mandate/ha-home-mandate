// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// house is a home as an adapter reports it. Every resource has a state but one that is
// switched off.
func house() *testPlatform {
	res := func(id, category string, rooms ...string) platform.Resource {
		return platform.Resource{ID: id, Identity: "reg-" + id, Category: category, Areas: rooms}
	}
	kitchen := res("light.kitchen", "light", "kitchen")
	kitchen.Name = "Kitchen"
	return &testPlatform{
		resources: []platform.Resource{
			kitchen,
			res("switch.pool_pump", "switch"),
			res("climate.living_room", "climate"),
			res("cover.living_room_blinds", "cover"),
			res("cover.garage_door", "gate"),
			res("lock.front_door", "lock", "hallway"),
			res("alarm_control_panel.home", "alarm"),
			res("camera.porch", "camera", "porch"),
			res("media_player.tv", "media"),
			res("sensor.temperature", "sensor"),
			res("scene.movie", "scene"),
			res("script.good_night", "script"),
			res("number.wallbox_current", "other"),
			res("switch.no_state", "switch"),
		},
		states: []platform.State{
			on("light.kitchen", "off"),
			on("switch.pool_pump", "on"),
			on("climate.living_room", "heat"),
			with(on("cover.living_room_blinds", "open"), "class", text("blind")),
			with(on("cover.garage_door", "closed"), "class", text("garage")),
			on("lock.front_door", "locked"),
			on("alarm_control_panel.home", "armed_away"),
			on("camera.porch", "idle"),
			on("media_player.tv", "off"),
			on("sensor.temperature", "21.5"),
			on("scene.movie", "scening"),
			on("script.good_night", "off"),
			on("number.wallbox_current", "16"),
		},
		areas: []platform.Area{{ID: "kitchen", Name: "Kitchen"}, {ID: "hallway", Name: "Hallway"},
			{ID: "porch", Name: "Porch"}, {ID: "garden", Name: "Garden"}},
	}
}

func TestTheCategoryIsTheReportedOne(t *testing.T) {
	src := house()
	c := loaded(t, src).c
	for _, r := range src.resources {
		d, ok := c.Lookup(r.ID)
		if want := r.ID != "switch.no_state"; ok != want || ok && d.Category != r.Category {
			t.Errorf("%s: %+v, %v; want category %s, found %v", r.ID, d, ok, r.Category, want)
		}
	}
	if len(c.All()) != len(src.states) {
		t.Errorf("All() = %d devices, want %d", len(c.All()), len(src.states))
	}
}

// The room comes first, then the floor, also where both have the same name; Areas lists
// both, each room with its floor.
func TestAreasIncludeTheFloorOfTheArea(t *testing.T) {
	src := house()
	src.areas = []platform.Area{{ID: "kitchen", Name: "Küche", Parent: "floor:ground_floor"}, {ID: "hallway", Name: "Flur"},
		{ID: "porch", Name: "Veranda", Parent: "floor:porch"},
		{ID: "floor:ground_floor", Name: "Erdgeschoss", Floor: true}, {ID: "floor:porch", Name: "Außen", Floor: true}}
	c := loaded(t, src).c
	for id, areas := range map[string][]string{
		"light.kitchen":    {"kitchen", "floor:ground_floor"},
		"lock.front_door":  {"hallway"},
		"camera.porch":     {"porch", "floor:porch"},
		"switch.pool_pump": nil,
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

// The room is the first area that is no floor of the snapshot, whatever its ID says.
func TestRoom(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	for _, tt := range []struct {
		areas []string
		want  string
	}{{nil, ""}, {[]string{"f1"}, ""}, {[]string{"f1", "r1"}, "r1"}, {[]string{"r1", "f1"}, "r1"}, {[]string{"floor:a", "f1"}, "floor:a"}} {
		if got := c.Room(tt.areas); got != tt.want {
			t.Errorf("Room(%q) = %q, want %q", tt.areas, got, tt.want)
		}
	}
}

func TestUnknownResourcesAndThoseWithoutAStateAreNotFound(t *testing.T) {
	c := loaded(t, house()).c
	for _, id := range []string{"switch.no_state", "light.nowhere", "", "LIGHT.KITCHEN"} {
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
	src.set(func(p *testPlatform) { p.err = errors.New("not connected") })
	if err := r.refresh(); err == nil || r.c.Ready() {
		t.Errorf("failed refresh: err %v, ready %v", err, r.c.Ready())
	}
}

func TestFailedRefreshKeepsTheLastSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	src.set(func(p *testPlatform) { p.err = errors.New("not connected") })
	if err := r.refresh(); err == nil {
		t.Fatal("refresh succeeded")
	}
	if _, ok := r.c.Lookup("light.kitchen"); !ok || !r.c.Ready() {
		t.Error("snapshot lost after a failed refresh")
	}
}

func TestAStateUpdateUpdatesTheStateOnly(t *testing.T) {
	src := house()
	r := loaded(t, src)
	c := r.c
	r.dir.state(with(on("light.kitchen", "on"), "brightness", percent(200.0*100/255)))
	d, _ := c.Lookup("light.kitchen")
	if stateText(d) != "on" || d.Readings["brightness"].Value.Number != 200.0*100/255 || !slices.Equal(d.Areas, []string{"kitchen"}) || d.Category != "light" || !c.Ready() {
		t.Errorf("after a state update: %+v, ready %v", d, c.Ready())
	}
	// A resource whose state is gone disappears at once. Without a state it is denied
	// anyway, so the catalog stays ready; the directory waits for the next snapshot.
	r.dir.gone("light.kitchen")
	if _, ok := c.Lookup("light.kitchen"); ok || !c.Ready() {
		t.Errorf("removed resource still found, or ready %v", c.Ready())
	}
	// A new resource is a device with the next snapshot, not before.
	r.dir.state(on("lock.back_door", "locked"))
	r.dir.host.States(platform.StateUpdate{States: []platform.State{on("lock.back_door", "locked")}})
	if d, ok := c.Lookup("lock.back_door"); ok {
		t.Errorf("new resource before the snapshot: %+v", d)
	}
	src.set(func(p *testPlatform) {
		p.states = withState(withoutState(p.states, "light.kitchen"), on("lock.back_door", "locked"))
		p.resources = append(withoutResource(p.resources, "light.kitchen"), platform.Resource{ID: "lock.back_door", Category: "lock"})
	})
	if err := r.refresh(); err != nil || !c.Ready() {
		t.Fatalf("refresh: %v, ready %v", err, c.Ready())
	}
	if d, ok := c.Lookup("lock.back_door"); !ok || d.Category != "lock" {
		t.Errorf("new resource: %+v, %v", d, ok)
	}
	if d, ok := c.Lookup("light.kitchen"); ok {
		t.Errorf("removed resource after the snapshot: %+v", d)
	}
}

// A resource whose category changes is not decided on until the snapshot brings the new
// category. A state that says another class changes nothing: the directory decides.
func TestACategoryChangeWaitsForTheSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.dir.state(with(on("cover.garage_door", "open"), "class", text("blind")))
	if d, _ := r.c.Lookup("cover.garage_door"); !r.c.Ready() || d.Category != "gate" {
		t.Errorf("a state lowered the gate: %+v, ready %v", d, r.c.Ready())
	}
	src.set(func(p *testPlatform) {
		p.resources = withResource(p.resources, "cover.living_room_blinds", func(r *platform.Resource) { r.Category = "gate" })
	})
	r.dir.changed()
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

func TestChangesOfTheDirectoryTriggerARefresh(t *testing.T) {
	src := house()
	r := newRig(t, src)
	r.run(t, 5*time.Millisecond)
	r.dir.reconnected()
	waitFor(t, "first refresh", func() bool { return r.c.Ready() })

	src.set(func(p *testPlatform) {
		p.resources = withResource(p.resources, "switch.pool_pump", func(r *platform.Resource) { r.Areas = []string{"garden"} })
	})
	before := src.readCount()
	for range 5 { // a burst is coalesced into few refreshes
		r.dir.changed()
	}
	waitFor(t, "refresh after the change", func() bool {
		d, _ := r.c.Lookup("switch.pool_pump")
		return slices.Equal(d.Areas, []string{"garden"}) && r.c.Ready()
	})
	if n := src.readCount() - before; n > 2 {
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
					r.dir.state(on("light.kitchen", "on"))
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
	d.Readings["state"] = text("changed")
	d.Areas[0] = "changed"
	again, _ := c.Lookup("light.kitchen")
	if stateText(again) != "off" || again.Areas[0] != "kitchen" {
		t.Error("caller changed the catalog through a returned map or slice")
	}
	all := c.All()
	i := slices.IndexFunc(all, func(d Device) bool { return d.EntityID == "light.kitchen" })
	all[i].Readings["state"] = text("changed")
	if again, _ := c.Lookup("light.kitchen"); stateText(again) != "off" {
		t.Error("All returned the catalog's own map")
	}
	// Caps and their lists are copies as well.
	src := house()
	set := with(on("light.kitchen", "on"), "brightness", percent(10))
	set.Caps = map[string]platform.ActionCap{"turn_on": {}, "set": {Modes: []string{"hs"}}}
	src.states = withState(src.states, set)
	c = loaded(t, src).c
	d, _ = c.Lookup("light.kitchen")
	d.Caps["explode"] = platform.ActionCap{Modes: []string{"x"}}
	d.Caps["set"].Modes[0] = "changed"
	if again, _ := c.Lookup("light.kitchen"); len(again.Caps) != 2 || !slices.Equal(again.Caps["set"].Modes, []string{"hs"}) {
		t.Errorf("caps %+v changed through a returned map or slice", again.Caps)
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

func TestEventsDuringARefreshAreNotLost(t *testing.T) {
	r := connected(t, house())
	// The snapshot (kitchen light "off") is read; now the light turns on.
	if err := r.refreshDuring(func() { r.dir.state(on("light.kitchen", "on")) }); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" {
		t.Errorf("light.kitchen is %q after the refresh, want the newer state on", stateText(d))
	}
}

// A lost event and a change of the directory each keep the catalog not ready, in either
// order: neither cancels the other.
func TestUnknownChangesAndAChangeOfTheDirectoryAddUp(t *testing.T) {
	for name, steps := range map[string][]func(*testAdapter){
		"lost first":   {(*testAdapter).lost, (*testAdapter).changed},
		"change first": {(*testAdapter).changed, (*testAdapter).lost},
	} {
		t.Run(name, func(t *testing.T) {
			r := loaded(t, house())
			for _, step := range steps {
				step(r.dir)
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
	src.areas = []platform.Area{{ID: "living_room", Name: "Wohnzimmer"}, {ID: "kitchen", Name: "Küche"}}
	src.resources = src.resources[:2]
	r := loaded(t, src)
	areas := r.c.Areas()
	if len(areas) != 2 || areas[0] != (Area{ID: "kitchen", Name: "Küche"}) || areas[1].ID != "living_room" {
		t.Errorf("areas = %+v", areas)
	}
	areas[0].Name = "changed"
	if r.c.Areas()[0].Name != "Küche" {
		t.Error("Areas returned the catalog's own slice")
	}
	if d, _ := r.c.Lookup("light.kitchen"); d.Name != "Kitchen" {
		t.Errorf("Name = %q", d.Name)
	}
	if d, ok := r.c.Lookup("switch.pool_pump"); !ok || d.Name != "" {
		t.Errorf("Name of a resource without one = %q, %v", d.Name, ok)
	}
	src.set(func(p *testPlatform) { p.err = errors.New("not connected") })
	if err := r.refresh(); err == nil {
		t.Error("the failed refresh succeeded")
	}
	if len(r.c.Areas()) != 2 {
		t.Error("a failed refresh dropped the areas")
	}
}

// A change makes the snapshot outdated: nothing is decided on it until the refresh that
// follows has succeeded, also when that refresh keeps failing.
func TestNotReadyWhileAChangeOfTheDirectoryIsPending(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.dir.changed()
	if r.c.Ready() {
		t.Error("ready with a pending change")
	}
	src.set(func(p *testPlatform) { p.err = errors.New("not connected") })
	if err := r.refresh(); err == nil || r.c.Ready() {
		t.Errorf("failed refresh: err %v, ready %v", err, r.c.Ready())
	}
	src.set(func(p *testPlatform) { p.err = nil })
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("not ready after a refresh: %v", err)
	}
}

// A change during a refresh may be missing from what that refresh read: only the next one
// makes the catalog ready.
func TestAChangeDuringARefreshNeedsAnother(t *testing.T) {
	r := connected(t, house())
	if err := r.refreshDuring(r.dir.changed); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready although the directory changed during the refresh")
	}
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

var _ platform.DirectoryHost = (*Catalog)(nil)
