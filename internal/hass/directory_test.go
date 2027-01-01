// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// dirSource is a scriptable Home Assistant for the directory.
type dirSource struct {
	mu       sync.Mutex
	states   []State
	entities []EntityEntry
	devices  []Device
	areas    []Area
	floors   []Floor
	// classes are the registry classes get_entries gives, by entity ID.
	classes map[string]RegistryClass
	// fail is the call that fails: states, entities, classes, devices, areas or floors.
	fail  string
	calls int
	// classCalls counts the get_entries calls; lastAsked are the IDs of the last one.
	classCalls int
	lastAsked  []string
	// during runs once inside GetStates, after the states were read.
	during func()
}

var errDown = errors.New("not connected")

func (f *dirSource) failing(call string) error {
	if f.fail == call || f.fail == "all" {
		return errDown
	}
	return nil
}

func (f *dirSource) GetStates(context.Context) ([]State, error) {
	f.mu.Lock()
	f.calls++
	states, err, during := f.states, f.failing("states"), f.during
	f.during = nil
	f.mu.Unlock()
	if during != nil {
		during()
	}
	return states, err
}

func (f *dirSource) ListEntities(context.Context) ([]EntityEntry, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.entities, f.failing("entities")
}

func (f *dirSource) EntityClasses(_ context.Context, ids []string) (map[string]RegistryClass, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.classCalls++
	f.lastAsked = slices.Clone(ids)
	if err := f.failing("classes"); err != nil {
		return nil, err
	}
	out := map[string]RegistryClass{}
	for _, id := range ids {
		if c, ok := f.classes[id]; ok {
			out[id] = c
		}
	}
	return out, nil
}

// asked are the IDs of the last get_entries call, sorted.
func (f *dirSource) asked() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Sorted(slices.Values(f.lastAsked))
}

func (f *dirSource) ListDevices(context.Context) ([]Device, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.devices, f.failing("devices")
}

func (f *dirSource) ListAreas(context.Context) ([]Area, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.areas, f.failing("areas")
}

func (f *dirSource) ListFloors(context.Context) ([]Floor, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.floors, f.failing("floors")
}

func (f *dirSource) set(fn func(*dirSource)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *dirSource) fetches() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.calls
}

// recorder is a host and a state sink that records what it gets, in order.
type recorder struct {
	mu        sync.Mutex
	log       []string
	statuses  []platform.Status
	snapshots []platform.Snapshot
	updates   []platform.StateUpdate
	// needFull: the answer to every snapshot.
	needFull bool
	// onDirectory runs inside Directory, before it records the snapshot.
	onDirectory func()
	// statesAck: the answer to every state update.
	statesAck platform.Ack
}

func (r *recorder) note(s string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, s)
}

func (r *recorder) Status(s platform.Status) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, "status")
	r.statuses = append(r.statuses, s)
}

func (r *recorder) Directory(s platform.Snapshot) platform.Ack {
	r.mu.Lock()
	fn := r.onDirectory
	r.onDirectory = nil
	r.mu.Unlock()
	if fn != nil {
		fn()
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	r.log = append(r.log, "directory")
	r.snapshots = append(r.snapshots, s)
	return platform.Ack{NeedFull: r.needFull}
}

func (r *recorder) Changed(platform.Update) platform.Ack {
	panic("the Home Assistant adapter sends no updates")
}

// States records a state update in the log as "update", followed by id=state of every
// state and -id of every ID gone.
func (r *recorder) States(u platform.StateUpdate) platform.Ack {
	r.mu.Lock()
	defer r.mu.Unlock()
	entry := "update"
	for _, s := range u.States {
		entry += " " + s.ID + "=" + s.Readings["state"].Value.Text
	}
	for _, id := range u.Gone {
		entry += " -" + id
	}
	r.log = append(r.log, entry)
	r.updates = append(r.updates, u)
	return r.statesAck
}

// logged returns the log since entry n.
func (r *recorder) logged(n int) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return slices.Clone(r.log[n:])
}

// logLength is the length of the log.
func (r *recorder) logLength() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.log)
}

func (r *recorder) lastStatus() platform.Status {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.statuses[len(r.statuses)-1]
}

func (r *recorder) lastSnapshot() platform.Snapshot {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.snapshots[len(r.snapshots)-1]
}

func (r *recorder) count() (statuses, snapshots int) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.statuses), len(r.snapshots)
}

// kitchen are the attributes of the kitchen light of dirHouse that the directory has.
var kitchen = map[string]any{"friendly_name": "Kitchen"}

func st(id, state string, attrs map[string]any) State {
	return State{EntityID: id, State: state, Attributes: attrs}
}

func dirHouse() *dirSource {
	return &dirSource{
		states: []State{
			st("light.kitchen", "off", map[string]any{"friendly_name": "Kitchen"}),
			st("switch.pool_pump", "on", nil),
			st("cover.garage_door", "closed", map[string]any{"device_class": "garage"}),
			st("cover.blinds", "open", map[string]any{"device_class": "blind"}),
			st("lock.front_door", "locked", nil),
			st("camera.porch", "idle", nil),
			st("switch.disabled", "off", nil),
			st("sensor.nowhere", "1", nil),
		},
		entities: []EntityEntry{
			{ID: "reg-kitchen", EntityID: "light.kitchen", AreaID: "kitchen"},
			{ID: "reg-lock", EntityID: "lock.front_door", DeviceID: "d-lock"},
			{ID: "reg-cam", EntityID: "camera.porch", DeviceID: "d-cam", AreaID: "porch"},
			{ID: "reg-disabled", EntityID: "switch.disabled", DisabledBy: "user", AreaID: "kitchen"},
			{ID: "reg-no-state", EntityID: "light.no_state", AreaID: "kitchen"},
			{ID: "bad registry id", EntityID: "cover.blinds", AreaID: "attic"},
			{EntityID: "sensor.nowhere", AreaID: "not an area"},
		},
		devices: []Device{{ID: "d-lock", AreaID: "hallway"}, {ID: "d-cam", AreaID: "garden"}},
		areas: []Area{{AreaID: "kitchen", Name: "Küche", FloorID: "ground"}, {AreaID: "hallway", Name: "Flur", FloorID: "upstairs"},
			{AreaID: "porch", Name: "Veranda"}, {AreaID: "garden", Name: "Garten", FloorID: "bad floor"}, {AreaID: "", Name: "broken"},
			{AreaID: "kitchen", Name: "again"}},
		floors:  []Floor{{FloorID: "ground", Name: "Erdgeschoss"}},
		classes: map[string]RegistryClass{"cover.blinds": {EntityID: "cover.blinds", OriginalDeviceClass: "blind"}},
	}
}

// newDir returns an adapter on src attached to a recorder, connected, with the request of
// Reconnected taken, so that the test decides when it fetches.
func newDir(t *testing.T, src DirectorySource) (*Directory, *recorder) {
	t.Helper()
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src})
	d.Attach(r)
	d.Reconnected(context.Background(), true)
	<-d.refresh
	return d, r
}

func requested(d *Directory) bool {
	select {
	case <-d.refresh:
		return true
	default:
		return false
	}
}

// anything is a vocabulary with every category and every action.
type anything struct{}

func (anything) Category(string) bool       { return true }
func (anything) Action(string, string) bool { return true }

var everything anything

func byID(s platform.Snapshot) map[string]platform.Resource {
	out := map[string]platform.Resource{}
	for _, r := range s.Resources {
		out[r.ID] = r
	}
	return out
}

func TestCategoriesFollowTheVocabulary(t *testing.T) {
	for id, want := range map[string]string{
		"light.a": "light", "switch.a": "switch", "climate.a": "climate", "lock.a": "lock", "alarm_control_panel.a": "alarm",
		"camera.a": "camera", "media_player.a": "media", "sensor.a": "sensor", "binary_sensor.a": "sensor", "scene.a": "scene",
		"script.a": "script", "number.a": "other", "person.a": "other", "light": "light", "": "other",
	} {
		if got := Category(id, ""); got != want {
			t.Errorf("Category(%q) = %s, want %s", id, got, want)
		}
	}
}

// Covers that may close an entrance are gates: garage doors, gates, doors, covers
// without a class, which Home Assistant gives cover groups and many templates, and every
// class not known to only shade or close a window. Only those classes, exactly as Home
// Assistant writes them, are covers (#276).
func TestCoversThatMayBeAnEntranceAreGates(t *testing.T) {
	for class, want := range map[string]string{
		"garage": "gate", "gate": "gate", "door": "gate", "": "gate",
		"awning": "cover", "blind": "cover", "curtain": "cover", "damper": "cover",
		"shade": "cover", "shutter": "cover", "window": "cover",
		"unknown": "gate", "Garage": "gate", "BLIND": "gate", "Blind": "gate", " blind": "gate", "blind ": "gate",
		"blinds": "gate", "window\x00": "gate",
	} {
		if got := Category("cover.x", class); got != want {
			t.Errorf("Category(cover, %q) = %s, want %s", class, got, want)
		}
	}
	if got := Category("switch.door", "door"); got != "switch" {
		t.Errorf("a switch is no cover: %s", got)
	}
	if got := Category("light.x", "blind"); got != "light" {
		t.Errorf("the class does not change another domain: %s", got)
	}
}

func TestLongFloorIDsAreShortenedStably(t *testing.T) {
	fits := strings.Repeat("f", 58)
	if got := FloorArea(fits); got != "floor:"+fits {
		t.Errorf("58 characters: %q", got)
	}
	long := strings.Repeat("f", 59)
	got := FloorArea(long)
	if len(got) != 64 || !strings.HasPrefix(got, "floor:") || got != FloorArea(long) || got[47] != '~' {
		t.Errorf("59 characters: %q (%d)", got, len(got))
	}
	if !strings.HasPrefix(got, "floor:"+strings.Repeat("f", 41)+"~") {
		t.Errorf("59 characters: %q keeps not the beginning", got)
	}
	other := strings.Repeat("f", 58) + "g"
	if FloorArea(other) == got {
		t.Error("two long floor IDs share an area")
	}
	if FloorArea(fits) == got {
		t.Error("a long floor ID collides with its prefix")
	}
	if !identifier(got, platform.MaxAreaLength) {
		t.Fatalf("shortened ID %q is no area identifier", got)
	}
}

func TestIdentifier(t *testing.T) {
	for s, want := range map[string]bool{"a": true, "": false, "a b": false, "a\x7f": false, "~!": true, "\x21": true, "\x20": false,
		"ü": false, strings.Repeat("a", 4): true, strings.Repeat("a", 5): false} {
		if got := identifier(s, 4); got != want {
			t.Errorf("identifier(%q) = %v", s, got)
		}
	}
}

func TestShownNames(t *testing.T) {
	if got := shown("K\xffü"); got != "K\uFFFDü" {
		t.Errorf("invalid UTF-8: %q", got)
	}
	exact := strings.Repeat("a", platform.MaxNameBytes)
	if shown(exact) != exact {
		t.Error("a name at the limit was cut")
	}
	long := strings.Repeat("a", platform.MaxNameBytes-1) + "ü"
	if got := shown(long); got != strings.Repeat("a", platform.MaxNameBytes-1) {
		t.Errorf("a name over the limit is cut at a character: %d bytes", len(got))
	}
}

// The snapshot of a fetch: every entity with a state that is not disabled, with its
// registry ID as identity, its friendly_name, category and areas: of the entity, else of
// its device, and the floor of that area.
func TestTheSnapshotMapsHomeAssistant(t *testing.T) {
	d, r := newDir(t, dirHouse())
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := r.lastSnapshot()
	want := map[string]platform.Resource{
		"light.kitchen":     {ID: "light.kitchen", Identity: "reg-kitchen", Name: "Kitchen", Category: "light", Areas: []string{"kitchen", "floor:ground"}},
		"switch.pool_pump":  {ID: "switch.pool_pump", Category: "switch"},
		"cover.garage_door": {ID: "cover.garage_door", Category: "gate"},
		"cover.blinds":      {ID: "cover.blinds", Category: "cover", Areas: []string{"attic"}},
		"lock.front_door":   {ID: "lock.front_door", Identity: "reg-lock", Category: "lock", Areas: []string{"hallway", "floor:upstairs"}},
		"camera.porch":      {ID: "camera.porch", Identity: "reg-cam", Category: "camera", Areas: []string{"porch"}},
		"sensor.nowhere":    {ID: "sensor.nowhere", Category: "sensor", Areas: []string{"not~a462496f8c03ac49"}},
	}
	got := byID(s)
	if len(got) != len(want) || len(s.Resources) != len(want) {
		t.Errorf("resources %v, want %d", s.Resources, len(want))
	}
	for id, w := range want {
		if g := got[id]; g.Identity != w.Identity || g.Name != w.Name || g.Category != w.Category || !slices.Equal(g.Areas, w.Areas) {
			t.Errorf("%s = %+v\nwant %+v", id, g, w)
		}
	}
	wantAreas := []platform.Area{{ID: "attic", Name: "attic"}, {ID: "floor:bad~65bec748f8f17cb2", Name: "bad floor", Floor: true},
		{ID: "floor:ground", Name: "Erdgeschoss", Floor: true},
		{ID: "floor:upstairs", Name: "upstairs", Floor: true}, {ID: "garden", Name: "Garten", Parent: "floor:bad~65bec748f8f17cb2"},
		{ID: "hallway", Name: "Flur", Parent: "floor:upstairs"}, {ID: "kitchen", Name: "Küche", Parent: "floor:ground"},
		{ID: "not~a462496f8c03ac49", Name: "not an area"}, {ID: "porch", Name: "Veranda"}}
	if !slices.Equal(s.Areas, wantAreas) {
		t.Errorf("areas = %+v\nwant %+v", s.Areas, wantAreas)
	}
	if _, rejected, err := platform.Check(s, everything); err != nil || len(rejected) != 0 {
		t.Errorf("Check: %v, %v", rejected, err)
	}
}

// The limits of the directory are kept by the adapter where Home Assistant does not:
// names are cut, and area and floor IDs that are no area identifier are reshaped, never
// left out: every entity keeps its area and its floor. The log counts them, without IDs.
func TestTheSnapshotKeepsTheLimits(t *testing.T) {
	long := strings.Repeat("ä", platform.MaxNameBytes)
	tooLong, spaced, german := strings.Repeat("a", 65), "living room", "küche"
	src := &dirSource{
		states: []State{st("light.a", "on", map[string]any{"friendly_name": long}), st("light.b", "on", nil),
			st("light.c", "on", nil), st("light.d", "on", nil), st("light.e", "on", nil)},
		entities: []EntityEntry{{ID: "r-a", EntityID: "light.a", AreaID: "x"}, {ID: "r-b", EntityID: "light.b", AreaID: german},
			{ID: "r-c", EntityID: "light.c", AreaID: tooLong}, {ID: "r-d", EntityID: "light.d", AreaID: spaced},
			{ID: "r-e", EntityID: "light.e", AreaID: "unlisted ä"}},
		areas: []Area{{AreaID: "x", Name: long, FloorID: "y"}, {AreaID: german, Name: "Küche", FloorID: "erdgeschoß"},
			{AreaID: tooLong, FloorID: "y"}, {AreaID: spaced, FloorID: "y"}, {AreaID: "", Name: "no id"}},
		floors: []Floor{{FloorID: "y", Name: long}, {FloorID: "erdgeschoß", Name: "EG"}, {FloorID: "", Name: "no id"}},
	}
	var logs bytes.Buffer
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	d.Attach(r)
	d.Reconnected(context.Background(), true)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := r.lastSnapshot()
	if _, rejected, err := platform.Check(s, everything); err != nil || len(rejected) != 0 {
		t.Fatalf("Check: %v, %v", rejected, err)
	}
	kitchen, _ := areaIdentifier("", german)
	ground := FloorArea("erdgeschoß")
	room, _ := areaIdentifier("", spaced)
	unlisted, _ := areaIdentifier("", "unlisted ä")
	shortened, _ := areaIdentifier("", tooLong)
	for id, want := range map[string][]string{
		"light.a": {"x", "floor:y"}, "light.b": {kitchen, ground}, "light.c": {shortened, "floor:y"},
		"light.d": {room, "floor:y"}, "light.e": {unlisted},
	} {
		if got := byID(s)[id]; !slices.Equal(got.Areas, want) {
			t.Errorf("%s areas %v, want %v", id, got.Areas, want)
		}
	}
	if a := byID(s)["light.a"]; len(a.Name) > platform.MaxNameBytes {
		t.Errorf("light.a name %d bytes", len(a.Name))
	}
	for _, want := range []string{"k~", "living~", "unlisted~", "floor:erdgescho~"} {
		if !slices.ContainsFunc(s.Areas, func(a platform.Area) bool { return strings.HasPrefix(a.ID, want) }) {
			t.Errorf("no area %s…: %+v", want, s.Areas)
		}
	}
	if len(s.Areas) != 7 {
		t.Errorf("%d areas, want 7: %+v", len(s.Areas), s.Areas)
	}
	// Reshaped: küche, the long one, living room, erdgeschoß and the unlisted area.
	if out := logs.String(); !strings.Contains(out, "count=5") || strings.Contains(out, "living") || strings.Contains(out, "erdgesch") {
		t.Errorf("log: %s", out)
	}
	// Valid IDs only: nothing to log.
	logs.Reset()
	src.set(func(f *dirSource) { f.areas, f.floors, f.entities = f.areas[:1], f.floors[:1], f.entities[:1] })
	if err := d.Refresh(context.Background()); err != nil || logs.Len() != 0 {
		t.Errorf("refresh %v, log %q", err, logs.String())
	}
}

func TestAreaIdentifiers(t *testing.T) {
	for _, tc := range []struct{ prefix, raw, want string }{
		{"", "kitchen", "kitchen"},
		{FloorPrefix, "ground", "floor:ground"},
		{"", "küche", "k~"},
		{"", "living room", "living~"},
		{"", " x", "~"},
		{"", strings.Repeat("a", 64), strings.Repeat("a", 64)},
		{"", strings.Repeat("a", 65), strings.Repeat("a", 47) + "~"},
		{FloorPrefix, "erdgeschoß", "floor:erdgescho~"},
	} {
		got, reshaped := areaIdentifier(tc.prefix, tc.raw)
		if !strings.HasPrefix(got, tc.want) || !identifier(got, platform.MaxAreaLength) || reshaped != (got != tc.prefix+tc.raw) {
			t.Errorf("areaIdentifier(%q, %q) = %q, %v", tc.prefix, tc.raw, got, reshaped)
		}
		if reshaped && len(got) != len(tc.want)+hashLength {
			t.Errorf("areaIdentifier(%q, %q) = %q: not prefix and hash", tc.prefix, tc.raw, got)
		}
		if again, _ := areaIdentifier(tc.prefix, tc.raw); again != got {
			t.Errorf("not stable: %q, %q", got, again)
		}
	}
	a, _ := areaIdentifier("", "living room")
	b, _ := areaIdentifier("", "living  room")
	if a == b {
		t.Error("two IDs reshaped alike")
	}
}

// An area and a floor with the same ID, or an entity's unlisted area with the ID of a
// floor, are not told apart by dropping one: the snapshot names the area twice and is
// refused (fail closed).
func TestClashingAreasRefuseTheSnapshot(t *testing.T) {
	for name, src := range map[string]*dirSource{
		"an area with a floor's ID": {states: []State{st("light.a", "on", nil)},
			entities: []EntityEntry{{ID: "r-a", EntityID: "light.a", AreaID: "x"}},
			areas:    []Area{{AreaID: "x", FloorID: "y"}, {AreaID: "floor:y", Name: "clash"}}},
		"an unlisted area with a floor's ID": {states: []State{st("light.a", "on", nil), st("light.b", "on", nil)},
			entities: []EntityEntry{{ID: "r-a", EntityID: "light.a", AreaID: "x"}, {ID: "r-b", EntityID: "light.b", AreaID: "floor:y"}},
			areas:    []Area{{AreaID: "x", FloorID: "y"}}},
		"a valid area with a reshaped area's ID": {states: []State{st("light.a", "on", nil)},
			entities: []EntityEntry{{ID: "r-a", EntityID: "light.a", AreaID: "x"}},
			areas:    []Area{{AreaID: "küche"}, {AreaID: func() string { id, _ := areaIdentifier("", "küche"); return id }()}}},
	} {
		t.Run(name, func(t *testing.T) {
			d, r := newDir(t, src)
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if _, _, err := platform.Check(r.lastSnapshot(), everything); !errors.Is(err, platform.ErrAreas) {
				t.Errorf("Check: %v, want ErrAreas", err)
			}
		})
	}
	// The same area listed twice, and many entities in a clashing area, name it once more
	// only.
	src := &dirSource{states: []State{st("light.a", "on", nil), st("light.b", "on", nil), st("light.c", "on", nil)},
		entities: []EntityEntry{{EntityID: "light.a", AreaID: "x"}, {EntityID: "light.b", AreaID: "floor:y"}, {EntityID: "light.c", AreaID: "floor:y"}},
		areas:    []Area{{AreaID: "x", FloorID: "y"}, {AreaID: "x", Name: "again", FloorID: "z"}}}
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.lastSnapshot().Areas; len(got) != 3 || got[0].ID != "floor:y" || got[1].ID != "floor:y" || got[2].Parent != "floor:y" {
		t.Errorf("areas %+v", got)
	}
	if got := newAreaDirectory(nil, nil).of(""); got != nil {
		t.Errorf("of no area = %v", got)
	}
}

// Rev is the count of changes when the fetch starts, Started its time: a change during
// the fetch leaves the snapshot behind the status.
func TestTheSnapshotCarriesTheChangesBeforeTheFetch(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	start := time.Date(2026, 12, 23, 10, 0, 0, 0, time.UTC)
	d.now = func() time.Time { return start }
	src.during = func() { d.HandleEvent(Event{EventType: "area_registry_updated"}) }
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s, status := r.lastSnapshot(), r.lastStatus()
	if s.Rev != 1 || !s.Started.Equal(start) || status.Behind != 2 || !status.Connected {
		t.Errorf("snapshot rev %d at %v, status %+v; want rev 1, behind 2", s.Rev, s.Started, status)
	}
	if err := d.Refresh(context.Background()); err != nil || r.lastSnapshot().Rev != 2 {
		t.Errorf("next: %v, rev %d", err, r.lastSnapshot().Rev)
	}
}

// A fetch reads, then sends the snapshot; nothing else goes to the host.
func TestAFetchSendsTheSnapshotAfterTheRead(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	src.during = func() { r.note("read") }
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	want := []string{"status", "status", "read", "directory"}
	if !slices.Equal(r.log, want) {
		t.Errorf("order %v, want %v", r.log, want)
	}
}

// A fetch that fails at any step sends nothing; the host keeps what it had.
func TestAFailedFetchSendsNothing(t *testing.T) {
	for _, call := range []string{"states", "entities", "classes", "devices", "areas", "floors"} {
		t.Run(call, func(t *testing.T) {
			src := dirHouse()
			src.fail = call
			d, r := newDir(t, src)
			if err := d.Refresh(context.Background()); !errors.Is(err, errDown) {
				t.Errorf("err %v", err)
			}
			if !slices.Equal(r.log, []string{"status", "status"}) {
				t.Errorf("sent %v", r.log)
			}
		})
	}
}

func TestRefreshNeedsAHost(t *testing.T) {
	d := NewDirectory(DirectoryConfig{Source: dirHouse()})
	if err := d.Refresh(context.Background()); !errors.Is(err, errNoHost) {
		t.Errorf("err %v", err)
	}
	if err := NewDirectory(DirectoryConfig{Source: dirHouse()}).Run(canceled(), &recorder{}); !errors.Is(err, context.Canceled) {
		t.Errorf("Run on an ended context: %v", err)
	}
}

func canceled() context.Context {
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	return ctx
}

func TestARefusedSnapshotIsAnError(t *testing.T) {
	d, r := newDir(t, dirHouse())
	r.needFull = true
	if err := d.Refresh(context.Background()); !errors.Is(err, ErrNeedFull) {
		t.Errorf("err %v", err)
	}
}

// The connection: not connected until Reconnected; Disconnected and Reconnected each
// count as a change, and Reconnected requests a fetch.
func TestTheStatusFollowsTheConnection(t *testing.T) {
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: dirHouse()})
	d.HandleEvent(Event{EventType: "entity_registry_updated"}) // before a host: counted, not sent
	<-d.refresh
	d.Attach(r)
	if got := r.lastStatus(); got != (platform.Status{Behind: 1}) {
		t.Errorf("attached: %+v", got)
	}
	d.Reconnected(context.Background(), true)
	if got := r.lastStatus(); got != (platform.Status{Connected: true, Behind: 2, Missed: 2}) || !requested(d) {
		t.Errorf("reconnected: %+v", got)
	}
	d.Disconnected()
	if got := r.lastStatus(); got != (platform.Status{Behind: 3, Missed: 3}) || requested(d) {
		t.Errorf("disconnected: %+v", got)
	}
}

func stateEvent(t *testing.T, id string, state any) Event {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"entity_id": id, "new_state": state})
	if err != nil {
		t.Fatal(err)
	}
	return Event{EventType: EventStateChanged, Data: raw}
}

// Events that change the directory count and request a fetch; others do not.
func TestEventsThatChangeTheDirectory(t *testing.T) {
	type step struct {
		name    string
		event   func(t *testing.T) Event
		changes bool
		fetch   bool
	}
	steps := []step{
		{"a plain state change", func(t *testing.T) Event { return stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)) }, false, false},
		// The name is part of the directory, but only shown: a fetch, no change counted.
		{"another name", func(t *testing.T) Event {
			return stateEvent(t, "light.kitchen", st("light.kitchen", "on", map[string]any{"friendly_name": "Küche"}))
		}, false, true},
		{"the same name again", func(t *testing.T) Event {
			return stateEvent(t, "light.kitchen", st("light.kitchen", "off", map[string]any{"friendly_name": "Küche"}))
		}, false, false},
		{"the name back", func(t *testing.T) Event { return stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)) }, false, true},
		// Not in the view: no decision can change, so it only asks for a fetch.
		{"an entity appears", func(t *testing.T) Event { return stateEvent(t, "light.new", st("light.new", "on", nil)) }, false, true},
		{"it changes its state", func(t *testing.T) Event { return stateEvent(t, "light.new", st("light.new", "off", nil)) }, false, true},
		// The class of a cover comes from the registry: its state cannot change the category.
		{"a cover's state says another class", func(t *testing.T) Event {
			return stateEvent(t, "cover.blinds", st("cover.blinds", "open", map[string]any{"device_class": "garage"}))
		}, false, false},
		{"and back", func(t *testing.T) Event {
			return stateEvent(t, "cover.blinds", st("cover.blinds", "open", map[string]any{"device_class": "blind"}))
		}, false, false},
		{"a gate's state says blind", func(t *testing.T) Event {
			return stateEvent(t, "cover.garage_door", st("cover.garage_door", "open", map[string]any{"device_class": "blind"}))
		}, false, false},
		// A removal denies on its own (no state), so it only asks for a fetch.
		{"an entity is removed", func(t *testing.T) Event { return stateEvent(t, "light.kitchen", nil) }, false, true},
		{"removed again", func(t *testing.T) Event { return stateEvent(t, "light.kitchen", nil) }, false, true},
		// The removed entity stays in the view: back with another category, it counts.
		{"a cover is removed", func(t *testing.T) Event { return stateEvent(t, "cover.blinds", nil) }, false, true},
		{"back with another class", func(t *testing.T) Event {
			return stateEvent(t, "cover.blinds", st("cover.blinds", "open", map[string]any{"device_class": "garage"}))
		}, false, false},
		{"back with its category", func(t *testing.T) Event { return stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)) }, false, false},
		{"an unknown entity is removed", func(t *testing.T) Event { return stateEvent(t, "light.ghost", nil) }, false, false},
		{"a disabled entity", func(t *testing.T) Event { return stateEvent(t, "switch.disabled", st("switch.disabled", "on", nil)) }, false, false},
		{"a disabled entity is removed", func(t *testing.T) Event { return stateEvent(t, "switch.disabled", nil) }, false, false},
		{"another event type", func(*testing.T) Event { return Event{EventType: "call_service", Data: json.RawMessage(`{}`)} }, false, false},
		{"no type", func(*testing.T) Event { return Event{Data: json.RawMessage(`{`)} }, false, false},
		{"a registry", func(*testing.T) Event { return Event{EventType: "entity_registry_updated", Data: json.RawMessage(`{`)} }, true, true},
		{"a device", func(*testing.T) Event { return Event{EventType: "device_registry_updated"} }, true, true},
		{"an area", func(*testing.T) Event { return Event{EventType: "area_registry_updated"} }, true, true},
		{"a floor", func(*testing.T) Event { return Event{EventType: "floor_registry_updated"} }, true, true},
		{"label", func(*testing.T) Event { return Event{EventType: "label_registry_updated"} }, true, true},
		{"registry not at the end", func(*testing.T) Event { return Event{EventType: "entity_registry_updated_x"} }, false, false},
	}
	for _, data := range []string{`{`, `[]`, `null`, `{"entity_id":"light.kitchen"}`, `{"entity_id":7,"new_state":null}`,
		`{"entity_id":"light.kitchen","new_state":"on"}`, `{"entity_id":"light.kitchen","new_state":{"entity_id":"light.kitchen","state":5}}`,
		`{"entity_id":"light.kitchen","new_state":{"entity_id":"light.other","state":"on"}}`} {
		steps = append(steps, step{"malformed " + data, func(*testing.T) Event {
			return Event{EventType: EventStateChanged, Data: json.RawMessage(data)}
		}, true, true})
	}
	d, r := newDir(t, dirHouse())
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, s := range steps {
		statuses, _ := r.count()
		before := r.lastStatus()
		d.HandleEvent(s.event(t))
		after, _ := r.count()
		got := r.lastStatus()
		asked := requested(d)
		if s.changes && (after != statuses+1 || got.Behind != before.Behind+1 || !got.Connected || !asked) {
			t.Errorf("%s: status %+v after %+v, refresh requested %v; want one more change and a fetch", s.name, got, before, asked)
		}
		if !s.changes && (after != statuses || asked != s.fetch) {
			t.Errorf("%s: %d statuses after %d, refresh requested %v; want no status, fetch %v", s.name, after, statuses, asked, s.fetch)
		}
	}
}

// Before the first fetch the view is empty: a state event changes no
// decision there, it only asks for the fetch.
func TestStateEventsBeforeTheFirstFetchAskForIt(t *testing.T) {
	d, r := newDir(t, dirHouse())
	d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", nil)))
	if r.lastStatus().Behind != 1 || !requested(d) {
		t.Errorf("status %+v, fetch requested %v", r.lastStatus(), requested(d))
	}
}

func TestDecodeStateChanged(t *testing.T) {
	id, s, err := DecodeStateChanged(json.RawMessage(`{"entity_id":"light.a","new_state":{"entity_id":"light.a","state":"on"}}`))
	if err != nil || id != "light.a" || s == nil || s.State != "on" {
		t.Errorf("valid: %q %+v %v", id, s, err)
	}
	id, s, err = DecodeStateChanged(json.RawMessage(`{"entity_id":"light.a","new_state":null}`))
	if err != nil || id != "light.a" || s != nil {
		t.Errorf("removed: %q %+v %v", id, s, err)
	}
	if id, s, err := DecodeStateChanged(json.RawMessage(`{"entity_id":"light.a","new_state":{"entity_id":"light.b","state":"on"}}`)); !errors.Is(err, ErrMalformedEvent) || id != "" || s != nil {
		t.Errorf("mismatch: %q %+v %v", id, s, err)
	}
}

// Run fetches when asked, after the debounce, and a burst of requests causes few fetches.
func TestRunFetchesOnRequest(t *testing.T) {
	src := dirHouse()
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Debounce: 5 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, r) }()
	eventually(t, "attached", func() bool { n, _ := r.count(); return n >= 1 })
	d.Reconnected(context.Background(), true)
	eventually(t, "first fetch", func() bool { _, n := r.count(); return n >= 1 && r.lastSnapshot().Rev == 1 })
	before := src.fetches()
	for range 5 {
		d.HandleEvent(Event{EventType: "entity_registry_updated"})
	}
	eventually(t, "fetch after the burst", func() bool { return r.lastSnapshot().Rev == 6 })
	if n := src.fetches() - before; n > 2 {
		t.Errorf("%d fetches for one burst, want at most 2", n)
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Errorf("Run: %v", err)
	}
}

// A fetch that fails, or a snapshot the host refuses, is tried again, waiting longer and
// longer.
func TestRunRetriesWithBackoff(t *testing.T) {
	for _, refused := range []bool{false, true} {
		src := dirHouse()
		r := &recorder{needFull: refused}
		if !refused {
			src.fail = "all"
		}
		d := NewDirectory(DirectoryConfig{Source: src, Debounce: time.Millisecond})
		ctx, cancel := context.WithCancel(context.Background())
		done := make(chan error, 1)
		go func() { done <- d.Run(ctx, r) }()
		d.RequestRefresh()
		time.Sleep(200 * time.Millisecond)
		cancel()
		<-done
		// Doubling from 1 ms gives about 8 attempts in 200 ms; a fixed delay about 200.
		if n := src.fetches(); n < 2 || n > 20 {
			t.Errorf("refused %v: %d attempts in 200 ms", refused, n)
		}
	}
	// The wait is never longer than maxRetryDelay, unless the debounce is.
	src := dirHouse()
	src.fail = "all"
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Debounce: time.Millisecond})
	if maxRetryDelay != 5*time.Second {
		t.Errorf("maxRetryDelay %v", maxRetryDelay)
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() { _ = d.Run(ctx, r) }()
	d.RequestRefresh()
	eventually(t, "a failed attempt", func() bool { return src.fetches() >= 1 })
	src.set(func(f *dirSource) { f.fail = "" })
	eventually(t, "the retry", func() bool { _, n := r.count(); return n >= 1 })
}

// Run fetches once on its own when it starts: nobody needs to ask for the first fetch.
func TestRunFetchesAtTheStart(t *testing.T) {
	src := dirHouse()
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Debounce: time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, r) }()
	eventually(t, "the first fetch", func() bool { _, n := r.count(); return n == 1 })
	time.Sleep(waitNever)
	if _, n := r.count(); n != 1 || src.fetches() != 1 {
		t.Errorf("%d snapshots, %d fetches without a request; want 1", n, src.fetches())
	}
	cancel()
	<-done
}

// A registry event while Run backs off after a refusal is served by the next attempt,
// after the current delay, not at once.
func TestARequestDoesNotCutTheBackoffShort(t *testing.T) {
	src := dirHouse()
	r := &recorder{needFull: true}
	d := NewDirectory(DirectoryConfig{Source: src, Debounce: 50 * time.Millisecond})
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, r) }()
	eventually(t, "the first attempt", func() bool { return src.fetches() == 1 })
	first := time.Now()
	d.HandleEvent(Event{EventType: "entity_registry_updated"})
	// The delay after the first refusal is 100 ms.
	for time.Since(first) < 80*time.Millisecond {
		if n := src.fetches(); n != 1 {
			t.Fatalf("attempt %d after %v", n, time.Since(first))
		}
		time.Sleep(5 * time.Millisecond)
	}
	eventually(t, "the next attempt", func() bool { _, n := r.count(); return n >= 2 })
	if got := r.lastSnapshot().Rev; got != 1 {
		t.Errorf("the next attempt has Rev %d, want the registry change", got)
	}
	cancel()
	<-done
}

// A refused snapshot backs off up to a minute, a failed fetch up to 5 s; the debounce is
// the least wait.
func TestRetryDelay(t *testing.T) {
	failed, refused := errors.New("hass: read: broken"), fmt.Errorf("x: %w", ErrNeedFull)
	if maxRefusedDelay != time.Minute || maxRetryDelay != 5*time.Second {
		t.Errorf("limits %v, %v", maxRefusedDelay, maxRetryDelay)
	}
	for _, tc := range []struct {
		delay, debounce time.Duration
		err             error
		want            time.Duration
	}{
		{time.Second, 0, failed, 2 * time.Second},
		{time.Second, 0, refused, 2 * time.Second},
		{4 * time.Second, 0, failed, 5 * time.Second},
		{4 * time.Second, 0, refused, 8 * time.Second},
		{40 * time.Second, 0, refused, time.Minute},
		{time.Minute, 0, refused, time.Minute},
		{time.Minute, 0, failed, 5 * time.Second}, // a fetch error after refusals
		{time.Millisecond, 10 * time.Millisecond, failed, 10 * time.Millisecond},
		{time.Second, 10 * time.Second, failed, 10 * time.Second},
		{time.Minute, 2 * time.Minute, refused, 2 * time.Minute},
	} {
		if got := retryDelay(tc.delay, tc.debounce, tc.err); got != tc.want {
			t.Errorf("retryDelay(%v, %v, %v) = %v, want %v", tc.delay, tc.debounce, tc.err, got, tc.want)
		}
	}
}

// Run fetches on its own, often enough that a failure or two do not let the snapshot get
// older than the 30 minutes the core accepts.
func TestRunFetchesPeriodically(t *testing.T) {
	if 3*directoryResync > 30*time.Minute {
		t.Errorf("a fetch every %v leaves fewer than three attempts within 30 minutes", directoryResync)
	}
	src := dirHouse()
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Debounce: time.Millisecond})
	d.resync = 10 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- d.Run(ctx, r) }()
	eventually(t, "periodic fetches", func() bool { _, n := r.count(); return n >= 3 })
	cancel()
	<-done
}

// Status may come from Home Assistant's read loop while a fetch waits for the host: it
// does not wait for the fetch.
func TestStatusDoesNotWaitForAFetch(t *testing.T) {
	src := dirHouse()
	entered, release := make(chan struct{}), make(chan struct{})
	src.during = func() {
		close(entered)
		<-release
	}
	d, r := newDir(t, src)
	done := make(chan error, 1)
	go func() { done <- d.Refresh(context.Background()) }()
	<-entered
	d.Disconnected()
	if r.lastStatus().Connected {
		t.Error("the status waited for the fetch")
	}
	close(release)
	if err := <-done; err != nil {
		t.Fatal(err)
	}
}

// Events during a fetch that agree with its read leave it current.
func TestEventsDuringAFetchThatAgreeWithTheRead(t *testing.T) {
	for name, during := range map[string]func(*Directory){
		"plain state change": func(d *Directory) {
			d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)))
		},
		"disabled entity": func(d *Directory) {
			d.HandleEvent(stateEvent(t, "switch.disabled", st("switch.disabled", "on", nil)))
		},
	} {
		t.Run(name, func(t *testing.T) {
			src := dirHouse()
			d, r := newDir(t, src)
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			src.during = func() { during(d) }
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev || requested(d) {
				t.Errorf("behind %d after a snapshot of %d", got, rev)
			}
		})
	}
}

// An entity removed or added during a fetch whose read still has it, or not yet: the read
// is stale.
func TestAnEntityRemovedOrAddedDuringAFetch(t *testing.T) {
	for name, event := range map[string]func(t *testing.T) Event{
		"removed": func(t *testing.T) Event { return stateEvent(t, "light.kitchen", nil) },
		"added":   func(t *testing.T) Event { return stateEvent(t, "light.new", st("light.new", "on", nil)) },
	} {
		t.Run(name, func(t *testing.T) {
			src := dirHouse()
			d, r := newDir(t, src)
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			src.during = func() { d.HandleEvent(event(t)) }
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			// No decision changes: the snapshot stays current, another fetch is asked for.
			if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev || !requested(d) {
				t.Errorf("behind %d after a snapshot of %d, fetch requested %v", got, rev, requested(d))
			}
			// The next fetch reads what the event said: current.
			src.set(func(f *dirSource) {
				if name == "removed" {
					f.states = slices.DeleteFunc(slices.Clone(f.states), func(s State) bool { return s.EntityID == "light.kitchen" })
				} else {
					f.states = append(slices.Clone(f.states), st("light.new", "on", nil))
				}
			})
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev || requested(d) {
				t.Errorf("after the next fetch: behind %d, snapshot %d, fetch requested %v", got, rev, requested(d))
			}
		})
	}
}

// An entity without a device never takes the area of a device without an ID.
func TestNoAreaFromADeviceWithoutAnID(t *testing.T) {
	src := &dirSource{states: []State{st("light.a", "on", nil), st("light.b", "on", nil)},
		entities: []EntityEntry{{ID: "r-b", EntityID: "light.b"}},
		devices:  []Device{{ID: "", AreaID: "x"}}, areas: []Area{{AreaID: "x"}}}
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, res := range r.lastSnapshot().Resources {
		if res.Areas != nil {
			t.Errorf("%s in %v", res.ID, res.Areas)
		}
	}
}

// The snapshot carries the state of every resource it lists, as StateOf maps it, with
// the temperature unit of Home Assistant.
func TestTheSnapshotCarriesTheStates(t *testing.T) {
	src := dirHouse()
	src.states = append(slices.Clone(src.states), st("climate.living", "heat", map[string]any{"temperature": 21.0}))
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, TemperatureUnit: func() string { return "°F" }})
	d.Attach(r)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	s := r.lastSnapshot()
	var want []platform.State
	for _, res := range s.Resources {
		for _, hs := range src.states {
			if hs.EntityID == res.ID {
				want = append(want, StateOf(hs, res.Category, src.classes[res.ID].Class(), "°F"))
			}
		}
	}
	if len(want) != len(s.Resources) || !reflect.DeepEqual(s.States, want) {
		t.Errorf("states\n%+v\nwant\n%+v", s.States, want)
	}
	for _, st := range s.States {
		if st.ID == "climate.living" && st.Readings["setpoint"].Unit != "°F" {
			t.Errorf("setpoint %+v, want the unit °F", st.Readings["setpoint"])
		}
	}
}

// After a fetch, the state event of a resource goes to the host as a state update: a new
// state in full, a removed one as gone. Entities the snapshot does not list send none.
// A change of category is counted first, then the state follows.
func TestStateEventsGoToTheHost(t *testing.T) {
	d, r := newDir(t, dirHouse())
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		event Event
		log   []string
	}{
		{"a state", stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)), []string{"update light.kitchen=on"}},
		{"removed", stateEvent(t, "light.kitchen", nil), []string{"update -light.kitchen"}},
		{"back", stateEvent(t, "light.kitchen", st("light.kitchen", "off", kitchen)), []string{"update light.kitchen=off"}},
		{"another class in the state", stateEvent(t, "cover.blinds", st("cover.blinds", "closed", map[string]any{"device_class": "garage"})),
			[]string{"update cover.blinds=closed"}},
		{"not in the snapshot", stateEvent(t, "light.new", st("light.new", "on", nil)), []string{}},
		{"unknown removed", stateEvent(t, "light.ghost", nil), []string{}},
		{"disabled", stateEvent(t, "switch.disabled", st("switch.disabled", "on", nil)), []string{}},
		{"malformed", Event{EventType: EventStateChanged, Data: json.RawMessage(`{`)}, []string{"status"}},
	} {
		n := r.logLength()
		d.HandleEvent(tc.event)
		if got := r.logged(n); !slices.Equal(got, tc.log) {
			t.Errorf("%s: sent %v, want %v", tc.name, got, tc.log)
		}
	}
	// The state is mapped with the category the host has for the resource.
	last := r.updates[len(r.updates)-1].States[0]
	if want := StateOf(st("cover.blinds", "closed", map[string]any{"device_class": "garage"}), "cover", "blind", ""); !reflect.DeepEqual(last, want) {
		t.Errorf("state %+v, want %+v", last, want)
	}
}

// A state event in each window of a fetch: before it, while it reads (at once, and on
// top of the older read), while the snapshot goes to the host (kept, right after it), and
// after it (at once).
func TestStateEventsInEachWindowOfAFetch(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := r.logLength()
	d.HandleEvent(stateEvent(t, "lock.front_door", st("lock.front_door", "unlocked", nil)))
	src.set(func(f *dirSource) {
		f.states = withSt(f.states, st("lock.front_door", "unlocked", nil))
		f.during = func() { // after the read: the read has the kitchen light off
			d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)))
			d.HandleEvent(stateEvent(t, "camera.porch", nil))
		}
	})
	r.onDirectory = func() {
		d.HandleEvent(stateEvent(t, "switch.pool_pump", st("switch.pool_pump", "off", nil)))
		d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "off", kitchen)))
		d.HandleEvent(stateEvent(t, "lock.front_door", nil))
		d.HandleEvent(stateEvent(t, "light.new", st("light.new", "on", nil)))
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.HandleEvent(stateEvent(t, "switch.pool_pump", st("switch.pool_pump", "on", nil)))
	want := []string{"update lock.front_door=unlocked", "update light.kitchen=on", "update -camera.porch",
		"directory", "update light.kitchen=off switch.pool_pump=off -lock.front_door", "update switch.pool_pump=on"}
	if got := r.logged(n); !slices.Equal(got, want) {
		t.Errorf("sent\n%v\nwant\n%v", got, want)
	}
	states := map[string]string{}
	for _, s := range r.lastSnapshot().States {
		states[s.ID] = s.Readings["state"].Value.Text
	}
	if states["light.kitchen"] != "on" || states["lock.front_door"] != "unlocked" {
		t.Errorf("snapshot states %v, want the kitchen light on from the event during the read", states)
	}
	if _, ok := states["camera.porch"]; ok {
		t.Error("the snapshot has the state removed during the read")
	}
	if _, ok := byID(r.lastSnapshot())["camera.porch"]; !ok {
		t.Error("the read's resource is gone from the snapshot")
	}
}

// A fetch that fails sent the events of its reading at once, and nothing after.
func TestStateEventsOfAFailedFetch(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	n := r.logLength()
	src.set(func(f *dirSource) {
		f.fail = "floors"
		f.during = func() { d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen))) }
	})
	if err := d.Refresh(context.Background()); !errors.Is(err, errDown) {
		t.Fatal(err)
	}
	d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "off", kitchen)))
	want := []string{"update light.kitchen=on", "update light.kitchen=off"}
	if got := r.logged(n); !slices.Equal(got, want) {
		t.Errorf("sent %v, want %v", got, want)
	}
}

// More entities with events during a fetch than it keeps: the change is counted once, a
// fetch asked for, and the snapshot is not current.
func TestTooManyStateEventsDuringAFetch(t *testing.T) {
	for name, inDirectory := range map[string]bool{"while it reads": false, "while the snapshot goes": true} {
		t.Run(name, func(t *testing.T) {
			src := dirHouse()
			d, r := newDir(t, src)
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			burst := func() {
				for i := range maxPending + 2 {
					id := fmt.Sprintf("sensor.s%d", i)
					d.HandleEvent(stateEvent(t, id, st(id, "1", nil)))
				}
				// Kept entities still take their latest event.
				d.HandleEvent(stateEvent(t, "sensor.s0", st("sensor.s0", "2", nil)))
			}
			if inDirectory {
				r.onDirectory = burst
			} else {
				src.set(func(f *dirSource) { f.during = burst })
			}
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev+1 || !requested(d) {
				t.Errorf("behind %d after a snapshot of %d, fetch requested %v; want one change counted", got, rev, requested(d))
			}
			if st := r.lastStatus(); st.Missed != st.Behind {
				t.Errorf("missed %d, want the lost events at %d", st.Missed, st.Behind)
			}
		})
	}
}

// A removal during a fetch that a state of the same entity replaces is lost: another
// entity may have taken the ID. It counts as a change whose events may be lost.
func TestARemovalReplacedDuringAFetchIsALoss(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	src.set(func(f *dirSource) {
		f.during = func() {
			d.HandleEvent(stateEvent(t, "light.kitchen", nil))
			d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", map[string]any{"friendly_name": "Bedroom"})))
		}
	})
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	st, rev := r.lastStatus(), r.lastSnapshot().Rev
	if st.Behind != rev+1 || st.Missed != st.Behind || !requested(d) {
		t.Errorf("status %+v after a snapshot of %d, fetch requested %v", st, rev, requested(d))
	}
}

// A state event the adapter cannot read is a loss.
func TestAMalformedStateEventIsALoss(t *testing.T) {
	d, r := newDir(t, dirHouse())
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.HandleEvent(Event{EventType: EventStateChanged, Data: json.RawMessage(`{`)})
	if st := r.lastStatus(); st.Missed == 0 || st.Missed != st.Behind {
		t.Errorf("status %+v", st)
	}
}

// A state event during the read that names a resource otherwise than the older read asks
// for another fetch; the snapshot keeps the read's name.
func TestARenameDuringAFetch(t *testing.T) {
	src := dirHouse()
	d, r := newDir(t, src)
	src.set(func(f *dirSource) {
		f.during = func() {
			d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", map[string]any{"friendly_name": "Küche"})))
		}
	})
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if name := byID(r.lastSnapshot())["light.kitchen"].Name; name != "Kitchen" || !requested(d) {
		t.Errorf("name %q, fetch requested %v", name, requested(d))
	}
	if got, rev := r.lastStatus().Behind, r.lastSnapshot().Rev; got != rev {
		t.Errorf("behind %d after a snapshot of %d: a name is no change of a decision", got, rev)
	}
}

// withSt returns a copy of states with s in place of the state of its entity.
func withSt(states []State, s State) []State {
	out := slices.Clone(states)
	for i := range out {
		if out[i].EntityID == s.EntityID {
			out[i] = s
		}
	}
	return out
}

// A state update the host refuses as a whole (NeedFull) is a change the adapter learns
// of: the status that follows is further behind, and a fetch is requested; the warning
// names the number of rejections. Plain rejections are only logged at debug level.
func TestARefusedStateUpdateCountsAndFetches(t *testing.T) {
	refused := platform.Ack{NeedFull: true, Rejected: []platform.Rejection{{ID: "light.kitchen", Code: platform.RejectState}}}
	rejected := platform.Ack{Rejected: refused.Rejected}
	for _, tc := range []struct {
		name   string
		ack    platform.Ack
		log    []string
		behind uint64
		fetch  bool
		warn   bool
	}{
		{"refused", refused, []string{"update light.kitchen=on", "status"}, 1, true, true},
		{"parts rejected", rejected, []string{"update light.kitchen=on"}, 0, false, false},
		{"taken", platform.Ack{}, []string{"update light.kitchen=on"}, 0, false, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			var logs bytes.Buffer
			r := &recorder{}
			d := NewDirectory(DirectoryConfig{Source: dirHouse(), Logger: slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))})
			d.Attach(r)
			d.Reconnected(context.Background(), true)
			<-d.refresh
			if err := d.Refresh(context.Background()); err != nil {
				t.Fatal(err)
			}
			logs.Reset()
			before := r.lastStatus().Behind
			r.statesAck = tc.ack
			n := r.logLength()
			d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)))
			if got := r.logged(n); !slices.Equal(got, tc.log) {
				t.Errorf("sent %v, want %v", got, tc.log)
			}
			if got := r.lastStatus().Behind - before; got != tc.behind {
				t.Errorf("behind grew by %d, want %d", got, tc.behind)
			}
			if got := requested(d); got != tc.fetch {
				t.Errorf("fetch requested %v, want %v", got, tc.fetch)
			}
			out := logs.String()
			if got := strings.Contains(out, "level=WARN"); got != tc.warn {
				t.Errorf("warning %v, want %v: %s", got, tc.warn, out)
			}
			if tc.warn && !strings.Contains(out, "rejected=1") {
				t.Errorf("warning without the number of rejections: %s", out)
			}
			if len(tc.ack.Rejected) > 0 && !tc.ack.NeedFull && !strings.Contains(out, "level=DEBUG") {
				t.Errorf("no debug entry for the rejections: %s", out)
			}
		})
	}
}

// The state update right after a snapshot (finish) that the host refuses counts as a
// change and asks for another fetch too.
func TestARefusedUpdateAfterTheSnapshotFetchesAgain(t *testing.T) {
	d, r := newDir(t, dirHouse())
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	before := r.lastStatus().Behind
	r.onDirectory = func() {
		d.HandleEvent(stateEvent(t, "light.kitchen", st("light.kitchen", "on", kitchen)))
		r.mu.Lock()
		r.statesAck = platform.Ack{NeedFull: true}
		r.mu.Unlock()
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := r.logged(r.logLength() - 2); !slices.Equal(got, []string{"update light.kitchen=on", "status"}) {
		t.Errorf("sent %v", got)
	}
	if r.lastStatus().Behind != before+1 || !requested(d) {
		t.Errorf("behind %d after %d, fetch %v; want one more change and a fetch", r.lastStatus().Behind, before, requested(d))
	}
}

// The warning about a malformed state_changed event names the decode error, and nothing
// of the event itself.
func TestAMalformedStateEventIsLoggedWithItsError(t *testing.T) {
	var logs bytes.Buffer
	d := NewDirectory(DirectoryConfig{Source: dirHouse(), Logger: slog.New(slog.NewTextHandler(&logs, nil))})
	d.Attach(&recorder{})
	d.HandleEvent(Event{EventType: EventStateChanged, Data: json.RawMessage(`{"entity_id":"lock.secret_door","new_state":7}`)})
	out := logs.String()
	if !strings.Contains(out, ErrMalformedEvent.Error()) || strings.Contains(out, "secret") {
		t.Errorf("log %q", out)
	}
}

// Resource answers from the last fetch: what the executor compares a command's target
// with. A removed entity, a new identity under the same ID, an entity without a registry
// entry (no identity) and a changed category are each what the next fetch says; before
// the first fetch nothing is known.
func TestResourceIsTheLastFetch(t *testing.T) {
	src := dirHouse()
	d, _ := newDir(t, src)
	if _, _, ok := d.Resource("light.kitchen"); ok {
		t.Error("known before the first fetch")
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	type answer struct {
		category, identity string
		ok                 bool
	}
	lookup := func(id string) answer {
		category, identity, ok := d.Resource(id)
		return answer{category, identity, ok}
	}
	for id, want := range map[string]answer{
		"light.kitchen":     {"light", "reg-kitchen", true},
		"switch.pool_pump":  {"switch", "", true},
		"cover.garage_door": {"gate", "", true},
		"cover.blinds":      {"cover", "", true}, // a registry ID that is no identifier: none
		"switch.disabled":   {},
		"light.no_state":    {},
		"light.unknown":     {},
	} {
		if got := lookup(id); got != want {
			t.Errorf("Resource(%q) = %+v, want %+v", id, got, want)
		}
	}
	src.set(func(f *dirSource) {
		f.states = slices.DeleteFunc(slices.Clone(f.states), func(s State) bool { return s.EntityID == "switch.pool_pump" })
		f.entities = slices.Clone(f.entities)
		f.entities[0].ID = "reg-kitchen-2" // another device under the same ID
		f.entities = append(f.entities, EntityEntry{ID: "reg-blinds", EntityID: "cover.blinds"})
		f.entities[5] = EntityEntry{ID: "bad registry id", EntityID: "cover.blinds-old"}
		f.classes = map[string]RegistryClass{"cover.blinds": {EntityID: "cover.blinds", OriginalDeviceClass: "garage"}}
	})
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	for id, want := range map[string]answer{
		"light.kitchen":    {"light", "reg-kitchen-2", true},
		"switch.pool_pump": {},
		"cover.blinds":     {"gate", "reg-blinds", true},
	} {
		if got := lookup(id); got != want {
			t.Errorf("after the change: Resource(%q) = %+v, want %+v", id, got, want)
		}
	}
}

// Modes answers the modes of an action from the caps of the last state of the resource
// sent to the host: what the core decided on, and what the executor maps auto with. A state
// event brings new modes, the next fetch forgets a removed entity, and nothing is known
// before the first fetch or of an action without modes.
func TestModesAreTheCapsLastSent(t *testing.T) {
	src := dirHouse()
	src.states = append(slices.Clone(src.states), st("climate.hall", "heat", map[string]any{"hvac_modes": []any{"off", "heat_cool"}}),
		st("climate.attic", "off", map[string]any{"hvac_modes": []any{"off", "heat"}}))
	d, _ := newDir(t, src)
	if got := d.Modes("climate.hall", "set_mode"); got != nil {
		t.Errorf("before the first fetch: %v", got)
	}
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Modes("climate.hall", "set_mode"); !slices.Equal(got, []string{"off", "heat_cool"}) {
		t.Errorf("after the fetch: %v", got)
	}
	for _, q := range [][2]string{{"climate.hall", "set_temperature"}, {"light.kitchen", "set"}, {"climate.none", "set_mode"}} {
		if got := d.Modes(q[0], q[1]); got != nil {
			t.Errorf("Modes(%s, %s) = %v, want nil", q[0], q[1], got)
		}
	}
	got := d.Modes("climate.hall", "set_mode")
	got[0] = "changed"
	if again := d.Modes("climate.hall", "set_mode"); again[0] != "off" {
		t.Errorf("the caller changed the directory's modes: %v", again)
	}
	d.HandleEvent(stateEvent(t, "climate.hall", map[string]any{"entity_id": "climate.hall", "state": "auto",
		"attributes": map[string]any{"hvac_modes": []any{"auto", "heat"}}}))
	if got := d.Modes("climate.hall", "set_mode"); !slices.Equal(got, []string{"auto", "heat"}) {
		t.Errorf("after the state event: %v", got)
	}
	if got := d.Modes("climate.attic", "set_mode"); !slices.Equal(got, []string{"off", "heat"}) {
		t.Errorf("another entity after the state event: %v", got)
	}
	src.set(func(f *dirSource) {
		f.states = slices.DeleteFunc(slices.Clone(f.states), func(s State) bool { return s.EntityID == "climate.hall" })
	})
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Modes("climate.hall", "set_mode"); got != nil {
		t.Errorf("after the entity was removed: %v", got)
	}
}

// A state event that removes an entity forgets its modes at once, not only at the next
// fetch: after it, at once or kept while a snapshot goes to the host, Modes answers nothing
// for it, and the executor maps auto as for an entity that tells no modes. A state that
// brings it back brings its modes back; other entities keep theirs.
func TestModesAreForgottenWithARemovedState(t *testing.T) {
	src := dirHouse()
	src.states = append(slices.Clone(src.states), st("climate.hall", "heat", map[string]any{"hvac_modes": []any{"off", "heat_cool"}}),
		st("climate.attic", "off", map[string]any{"hvac_modes": []any{"off", "heat"}}))
	d, r := newDir(t, src)
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	d.HandleEvent(stateEvent(t, "climate.hall", nil))
	if got := d.Modes("climate.hall", "set_mode"); got != nil {
		t.Errorf("after the removal: %v, want nil", got)
	}
	if got := d.Modes("climate.attic", "set_mode"); !slices.Equal(got, []string{"off", "heat"}) {
		t.Errorf("another entity after the removal: %v", got)
	}
	if _, _, ok := d.Resource("climate.hall"); !ok {
		t.Error("the resource is gone before the next fetch")
	}
	d.HandleEvent(stateEvent(t, "climate.hall", map[string]any{"entity_id": "climate.hall", "state": "heat",
		"attributes": map[string]any{"hvac_modes": []any{"heat_cool", "heat"}}}))
	if got := d.Modes("climate.hall", "set_mode"); !slices.Equal(got, []string{"heat_cool", "heat"}) {
		t.Errorf("after it came back: %v", got)
	}
	// Removed while the snapshot goes to the host: the kept removal forgets the modes the
	// snapshot had.
	r.onDirectory = func() { d.HandleEvent(stateEvent(t, "climate.attic", nil)) }
	if err := d.Refresh(context.Background()); err != nil {
		t.Fatal(err)
	}
	if got := d.Modes("climate.attic", "set_mode"); got != nil {
		t.Errorf("after the kept removal: %v, want nil", got)
	}
	if got := d.Modes("climate.hall", "set_mode"); !slices.Equal(got, []string{"off", "heat_cool"}) {
		t.Errorf("another entity after the kept removal: %v", got)
	}
}
