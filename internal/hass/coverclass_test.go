// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The class of a cover comes from the entity registry (#276): what the user set in Home
// Assistant, else what the integration gave it; the state attribute never counts.
func TestRegistryClassPrefersTheUsersSetting(t *testing.T) {
	for _, tc := range []struct {
		entry RegistryClass
		want  string
	}{
		{RegistryClass{DeviceClass: "garage", OriginalDeviceClass: "blind"}, "garage"},
		{RegistryClass{DeviceClass: "blind", OriginalDeviceClass: "garage"}, "blind"},
		{RegistryClass{OriginalDeviceClass: "garage"}, "garage"},
		{RegistryClass{DeviceClass: "shutter"}, "shutter"},
		{RegistryClass{}, ""},
	} {
		if got := tc.entry.Class(); got != tc.want {
			t.Errorf("%+v: class %q, want %q", tc.entry, got, tc.want)
		}
	}
}

// classSource is a dirSource whose entity registry gives covers classes.
func classSource(states []State, classes map[string]RegistryClass) *dirSource {
	var entities []EntityEntry
	for id := range classes {
		entities = append(entities, EntityEntry{ID: "reg-" + id, EntityID: id})
	}
	return &dirSource{states: states, entities: entities, classes: classes}
}

// The registry decides, in both directions, and a cover without a registry entry is a
// gate whatever its state says.
func TestTheRegistryClassDecidesTheCategory(t *testing.T) {
	src := classSource([]State{
		st("cover.says_blind", "closed", map[string]any{"device_class": "blind"}),
		st("cover.says_garage", "open", map[string]any{"device_class": "garage"}),
		st("cover.user_set", "open", nil),
		st("cover.unregistered", "open", map[string]any{"device_class": "blind"}),
		st("cover.no_class", "open", map[string]any{"device_class": "shutter"}),
	}, map[string]RegistryClass{
		"cover.says_blind":  {EntityID: "cover.says_blind", OriginalDeviceClass: "garage"},
		"cover.says_garage": {EntityID: "cover.says_garage", OriginalDeviceClass: "blind"},
		"cover.user_set":    {EntityID: "cover.user_set", DeviceClass: "garage", OriginalDeviceClass: "shutter"},
		"cover.no_class":    {EntityID: "cover.no_class"},
	})
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := byID(r.lastSnapshot())
	for id, want := range map[string]string{
		"cover.says_blind": "gate", "cover.says_garage": "cover", "cover.user_set": "gate",
		"cover.unregistered": "gate", "cover.no_class": "gate",
	} {
		if got[id].Category != want {
			t.Errorf("%s: category %q, want %q", id, got[id].Category, want)
		}
	}
	// The class reading comes from the same source.
	for _, s := range r.lastSnapshot().States {
		class := s.Readings["class"].Value.Text
		want := map[string]string{"cover.says_blind": "garage", "cover.says_garage": "blind", "cover.user_set": "garage"}[s.ID]
		if class != want {
			t.Errorf("%s: class reading %q, want %q", s.ID, class, want)
		}
	}
	if asked := src.asked(); !slices.Equal(asked, []string{"cover.no_class", "cover.says_blind", "cover.says_garage", "cover.user_set"}) {
		t.Errorf("classes asked for %v, want the registered covers with a state", asked)
	}
}

// Only the covers of the fetch are asked for: registered, not disabled, with a state.
// Without any, get_entries is not called.
func TestOnlyTheCoversOfTheFetchAreAsked(t *testing.T) {
	src := &dirSource{
		states: []State{st("cover.a", "open", nil), st("cover.b", "open", nil), st("light.c", "on", nil),
			st("cover.unregistered", "open", nil), st("cover.disabled", "open", nil)},
		entities: []EntityEntry{{EntityID: "cover.a"}, {EntityID: "cover.b"}, {EntityID: "light.c"},
			{EntityID: "cover.disabled", DisabledBy: "user"}, {EntityID: "cover.no_state"}},
	}
	d, _ := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if asked := src.asked(); !slices.Equal(asked, []string{"cover.a", "cover.b"}) {
		t.Errorf("asked for %v", asked)
	}
	none := &dirSource{states: []State{st("light.c", "on", nil)}, entities: []EntityEntry{{EntityID: "light.c"}}}
	d, _ = newDir(t, none)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if none.classCalls != 0 {
		t.Errorf("get_entries called %d times without covers", none.classCalls)
	}
}

// A state event cannot lower a registered garage door to a blind: the category stays
// gate, nothing counts as a change, and the snapshot after it still says gate.
func TestAStateEventCannotLowerAGateToACover(t *testing.T) {
	garage := map[string]RegistryClass{"cover.garage_door": {EntityID: "cover.garage_door", OriginalDeviceClass: "garage"}}
	src := classSource([]State{st("cover.garage_door", "closed", nil)}, garage)
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	statuses, _ := r.count()
	n := r.logLength()
	forged := st("cover.garage_door", "open", map[string]any{"device_class": "blind"})
	d.HandleEvent(stateEvent(t, "cover.garage_door", forged))
	if after, _ := r.count(); after != statuses || requested(d) {
		t.Errorf("the forged class counted as a change: %d statuses after %d, fetch %v", after, statuses, requested(d))
	}
	if got := r.logged(n); !slices.Equal(got, []string{"update cover.garage_door=open"}) {
		t.Errorf("sent %v", got)
	}
	update := r.updates[len(r.updates)-1].States[0]
	if want := StateOf(forged, "gate", "garage", ""); !equalState(update, want) {
		t.Errorf("state %+v, want %+v", update, want)
	}
	src.set(func(f *dirSource) { f.states = []State{forged} })
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := byID(r.lastSnapshot())["cover.garage_door"].Category; got != "gate" {
		t.Errorf("snapshot after the event: %s", got)
	}
}

// A class changed in the registry comes with entity_registry_updated: counted, and the
// fetch it asks for brings the new category.
func TestARegistryClassChangeComesWithTheFetch(t *testing.T) {
	src := classSource([]State{st("cover.x", "open", nil)},
		map[string]RegistryClass{"cover.x": {EntityID: "cover.x", OriginalDeviceClass: "blind"}})
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := byID(r.lastSnapshot())["cover.x"].Category; got != "cover" {
		t.Fatalf("before: %s", got)
	}
	src.set(func(f *dirSource) {
		f.classes["cover.x"] = RegistryClass{EntityID: "cover.x", DeviceClass: "door", OriginalDeviceClass: "blind"}
	})
	before := r.lastStatus().Behind
	d.HandleEvent(Event{EventType: "entity_registry_updated"})
	if r.lastStatus().Behind != before+1 || !requested(d) {
		t.Fatalf("the registry event was not counted")
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := byID(r.lastSnapshot())["cover.x"].Category; got != "gate" {
		t.Errorf("after: %s", got)
	}
}

// A class changed in the registry while a fetch reads: its entity_registry_updated is
// counted, so the snapshot of that fetch is not current, and the fetch it asks for brings
// the new category. A state event of the cover meanwhile changes nothing of that.
func TestAClassChangeDuringAFetchComesWithTheNextFetch(t *testing.T) {
	src := classSource([]State{st("cover.x", "open", nil)},
		map[string]RegistryClass{"cover.x": {EntityID: "cover.x", OriginalDeviceClass: "blind"}})
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	src.set(func(f *dirSource) {
		f.during = func() {
			d.HandleEvent(stateEvent(t, "cover.x", st("cover.x", "closed", map[string]any{"device_class": "garage"})))
			src.set(func(f *dirSource) {
				f.classes["cover.x"] = RegistryClass{EntityID: "cover.x", OriginalDeviceClass: "garage"}
			})
			d.HandleEvent(Event{EventType: "entity_registry_updated"})
		}
	})
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev+1 || !requested(d) {
		t.Errorf("behind %d after a snapshot of %d, fetch %v; want the registry event counted and a fetch", got, rev, requested(d))
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev || requested(d) {
		t.Errorf("behind %d after the next snapshot of %d, fetch %v", got, rev, requested(d))
	}
	if got := byID(r.lastSnapshot())["cover.x"].Category; got != "gate" {
		t.Errorf("the next snapshot: %s", got)
	}
}

// A failed get_entries fails the fetch: nothing goes to the host, and Run tries again.
func TestAFailedClassReadFailsTheFetch(t *testing.T) {
	src := classSource([]State{st("cover.x", "open", nil)},
		map[string]RegistryClass{"cover.x": {EntityID: "cover.x", OriginalDeviceClass: "blind"}})
	src.fail = "classes"
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); !errors.Is(err, errDown) || !strings.Contains(err.Error(), "classes") {
		t.Fatalf("Refresh = %v", err)
	}
	if _, snapshots := r.count(); snapshots != 0 {
		t.Fatal("a snapshot went out")
	}
	src.set(func(f *dirSource) { f.fail = "" })
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := byID(r.lastSnapshot())["cover.x"].Category; got != "cover" {
		t.Errorf("after the retry: %s", got)
	}
}

func equalState(a, b platform.State) bool { return fmt.Sprint(a) == fmt.Sprint(b) }

// get_entries on the client: batches of at most maxClassesPerCall, null entries for
// entities without a registry entry, every answer checked.
func TestEntityClassesFromTheRegistry(t *testing.T) {
	f := newFakeHA(t)
	var mu sync.Mutex
	var batches []int
	f.handle(cmdGetEntries, func(m fakeMsg) (any, *CommandError) {
		ids, _ := m["entity_ids"].([]any)
		mu.Lock()
		batches = append(batches, len(ids))
		mu.Unlock()
		out := map[string]any{}
		for _, v := range ids {
			id := v.(string)
			switch {
			case strings.HasSuffix(id, "_none"):
				out[id] = nil
			case strings.HasSuffix(id, "_user"):
				out[id] = map[string]any{"entity_id": id, "device_class": "garage", "original_device_class": "blind", "name": nil}
			default:
				out[id] = map[string]any{"entity_id": id, "device_class": nil, "original_device_class": "blind", "aliases": []any{nil}}
			}
		}
		return out, nil
	})
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	ids := []string{"cover.a_user", "cover.b_none"}
	for i := range 2*maxClassesPerCall + 1 {
		ids = append(ids, fmt.Sprintf("cover.n%d", i))
	}
	got, err := c.EntityClasses(context.Background(), ids)
	if err != nil {
		t.Fatal(err)
	}
	if len(got) != len(ids)-1 {
		t.Errorf("%d entries, want %d", len(got), len(ids)-1)
	}
	if e := got["cover.a_user"]; e.Class() != "garage" || e.OriginalDeviceClass != "blind" {
		t.Errorf("cover.a_user = %+v", e)
	}
	if _, ok := got["cover.b_none"]; ok {
		t.Error("an entity without a registry entry has one")
	}
	if got["cover.n0"].Class() != "blind" {
		t.Errorf("cover.n0 = %+v", got["cover.n0"])
	}
	mu.Lock()
	defer mu.Unlock()
	if !slices.Equal(batches, []int{maxClassesPerCall, maxClassesPerCall, 3}) {
		t.Errorf("batches %v", batches)
	}
	if got, err := c.EntityClasses(context.Background(), nil); err != nil || len(got) != 0 || len(batches) != 3 {
		t.Errorf("no IDs: %v, %v, %d calls", got, err, len(batches))
	}
}

// An answer that is not what was asked for fails the read; nothing of it is used.
func TestMalformedEntityClassesFail(t *testing.T) {
	for name, answer := range map[string]any{
		"a list":                   []any{map[string]any{"entity_id": "cover.a"}},
		"a string":                 "cover.a",
		"null":                     nil,
		"an entity not asked":      map[string]any{"cover.a": nil, "cover.other": map[string]any{"entity_id": "cover.other"}},
		"another entity's":         map[string]any{"cover.a": map[string]any{"entity_id": "cover.b", "device_class": "blind"}},
		"no entity_id":             map[string]any{"cover.a": map[string]any{"device_class": "blind"}},
		"a class that is a number": map[string]any{"cover.a": map[string]any{"entity_id": "cover.a", "device_class": 7}},
		"an original as a list":    map[string]any{"cover.a": map[string]any{"entity_id": "cover.a", "original_device_class": []any{"blind"}}},
		"an entry that is text":    map[string]any{"cover.a": "blind"},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHA(t)
			f.handle(cmdGetEntries, func(fakeMsg) (any, *CommandError) { return answer, nil })
			c, _ := startClient(t, testConfig(f.url()))
			waitReady(t, c)
			if got, err := c.EntityClasses(context.Background(), []string{"cover.a"}); !errors.Is(err, ErrProtocol) || got != nil {
				t.Errorf("EntityClasses = %v, %v; want ErrProtocol", got, err)
			}
		})
	}
	t.Run("an error", func(t *testing.T) {
		f := newFakeHA(t)
		f.handle(cmdGetEntries, func(fakeMsg) (any, *CommandError) {
			return nil, &CommandError{Code: "unauthorized", Message: "Unauthorized"}
		})
		c, _ := startClient(t, testConfig(f.url()))
		waitReady(t, c)
		var cerr *CommandError
		if _, err := c.EntityClasses(context.Background(), []string{"cover.a"}); !errors.As(err, &cerr) {
			t.Errorf("EntityClasses = %v, want the command error", err)
		}
	})
}

// An answer larger than the read limit ends the connection: the read fails.
func TestOversizedEntityClassesFail(t *testing.T) {
	f := newFakeHA(t)
	f.handle(cmdGetEntries, func(fakeMsg) (any, *CommandError) {
		return map[string]any{"cover.a": map[string]any{"entity_id": "cover.a", "device_class": strings.Repeat("x", 4096)}}, nil
	})
	cfg := testConfig(f.url())
	cfg.ReadLimit = 1024
	c, _ := startClient(t, cfg)
	waitReady(t, c)
	if _, err := c.EntityClasses(context.Background(), []string{"cover.a"}); !errors.Is(err, ErrDisconnected) {
		t.Errorf("EntityClasses = %v, want ErrDisconnected", err)
	}
}

// listedCoverClasses are the device classes that only shade or close a window (#276).
var listedCoverClasses = []string{"awning", "blind", "curtain", "damper", "shade", "shutter", "window"}

// The category of a cover from any registry entry and any state: cover only if the
// registry gives it one of listedCoverClasses, else gate; the state attribute never counts, and
// a state event cannot change it.
func FuzzCoverCategory(f *testing.F) {
	f.Add("", "blind", "garage", true)
	f.Add("garage", "blind", "blind", true)
	f.Add("", "", "blind", false)
	f.Add("Blind", "", "", true)
	f.Add(" blind", "shutter", "window", true)
	f.Fuzz(func(t *testing.T, deviceClass, originalClass, stateClass string, registered bool) {
		classes := map[string]RegistryClass{}
		if registered {
			classes["cover.x"] = RegistryClass{EntityID: "cover.x", DeviceClass: deviceClass, OriginalDeviceClass: originalClass}
		}
		src := classSource([]State{st("cover.x", "open", map[string]any{"device_class": stateClass})}, classes)
		d, r := newDir(t, src)
		if err := d.Refresh(context.Background()); err != nil {
			t.Fatal(err)
		}
		effective := ""
		if registered {
			effective = originalClass
			if deviceClass != "" {
				effective = deviceClass
			}
		}
		want := "gate"
		if slices.Contains(listedCoverClasses, effective) {
			want = "cover"
		}
		if got := byID(r.lastSnapshot())["cover.x"].Category; got != want {
			t.Fatalf("category %q, want %q (registry %q/%q, registered %v, state %q)", got, want, deviceClass, originalClass, registered, stateClass)
		}
		statuses, _ := r.count()
		d.HandleEvent(stateEvent(t, "cover.x", st("cover.x", "closed", map[string]any{"device_class": stateClass + "x"})))
		if after, _ := r.count(); after != statuses {
			t.Fatal("a state event changed the category")
		}
	})
}
