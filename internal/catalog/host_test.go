// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"bytes"
	"context"
	"log/slog"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// hostHouse is a directory as any adapter may send it: a room on a floor, a zone on that
// floor with a room in it, a lock without areas and a sensor that has no state.
func hostHouse() platform.Snapshot {
	return platform.Snapshot{Rev: 1, Started: time.Now(),
		Areas: []platform.Area{{ID: "r1", Name: "Room", Parent: "f1"}, {ID: "f1", Name: "Floor", Floor: true},
			{ID: "z1", Name: "Zone", Parent: "f1"}, {ID: "r2", Name: "Inner", Parent: "z1"}},
		Resources: []platform.Resource{
			{ID: "light.a", Identity: "i-light", Name: "A", Category: "light", Areas: []string{"f1", "r1"}},
			{ID: "lock.b", Identity: "i-lock", Category: "lock"},
			{ID: "sensor.c", Identity: "i-sensor", Category: "sensor", Areas: []string{"r2"}},
		}}
}

// hostCatalog returns a connected catalog with the states of hostHouse but sensor.c, and
// the host an adapter sees: every message through JSON.
func hostCatalog(t testing.TB) (*Catalog, platform.Host) {
	c := New(nil)
	setStates(c, state("light.a", "on", map[string]any{"friendly_name": "A"}), state("lock.b", "locked", nil),
		state("cover.d", "open", nil))
	h := fake.JSON(t, c)
	h.Status(platform.Status{Connected: true, Behind: 1})
	return c, h
}

// logged returns a catalog logging into buf.
func logged(c *Catalog, buf *bytes.Buffer) {
	c.log = slog.New(slog.NewTextHandler(buf, nil))
}

func TestDirectoryTakesASnapshot(t *testing.T) {
	c, h := hostCatalog(t)
	ack := h.Directory(hostHouse())
	if ack.NeedFull || len(ack.Rejected) != 0 || !c.Ready() {
		t.Fatalf("ack %+v, ready %v", ack, c.Ready())
	}
	devices := devicesOf(c)
	if len(devices) != 2 {
		t.Errorf("devices %v; want light.a and lock.b, which have states", devices)
	}
	if d := devices["light.a"]; d.Category != "light" || d.State != "on" || !slices.Equal(d.Areas, []string{"r1", "f1"}) || d.Name() != "A" {
		t.Errorf("light.a = %+v", d)
	}
	if d := devices["lock.b"]; d.Areas != nil || d.Category != "lock" {
		t.Errorf("lock.b = %+v", d)
	}
	want := []Area{{ID: "f1", Name: "Floor", Floor: true}, {ID: "r1", Name: "Room", FloorID: "f1"}, {ID: "r2", Name: "Inner", FloorID: "f1"},
		{ID: "z1", Name: "Zone", FloorID: "f1"}}
	if got := c.Areas(); !slices.Equal(got, want) {
		t.Errorf("Areas = %+v\nwant %+v", got, want)
	}
	// The sensor gets a state: it is a device at once, with its resource.
	c.HandleEvent(stateChanged(t, state("sensor.c", "1", nil)))
	if d, ok := c.Lookup("sensor.c"); !ok || !slices.Equal(d.Areas, []string{"r2"}) || d.Category != "sensor" {
		t.Errorf("sensor.c = %+v, %v", d, ok)
	}
}

// An area whose parents hold no floor lies on none.
func TestAnAreaWithoutAFloorAbove(t *testing.T) {
	c, h := hostCatalog(t)
	s := hostHouse()
	s.Areas = []platform.Area{{ID: "b", Name: "Building"}, {ID: "r", Name: "Room", Parent: "b"}, {ID: "f", Floor: true, Parent: "b"}}
	s.Resources = s.Resources[1:]
	h.Directory(s)
	want := []Area{{ID: "b", Name: "Building"}, {ID: "f", Floor: true}, {ID: "r", Name: "Room"}}
	if got := c.Areas(); !slices.Equal(got, want) {
		t.Errorf("Areas = %+v", got)
	}
}

// A resource Check leaves out is no device (fail closed); the adapter learns which, the
// log names them once until they change.
func TestRejectedResourcesAreLeftOut(t *testing.T) {
	c, h := hostCatalog(t)
	var buf bytes.Buffer
	logged(c, &buf)
	s := hostHouse()
	s.Resources = append(s.Resources, platform.Resource{ID: "cover.d", Identity: "i-cover", Category: "toaster"})
	ack := h.Directory(s)
	if len(ack.Rejected) != 1 || ack.Rejected[0] != (platform.Rejection{ID: "cover.d", Code: platform.RejectCategory}) || ack.NeedFull {
		t.Errorf("ack %+v", ack)
	}
	if _, ok := c.Lookup("cover.d"); ok || !c.Ready() {
		t.Errorf("rejected resource found, or ready %v", c.Ready())
	}
	if n := strings.Count(buf.String(), "left out"); n != 1 || !strings.Contains(buf.String(), "cover.d") {
		t.Errorf("log %q", buf.String())
	}
	h.Directory(s)
	if n := strings.Count(buf.String(), "left out"); n != 1 {
		t.Errorf("the same rejections logged again: %q", buf.String())
	}
	s.Resources[3].ID = "cover.e"
	h.Directory(s)
	if n := strings.Count(buf.String(), "left out"); n != 2 {
		t.Errorf("new rejections not logged: %q", buf.String())
	}
	h.Directory(hostHouse())
	if n := strings.Count(buf.String(), "left out"); n != 2 {
		t.Errorf("no rejections logged: %q", buf.String())
	}
}

// At most maxLoggedRejections are named in the log.
func TestRejectionsInTheLogAreBounded(t *testing.T) {
	c, h := hostCatalog(t)
	var buf bytes.Buffer
	logged(c, &buf)
	s := hostHouse()
	for i := range maxLoggedRejections + 5 {
		s.Resources = append(s.Resources, platform.Resource{ID: "x." + strings.Repeat("a", i+1), Identity: "x" + strings.Repeat("a", i+1), Category: "toaster"})
	}
	ack := h.Directory(s)
	if len(ack.Rejected) != maxLoggedRejections+5 {
		t.Fatalf("rejected %d", len(ack.Rejected))
	}
	if n := strings.Count(buf.String(), "category"); n != maxLoggedRejections {
		t.Errorf("%d rejections in the log, want %d", n, maxLoggedRejections)
	}
}

// A snapshot Check refuses is not taken: the last one stays, the catalog is not ready
// until a snapshot is taken, and the adapter is asked for one. The log says why, without
// what the adapter sent.
func TestRefusedSnapshotsKeepTheLast(t *testing.T) {
	for name, tt := range map[string]struct {
		change func(*platform.Snapshot)
		reason string
	}{
		"duplicate id": {func(s *platform.Snapshot) { s.Resources = append(s.Resources, s.Resources[0]) }, "duplicate id"},
		"duplicate identity": {func(s *platform.Snapshot) {
			s.Resources = append(s.Resources, platform.Resource{ID: "light.secret", Identity: "i-light", Category: "light"})
		}, "duplicate identity"},
		"invalid areas": {func(s *platform.Snapshot) { s.Areas = append(s.Areas, platform.Area{ID: "bad area"}) }, "invalid areas"},
		"no time":       {func(s *platform.Snapshot) { s.Started = time.Time{} }, "no time"},
		"too large":     {func(s *platform.Snapshot) { s.Resources = make([]platform.Resource, platform.MaxResources+1) }, "too large"},
	} {
		t.Run(name, func(t *testing.T) {
			c, h := hostCatalog(t)
			h.Directory(hostHouse())
			before := devicesOf(c)
			reported := 0
			c.OnRefresh(func([]Rename) { reported++ })
			var buf bytes.Buffer
			logged(c, &buf)
			s := hostHouse()
			s.Rev = 2
			tt.change(&s)
			if ack := h.Directory(s); !ack.NeedFull || len(ack.Rejected) != 0 {
				t.Errorf("ack %+v", ack)
			}
			if c.Ready() || reported != 0 {
				t.Errorf("ready %v, reported %d after a refused snapshot", c.Ready(), reported)
			}
			if got := devicesOf(c); len(got) != len(before) || got["light.a"].State != "on" {
				t.Errorf("devices %v, want the last snapshot's", got)
			}
			if !strings.Contains(buf.String(), "reason=\""+tt.reason+"\"") || strings.Contains(buf.String(), "light.secret") ||
				strings.Contains(buf.String(), "bad area") {
				t.Errorf("log %q", buf.String())
			}
			h.Directory(hostHouse())
			if !c.Ready() {
				t.Error("not ready after a valid snapshot")
			}
		})
	}
}

func TestRefusal(t *testing.T) {
	if got := refusal(context.Canceled); got != "unknown" {
		t.Errorf("refusal = %q", got)
	}
	for err, want := range map[error]string{platform.ErrGap: "gap", platform.ErrUpdate: "invalid update", errPending: "too many state changes"} {
		if got := refusal(err); got != want {
			t.Errorf("refusal(%v) = %q", err, got)
		}
	}
}

// An update is applied to the snapshot as the adapter sent it, rejected resources
// included, and taken as that snapshot would be.
func TestChangedAppliesToTheSnapshotAsSent(t *testing.T) {
	c, h := hostCatalog(t)
	s := hostHouse()
	s.Resources = append(s.Resources, platform.Resource{ID: "cover.d", Identity: "i-cover", Category: "toaster"})
	h.Directory(s)
	u := platform.Update{From: 1, To: 2, Started: time.Now(), Removed: []string{"cover.d", "light.a"},
		Changed: []platform.Resource{{ID: "lock.b", Identity: "i-lock", Category: "lock", Areas: []string{"r1"}}}}
	if ack := h.Changed(u); ack.NeedFull || len(ack.Rejected) != 0 {
		t.Fatalf("ack %+v", ack)
	}
	h.Status(platform.Status{Connected: true, Behind: 2})
	if !c.Ready() {
		t.Error("not ready after the update")
	}
	if _, ok := c.Lookup("light.a"); ok {
		t.Error("removed resource still a device")
	}
	if d, _ := c.Lookup("lock.b"); !slices.Equal(d.Areas, []string{"r1"}) {
		t.Errorf("lock.b = %+v", d)
	}
	// The same as a fresh catalog given the result as a snapshot.
	fresh, fh := hostCatalog(t)
	next, err := platform.Apply(s, u)
	if err != nil {
		t.Fatal(err)
	}
	fh.Directory(next)
	if !sameCatalog(c, fresh) {
		t.Errorf("after the update %v\nfresh %v", devicesOf(c), devicesOf(fresh))
	}
}

// An update that does not follow, before any snapshot or after one was refused, is not
// taken: the last snapshot stays, the catalog is not ready until a snapshot is taken.
func TestChangedWithoutABaseAsksForASnapshot(t *testing.T) {
	next := func(from uint64) platform.Update {
		return platform.Update{From: from, To: from + 1, Started: time.Now()}
	}
	c, h := hostCatalog(t)
	if ack := h.Changed(next(0)); !ack.NeedFull || c.Ready() {
		t.Errorf("before a snapshot: %+v, ready %v", ack, c.Ready())
	}
	h.Directory(hostHouse())
	if ack := h.Changed(next(5)); !ack.NeedFull || c.Ready() {
		t.Errorf("gap: %+v, ready %v", ack, c.Ready())
	}
	if _, ok := c.Lookup("light.a"); !ok {
		t.Error("the last snapshot was lost")
	}
	if ack := h.Changed(next(1)); !ack.NeedFull || c.Ready() {
		t.Errorf("after a gap: %+v, ready %v", ack, c.Ready())
	}
	h.Directory(hostHouse())
	if ack := h.Changed(next(1)); ack.NeedFull || !c.Ready() {
		t.Errorf("after a snapshot: %+v, ready %v", ack, c.Ready())
	}
	// An update whose result Check refuses.
	twin := platform.Update{From: 2, To: 3, Started: time.Now(), Changed: []platform.Resource{{ID: "light.z", Identity: "i-lock", Category: "light"}}}
	if ack := h.Changed(twin); !ack.NeedFull || c.Ready() {
		t.Errorf("refused result: %+v, ready %v", ack, c.Ready())
	}
	if ack := h.Changed(next(3)); !ack.NeedFull {
		t.Errorf("after a refused result: %+v", ack)
	}
}

// Every condition of Ready, each negated alone.
func TestReadyConditions(t *testing.T) {
	for name, tt := range map[string]struct {
		setup func(c *Catalog, h platform.Host)
		ready bool
	}{
		"all hold":        {func(*Catalog, platform.Host) {}, true},
		"ahead of status": {func(_ *Catalog, h platform.Host) { h.Status(platform.Status{Connected: true, Behind: 0}) }, true},
		"no snapshot":     {nil, false},
		"not connected":   {func(_ *Catalog, h platform.Host) { h.Status(platform.Status{Behind: 1}) }, false},
		"behind":          {func(_ *Catalog, h platform.Host) { h.Status(platform.Status{Connected: true, Behind: 2}) }, false},
		"too old": {func(c *Catalog, _ platform.Host) {
			c.now = func() time.Time { return time.Now().Add(MaxAge + time.Minute) }
		}, false},
		"just at MaxAge": {func(c *Catalog, _ platform.Host) {
			loaded := c.loaded
			c.now = func() time.Time { return loaded.Add(MaxAge) }
		}, true},
		"refused": {func(_ *Catalog, h platform.Host) { h.Changed(platform.Update{From: 7, To: 8, Started: time.Now()}) }, false},
		"overflow": {func(c *Catalog, _ platform.Host) {
			c.SetAliases(&overflowAliases{Renames: newTestAliases(), overflow: true})
		}, false},
		"aliases": {func(c *Catalog, _ platform.Host) { c.SetAliases(newTestAliases()) }, true},
	} {
		t.Run(name, func(t *testing.T) {
			c, h := hostCatalog(t)
			if tt.setup == nil {
				h.Status(platform.Status{Connected: true})
			} else {
				h.Directory(hostHouse())
				tt.setup(c, h)
			}
			if got := c.Ready(); got != tt.ready {
				t.Errorf("Ready = %v, want %v", got, tt.ready)
			}
		})
	}
}

// More state changes during a fetch than can be kept: its states and snapshot are not
// taken, the adapter is asked again; the changes themselves are in force.
func TestTooManyChangesDuringAFetch(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	c.Fetching()
	on, off := state("light.a", "on", nil), state("light.a", "off", nil)
	for i := range maxPending + 1 {
		s := on
		if i%2 == 0 {
			s = off
		}
		c.HandleEvent(stateChanged(t, s))
	}
	c.mu.RLock()
	kept := len(c.pending)
	c.mu.RUnlock()
	if kept != maxPending {
		t.Errorf("%d changes kept, want at most %d", kept, maxPending)
	}
	c.Fetched(nil)
	s := hostHouse()
	s.Rev = 2
	h.Status(platform.Status{Connected: true, Behind: 2})
	if ack := h.Directory(s); !ack.NeedFull || c.Ready() {
		t.Errorf("ack %+v, ready %v", ack, c.Ready())
	}
	if d, _ := c.Lookup("light.a"); d.State != "off" {
		t.Errorf("light.a = %+v; want the last event in force", d)
	}
	// One fewer is kept.
	c.Fetching()
	for range maxPending - 1 {
		c.HandleEvent(stateChanged(t, on))
	}
	c.Fetched(nil)
	if ack := h.Directory(s); ack.NeedFull || !c.Ready() {
		t.Errorf("ack %+v, ready %v", ack, c.Ready())
	}
	if d, _ := c.Lookup("light.a"); d.State != "on" {
		t.Errorf("light.a = %+v; want the events on top of the fetch", d)
	}
}

// A snapshot that comes without states (an adapter that is not Home Assistant's) keeps
// the states the catalog has.
func TestASnapshotWithoutStatesKeepsTheStates(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	h.Directory(hostHouse())
	if d, ok := c.Lookup("light.a"); !ok || d.State != "on" {
		t.Errorf("light.a = %+v, %v", d, ok)
	}
	// A refused snapshot drops the states of its fetch.
	c.Fetching()
	c.Fetched(nil)
	bad := hostHouse()
	bad.Started = time.Time{}
	h.Directory(bad)
	h.Directory(hostHouse())
	if d, ok := c.Lookup("light.a"); !ok || d.State != "on" {
		t.Errorf("after a refused fetch: light.a = %+v, %v", d, ok)
	}
}

// A resource that comes back with its identity under another ID is the renamed one: the
// rename is held before the new ID can be decided on, and reported after the snapshot.
func TestRenamesAreFoundByIdentity(t *testing.T) {
	c, h := hostCatalog(t)
	marks := holdingMarks{"light.a": true}
	c.SetMarks(marks)
	c.SetAliases(newTestAliases())
	var reports [][]Rename
	c.OnRefresh(func(r []Rename) {
		// It runs outside the lock: the catalog can be read.
		_ = c.Ready()
		_ = c.All()
		reports = append(reports, r)
	})
	h.Directory(hostHouse())
	c.HandleEvent(stateChanged(t, state("light.renamed", "on", nil)))
	s := hostHouse()
	s.Resources[0].ID = "light.renamed"
	s.Resources[1].Identity = "i-lock-2" // a new device under the old ID: no rename
	h.Directory(s)
	d, ok := c.Lookup("light.renamed")
	if !ok || !d.Critical || !slices.Equal(d.Formers, []string{"light.a"}) {
		t.Errorf("light.renamed = %+v, %v", d, ok)
	}
	want := [][]Rename{nil, {{Old: "light.a", New: "light.renamed", Identity: "i-light"}}}
	if len(reports) != 2 || len(reports[0]) != 0 || !slices.Equal(reports[1], want[1]) {
		t.Errorf("reports %v", reports)
	}
	if f := c.aliases.Formers("lock.b"); len(f) != 0 {
		t.Errorf("lock.b formers %v", f)
	}
}

// hostileScriptLimit bounds one hostile script, the oversized snapshot included.
const hostileScriptLimit = 60 * time.Second

// A hostile adapter never makes the catalog ready on what it must refuse, never makes it
// panic, and never replaces the last valid snapshot with an invalid one.
func TestHostileAdapters(t *testing.T) {
	base := hostHouse()
	for name, script := range fake.Hostile(base) {
		t.Run(name, func(t *testing.T) {
			c, h := hostCatalog(t)
			if name == "garbage" { // a name that is not UTF-8 has no JSON form
				h = c
			}
			a := &fake.Adapter{Script: script}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx, h) }()
			var wg sync.WaitGroup
			for range 4 { // readers race the adapter
				wg.Go(func() {
					for ctx.Err() == nil {
						_ = c.Ready()
						_, _ = c.Lookup("light.a")
						_ = c.All()
						_ = c.Areas()
						runtime.Gosched() // leave the adapter its share on a small runner
					}
				})
			}
			// "oversized" sends MaxResources+1 resources through JSON: on a busy runner under
			// -race that takes longer than the usual limit.
			waitWithin(t, hostileScriptLimit, "the script", func() bool { return len(a.Acks()) == len(script) })
			cancel()
			wg.Wait()
			<-done
			acks := a.Acks()
			last := acks[len(acks)-1]
			valid := map[string]bool{"twice": true, "garbage": true, "identity changes": true}[name]
			if c.Ready() != valid || last.NeedFull == valid {
				t.Errorf("ready %v, last ack %+v; want ready %v", c.Ready(), last, valid)
			}
			devices := devicesOf(c)
			for id := range devices {
				if id != "light.a" && id != "lock.b" {
					t.Errorf("device %s from a hostile adapter", id)
				}
			}
			if first := script[0].Snapshot; first != nil && name != "garbage" && !first.Started.IsZero() && len(first.Resources) == len(base.Resources) {
				// The first step was the valid snapshot: what follows never replaces it.
				if _, ok := devices["lock.b"]; !ok {
					t.Errorf("the valid snapshot was lost: %v", devices)
				}
			}
		})
	}
}

// Until #238 step 2b the states come over the Home Assistant path: a state update and the
// states in a snapshot change nothing. A state update is checked as the contract says and
// logged as a warning, since no adapter sends one yet.
func TestPlatformStatesAreNotTakenYet(t *testing.T) {
	c, h := hostCatalog(t)
	var buf bytes.Buffer
	logged(c, &buf)
	off := platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{
		"state": {Value: platform.Value{Kind: platform.KindText, Text: "off"}, Quality: platform.QualityReported}}}
	s := hostHouse()
	s.States = []platform.State{off}
	if ack := h.Directory(s); ack.NeedFull || len(ack.Rejected) != 0 {
		t.Fatalf("ack %+v", ack)
	}
	want := []platform.Rejection{{ID: "light.x", Code: platform.RejectState}}
	if ack := h.States(platform.StateUpdate{States: []platform.State{off, {ID: "light.x"}}}); ack.NeedFull || !slices.Equal(ack.Rejected, want) {
		t.Errorf("ack %+v, want %v rejected", ack, want)
	}
	if ack := h.States(platform.StateUpdate{States: []platform.State{off, off}}); !ack.NeedFull || c.Ready() {
		t.Errorf("a state twice: ack %+v, ready %v; want a snapshot asked for, not ready", ack, c.Ready())
	}
	if !strings.Contains(buf.String(), "duplicate state") {
		t.Errorf("log = %q; want the reason of the refusal", buf.String())
	}
	if d, _ := c.Lookup("light.a"); d.State != "on" {
		t.Errorf("light.a = %+v; want the state of Home Assistant", d)
	}
	if !strings.Contains(buf.String(), "level=WARN msg=\"state update not applied") || !strings.Contains(buf.String(), "states=2") {
		t.Errorf("log = %q", buf.String())
	}
}

// The vocabulary of the specification has its categories with their actions.
func TestTheVocabularyHasCategoriesAndActions(t *testing.T) {
	v := vocabularyV0()
	for _, tc := range []struct {
		category, action       string
		hasCategory, hasAction bool
	}{
		{"light", "turn_on", true, true},
		{"lock", "unlock", true, true},
		{"light", "unlock", true, false},
		{"toaster", "read", false, false},
	} {
		if v.Category(tc.category) != tc.hasCategory || v.Action(tc.category, tc.action) != tc.hasAction {
			t.Errorf("%s/%s: category %v, action %v", tc.category, tc.action, v.Category(tc.category), v.Action(tc.category, tc.action))
		}
	}
}
