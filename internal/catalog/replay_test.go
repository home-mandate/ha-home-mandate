// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// freshSyncDiff describes how r's catalog differs from a catalog that loads src in one
// full sync through the adapter; empty if not at all. Critical marks and unresolved
// renames are not on the platform, so a fresh catalog could not know them: it reads
// them from the catalog's marks and aliases, and the rest of every device is compared as
// well.
func freshSyncDiff(tb testing.TB, r *rig, src *testPlatform) (string, error) {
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

// unseenDiff is freshSyncDiff, except that a device may be missing whose resource is not
// in the catalog's directory yet: the adapter has asked for the fetch that brings it,
// and until then it is denied; and the names may differ: a new name comes with the fetch
// the adapter asked for, and decides nothing. Everything else the catalog offers must
// match.
func unseenDiff(tb testing.TB, r *rig, src *testPlatform) (string, error) {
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
	// Areas that only missed devices are in (an area only a resource names exists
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

// houseWithFloors is house() with two rooms on a floor.
func houseWithFloors() *testPlatform {
	src := house()
	src.areas = []platform.Area{{ID: "kitchen", Name: "Küche", Parent: "floor:ground"}, {ID: "hallway", Name: "Flur", Parent: "floor:ground"},
		{ID: "porch", Name: "Veranda"}, {ID: "garden", Name: "Garten"}, {ID: "floor:ground", Name: "Erdgeschoss", Floor: true}}
	return src
}

// moveTo puts the resource id of p into room.
func moveTo(p *testPlatform, id, room string) {
	p.resources = withResource(p.resources, id, func(r *platform.Resource) { r.Areas = []string{room} })
}

// renamed gives the resource old of p the ID id; its identity and its state stay.
func renamed(p *testPlatform, old, id string) {
	p.resources = withResource(p.resources, old, func(r *platform.Resource) { r.ID = id })
	if s, ok := stateOf(p.states, old); ok {
		s.ID = id
		p.states = withState(withoutState(p.states, old), s)
	}
}

// How the gateway brings the catalog up to date after a step of the platform.
const (
	eventsOnly       = iota // the state events apply
	refreshAfterward        // the directory changed: the adapter fetches it
	reconnect               // the connection was lost and made again: a fetch on connect
)

// replayStep is one change of the platform and the messages an adapter sends for it.
type replayStep struct {
	name   string
	change func(*testPlatform)
	events func(*testAdapter)
	sync   int
}

func replaySteps() []replayStep {
	kitchen := with(on("light.kitchen", "on"), "brightness", percent(78))
	return []replayStep{{
		name: "states change",
		change: func(p *testPlatform) {
			p.states = withState(withState(p.states, kitchen), on("sensor.temperature", "22.0"))
		},
		events: func(a *testAdapter) {
			a.state(kitchen)
			a.state(on("sensor.temperature", "22.0"))
		},
	}, {
		name: "a new resource appears",
		change: func(p *testPlatform) {
			p.resources = append(slices.Clone(p.resources), platform.Resource{ID: "light.hallway", Identity: "reg-light.hallway", Category: "light", Areas: []string{"hallway"}})
			p.states = withState(p.states, on("light.hallway", "off"))
		},
		events: func(a *testAdapter) {
			a.changed()
			a.state(on("light.hallway", "off"))
		},
		sync: refreshAfterward,
	}, {
		name:   "the state of a resource is gone",
		change: func(p *testPlatform) { p.states = withoutState(p.states, "switch.pool_pump") },
		events: func(a *testAdapter) { a.gone("switch.pool_pump") },
	}, {
		name: "a resource is deleted",
		change: func(p *testPlatform) {
			p.resources = withoutResource(p.resources, "camera.porch")
			p.states = withoutState(p.states, "camera.porch")
		},
		events: func(a *testAdapter) {
			a.changed()
			a.gone("camera.porch")
		},
		sync: refreshAfterward,
	}, {
		name: "two resources are renamed, their identities kept",
		change: func(p *testPlatform) {
			renamed(p, "light.kitchen", "light.kitchen_ceiling")
			renamed(p, "lock.front_door", "lock.front_door_main")
		},
		events: func(a *testAdapter) {
			for old, s := range map[string]platform.State{
				"light.kitchen":   with(on("light.kitchen_ceiling", "on"), "brightness", percent(78)),
				"lock.front_door": on("lock.front_door_main", "locked"),
			} {
				a.changed()
				a.gone(old)
				a.state(s)
			}
		},
		sync: refreshAfterward,
	}, {
		name:   "a resource moves to another area",
		change: func(p *testPlatform) { moveTo(p, "light.hallway", "kitchen") },
		events: (*testAdapter).changed,
		sync:   refreshAfterward,
	}, {
		name:   "the lock moves to another area",
		change: func(p *testPlatform) { moveTo(p, "lock.front_door_main", "garden") },
		events: (*testAdapter).changed,
		sync:   refreshAfterward,
	}, {
		name: "an area moves to a new floor",
		change: func(p *testPlatform) {
			p.areas = append(slices.Clone(p.areas), platform.Area{ID: "floor:upstairs", Name: "Obergeschoss", Floor: true})
			p.areas[3].Parent = "floor:upstairs"
		},
		events: func(a *testAdapter) {
			a.changed()
			a.changed()
		},
		sync: refreshAfterward,
	}, {
		name: "a resource is switched off: it leaves the directory",
		change: func(p *testPlatform) {
			p.resources = withoutResource(p.resources, "light.kitchen_ceiling")
			p.states = withoutState(p.states, "light.kitchen_ceiling")
		},
		events: func(a *testAdapter) {
			a.changed()
			a.gone("light.kitchen_ceiling")
		},
		sync: refreshAfterward,
	}, {
		name: "states change and a resource is renamed while disconnected",
		change: func(p *testPlatform) {
			p.states = withoutState(withState(p.states, on("climate.living_room", "off")), "media_player.tv")
			renamed(p, "lock.front_door_main", "lock.entrance")
		},
		events: func(*testAdapter) {},
		sync:   reconnect,
	}}
}

// A catalog kept current by events must offer what a fresh full sync of the same platform
// offers, at every point it is ready: otherwise a decision depends on the
// history of events instead of on the household as it is.
func TestReplayedEventsMatchAFreshSync(t *testing.T) {
	src := houseWithFloors()
	r := connected(t, src)
	r.c.SetAliases(newTestAliases())
	r.c.SetMarks(holdingMarks{"lock.front_door": true})
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	for _, step := range replaySteps() {
		if step.sync == reconnect {
			r.dir.disconnected()
		}
		src.set(step.change)
		step.events(r.dir)
		switch step.sync {
		case refreshAfterward:
			if r.c.Ready() {
				t.Fatalf("%s: ready before the refresh of a change", step.name)
			}
		case reconnect:
			r.dir.reconnected()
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

// Events that arrive while the refresh of a change reads must not be lost or overwritten
// by the older snapshot, and a change among them needs one more refresh: afterwards the
// catalog is what a fresh sync gives.
func TestEventsDuringARefreshMatchAFreshSync(t *testing.T) {
	src := houseWithFloors()
	r := loaded(t, src)

	src.set(func(p *testPlatform) { moveTo(p, "lock.front_door", "garden") })
	r.dir.changed()
	err := r.refreshDuring(func() {
		kitchen, fan := on("light.kitchen", "on"), on("switch.no_state", "on")
		src.set(func(p *testPlatform) {
			p.states = withoutState(withState(withState(p.states, kitchen), fan), "switch.pool_pump")
			moveTo(p, "light.kitchen", "hallway")
		})
		r.dir.state(kitchen)
		r.dir.state(fan)
		r.dir.gone("switch.pool_pump")
		r.dir.changed()
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Fatal("ready although the directory changed during the refresh")
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" {
		t.Errorf("light.kitchen = %+v; want the event on top of the older read", d)
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("after the next refresh: err %v, ready %v", err, r.c.Ready())
	}
	if diff, err := freshSyncDiff(t, r, src); err != nil || diff != "" {
		t.Errorf("catalog differs from a fresh sync: diff %q, err %v", diff, err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); stateText(d) != "on" || !slices.Equal(d.Areas, []string{"hallway", "floor:ground"}) {
		t.Errorf("light.kitchen = %+v; want on, in the hallway", d)
	}
}

// An event the adapter could not read may stand for a change the catalog missed: the
// states stay, and the catalog is not ready until a refresh has read the platform again.
func TestALostEventInvalidatesTheCatalog(t *testing.T) {
	src := house()
	r := loaded(t, src)
	src.set(func(p *testPlatform) { p.states = withState(p.states, on("light.kitchen", "on")) })
	r.dir.lost()
	if d, ok := r.c.Lookup("light.kitchen"); !ok || stateText(d) != "off" {
		t.Errorf("light.kitchen = %+v, %v; want it unchanged", d, ok)
	}
	if r.c.Ready() {
		t.Error("ready after a lost event")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("after the refresh: err %v, ready %v", err, r.c.Ready())
	}
	if diff, err := freshSyncDiff(t, r, src); err != nil || diff != "" {
		t.Errorf("catalog differs from a fresh sync: diff %q, err %v", diff, err)
	}
}

// A state that is gone removes the device at once; the directory follows with the next
// snapshot. The removal changes no decision (a resource without a state is denied), so
// the catalog stays ready.
func TestAGoneStateRemovesTheDevice(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.dir.gone("light.kitchen")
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
// gate, before and after the next snapshot: the directory says the category (#276).
func TestARemovedResourceBackWithAnotherClass(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.dir.gone("cover.garage_door")
	r.dir.state(with(on("cover.garage_door", "closed"), "class", text("blind")))
	if d, _ := r.c.Lookup("cover.garage_door"); !r.c.Ready() || d.Category != "gate" {
		t.Errorf("back as %+v, ready %v; want the gate", d, r.c.Ready())
	}
	src.states = withState(src.states, with(on("cover.garage_door", "closed"), "class", text("blind")))
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v, ready %v", err, r.c.Ready())
	}
	if d, _ := r.c.Lookup("cover.garage_door"); d.Category != "gate" {
		t.Errorf("lowered by the snapshot: %+v", d)
	}
}

// After a lost connection, events may be missing: the catalog must not be ready until a
// refresh has read the platform after it. A connection lost while a refresh fetches
// counts like a change: that refresh no longer makes the catalog ready, the next
// one after the reconnect does.
func TestADisconnectDuringARefreshKeepsTheCatalogNotReady(t *testing.T) {
	src := house()
	r := connected(t, src)
	err := r.refreshDuring(func() {
		r.dir.disconnected()
		// While disconnected the light turns on; the event is lost.
		src.set(func(p *testPlatform) { p.states = withState(p.states, on("light.kitchen", "on")) })
		r.dir.reconnected()
	})
	if err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready on the states fetched before the disconnect")
	}
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	if d, _ := r.c.Lookup("light.kitchen"); !r.c.Ready() || stateText(d) != "on" {
		t.Errorf("after the next refresh: ready %v, light.kitchen %q; want ready, on", r.c.Ready(), stateText(d))
	}
}

// reconnected runs once the subscriptions of a new connection are confirmed. A refresh
// that started before that (a retry or the periodic one, right after the connection came
// up) may have fetched states without the events that follow: it must not make the
// catalog ready.
func TestReconnectedDuringARefreshKeepsTheCatalogNotReady(t *testing.T) {
	src := house()
	r := connected(t, src)
	if err := r.refreshDuring(func() { r.dir.reconnected() }); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready on states fetched before the subscriptions were confirmed")
	}
}

// From a lost connection until the next one's subscriptions are confirmed, no refresh
// makes the catalog ready: a retry or the periodic refresh that starts in between reads
// the platform while events are still missing. After reconnected the next refresh does.
func TestNoRefreshBetweenDisconnectedAndReconnectedMakesTheCatalogReady(t *testing.T) {
	r := loaded(t, house())
	if !r.c.Ready() {
		t.Fatal("not ready")
	}
	r.dir.disconnected()
	if r.c.Ready() {
		t.Error("ready after disconnected")
	}
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("a refresh between disconnected and reconnected made the catalog ready")
	}
	r.dir.reconnected()
	if r.c.Ready() {
		t.Error("ready after reconnected before a refresh")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after reconnected: ready %v, %v", r.c.Ready(), err)
	}
}

// A new catalog has no connection yet whose subscriptions are confirmed: a refresh before
// the first reconnected (one triggered by an early change, say) does not make it
// ready, the first refresh after it does.
func TestANewCatalogIsNotReadyBeforeItsFirstConnection(t *testing.T) {
	r := newRig(t, house())
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	if r.c.Ready() {
		t.Error("ready before the first connection's subscriptions were confirmed")
	}
	r.dir.reconnected()
	if r.c.Ready() {
		t.Error("ready after reconnected before a refresh")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after reconnected: ready %v, %v", r.c.Ready(), err)
	}
}

// The first status of a new connection carries what the ended one may have missed, also from
// an adapter that says nothing of lost events (Status.Missed): a snapshot from before it is
// neither read nor decided on.
func TestTheFirstStatusOfAConnectionCountsAsMissed(t *testing.T) {
	c, h := hostCatalog(t)
	from := func(rev uint64) platform.Snapshot {
		s := hostHouse()
		s.Rev = rev
		return s
	}
	if ack := h.Directory(from(1)); ack.NeedFull || !c.Ready() {
		t.Fatalf("first snapshot: %+v, ready %v", ack, c.Ready())
	}
	h.Status(platform.Status{Connected: false})
	h.Status(platform.Status{Connected: true, Behind: 5})
	if ack := h.Directory(from(4)); ack.NeedFull {
		t.Fatalf("snapshot refused: %+v", ack)
	}
	if c.Readable() || c.Ready() {
		t.Errorf("readable %v, ready %v on a snapshot from before the connection", c.Readable(), c.Ready())
	}
	h.Status(platform.Status{Connected: true, Behind: 6})
	if ack := h.Directory(from(5)); ack.NeedFull || !c.Readable() || c.Ready() {
		t.Errorf("a snapshot of the connection, one change behind: %+v, readable %v, ready %v", ack, c.Readable(), c.Ready())
	}
}

// A connection lost and made again without a refresh in between leaves the catalog not
// ready: events may be missing from the snapshot read before the loss.
func TestAReconnectRightAfterADisconnectNeedsARefresh(t *testing.T) {
	r := loaded(t, house())
	r.dir.disconnected()
	r.dir.reconnected()
	if r.c.Ready() {
		t.Error("ready on the snapshot read before the connection was lost")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Errorf("refresh after reconnected: ready %v, %v", r.c.Ready(), err)
	}
}
