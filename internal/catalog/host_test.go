// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"bytes"
	"context"
	"fmt"
	"log/slog"
	"maps"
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
// floor with a room in it, a light that is on, a lock without areas and a sensor that has
// no state.
func hostHouse() platform.Snapshot {
	return platform.Snapshot{Rev: 1, Started: time.Now(),
		Areas: []platform.Area{{ID: "r1", Name: "Room", Parent: "f1"}, {ID: "f1", Name: "Floor", Floor: true},
			{ID: "z1", Name: "Zone", Parent: "f1"}, {ID: "r2", Name: "Inner", Parent: "z1"}},
		Resources: []platform.Resource{
			{ID: "light.a", Identity: "i-light", Name: "A", Category: "light", Areas: []string{"f1", "r1"}},
			{ID: "lock.b", Identity: "i-lock", Category: "lock"},
			{ID: "sensor.c", Identity: "i-sensor", Category: "sensor", Areas: []string{"r2"}},
		},
		States: []platform.State{on("light.a", "on"), on("lock.b", "locked")}}
}

// hostCatalog returns a connected catalog and the host an adapter sees: every message
// through JSON.
func hostCatalog(t testing.TB) (*Catalog, platform.Host) {
	c := New(nil)
	h := fake.JSON(t, fake.DirectoryOnly(c))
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
	if d := devices["light.a"]; d.Category != "light" || stateText(d) != "on" || !slices.Equal(d.Areas, []string{"r1", "f1"}) || d.Name != "A" {
		t.Errorf("light.a = %+v", d)
	}
	if d := devices["lock.b"]; d.Areas != nil || d.Category != "lock" {
		t.Errorf("lock.b = %+v", d)
	}
	// The identity the decision used goes with the command (platform.Target).
	if a, b := devices["light.a"].Identity, devices["lock.b"].Identity; a != "i-light" || b != "i-lock" {
		t.Errorf("identities %q, %q; want i-light, i-lock", a, b)
	}
	want := []Area{{ID: "f1", Name: "Floor", Floor: true}, {ID: "r1", Name: "Room", FloorID: "f1"}, {ID: "r2", Name: "Inner", FloorID: "f1"},
		{ID: "z1", Name: "Zone", FloorID: "f1"}}
	if got := c.Areas(); !slices.Equal(got, want) {
		t.Errorf("Areas = %+v\nwant %+v", got, want)
	}
	// The sensor gets a state: it is a device at once, with its resource.
	h.States(platform.StateUpdate{States: []platform.State{on("sensor.c", "1")}})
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
			if got := devicesOf(c); len(got) != len(before) || stateText(got["light.a"]) != "on" {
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
	for err, want := range map[error]string{platform.ErrGap: "gap", platform.ErrUpdate: "invalid update", platform.ErrDuplicateState: "duplicate state"} {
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
		// Events were lost up to change 2, though the adapter says that it is behind 1 only.
		"missed": {func(_ *Catalog, h platform.Host) { h.Status(platform.Status{Connected: true, Behind: 1, Missed: 2}) }, false},
		"missed, then a status without it": {func(_ *Catalog, h platform.Host) {
			h.Status(platform.Status{Connected: true, Behind: 1, Missed: 2})
			h.Status(platform.Status{Connected: true, Behind: 1})
		}, false},
		"missed, then read again": {func(_ *Catalog, h platform.Host) {
			h.Status(platform.Status{Connected: true, Missed: 2})
			s := hostHouse()
			s.Rev = 2
			h.Directory(s)
		}, true},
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

// A directory read before a connection ended is not used on the next one, also if the
// adapter names no newer revision then; one read afterwards is.
func TestADirectoryFromBeforeALossIsNotUsed(t *testing.T) {
	now := time.Now()
	c := New(nil)
	c.now = func() time.Time { return now }
	s := hostHouse()
	s.Started = now
	c.Status(platform.Status{Connected: true})
	c.Directory(s)
	if !c.Ready() || !c.Readable() {
		t.Fatal("not usable before the loss")
	}
	now = now.Add(time.Second)
	c.Status(platform.Status{})
	away := s
	away.Started = now
	c.Directory(away) // read and sent without a connection
	now = now.Add(time.Second)
	c.Status(platform.Status{Connected: true})
	for name, give := range map[string]func(){
		"nothing":        func() {},
		"the same again": func() { c.Directory(s) },
		"states":         func() { c.States(platform.StateUpdate{States: []platform.State{on("light.a", "off")}}) },
		"another status": func() { c.Status(platform.Status{Connected: true}) },
	} {
		give()
		if c.Ready() || c.Readable() {
			t.Errorf("after %s: ready %v, readable %v", name, c.Ready(), c.Readable())
		}
	}
	s.Started = now
	c.Directory(s)
	if !c.Ready() || !c.Readable() {
		t.Error("not usable with a directory of the new connection")
	}
}

// An update never brings back the states of before a loss: the first directory of a connection
// is a whole one that was begun on it, whatever the revisions and the times of an update say.
func TestAnUpdateIsNotTheFirstOfAConnection(t *testing.T) {
	now := time.Now()
	c := New(nil)
	c.now = func() time.Time { return now }
	s := hostHouse()
	s.Started = now
	c.Status(platform.Status{Connected: true})
	c.Directory(s)
	update := func(from uint64) platform.Ack {
		return c.Changed(platform.Update{From: from, To: from + 1, Started: now})
	}
	if ack := update(s.Rev); ack.NeedFull || !c.Ready() {
		t.Fatalf("on the same connection: %+v, ready %v", ack, c.Ready())
	}
	c.Status(platform.Status{Behind: s.Rev + 1}) // no time passes: the number alone tells
	c.Status(platform.Status{Connected: true, Behind: s.Rev + 2})
	refused := func(what string, ack platform.Ack) {
		t.Helper()
		if !ack.NeedFull || c.Ready() || c.Readable() {
			t.Errorf("%s: %+v, ready %v, readable %v", what, ack, c.Ready(), c.Readable())
		}
	}
	refused("first on the next connection", update(s.Rev+1))
	now = now.Add(time.Second)
	c.Status(platform.Status{})
	c.Status(platform.Status{Connected: true, Behind: s.Rev + 2})
	s.Rev += 2
	c.Directory(s) // read before the connection
	refused("after a snapshot of before", update(s.Rev))
	s.Started = now
	c.Directory(s)
	if ack := update(s.Rev); ack.NeedFull || !c.Ready() {
		t.Errorf("after a snapshot of the connection: %+v, ready %v", ack, c.Ready())
	}
}

// Nor does an update bring back the states of before events that were lost on the same
// connection: only a whole snapshot with that revision does.
func TestAnUpdateDoesNotMakeUpForLostEvents(t *testing.T) {
	c := New(nil)
	c.Status(platform.Status{Connected: true})
	s := hostHouse()
	s.Started = time.Now()
	c.Directory(s)
	update := func(from uint64) platform.Ack {
		return c.Changed(platform.Update{From: from, To: from + 1, Started: time.Now()})
	}
	lost := s.Rev + 1
	c.Status(platform.Status{Connected: true, Behind: lost, Missed: lost})
	refused := func(what string, ack platform.Ack) {
		t.Helper()
		if !ack.NeedFull || c.Ready() || c.Readable() {
			t.Errorf("%s: %+v, ready %v, readable %v", what, ack, c.Ready(), c.Readable())
		}
	}
	refused("after the loss", update(s.Rev))
	c.Directory(s) // it does not have what was lost
	refused("after a snapshot of before the loss", update(s.Rev))
	s.Rev = lost
	c.Directory(s)
	if ack := update(s.Rev); ack.NeedFull || !c.Ready() {
		t.Errorf("after a snapshot with the loss: %+v, ready %v", ack, c.Ready())
	}
}

// A clock of the adapter that runs ahead makes no directory newer than its message: it
// counts neither on the next connection nor longer than MaxAge.
func TestADirectoryFromTheFutureCountsAsOfNow(t *testing.T) {
	now := time.Now()
	c := New(nil)
	c.now = func() time.Time { return now }
	s := hostHouse()
	s.Started = now.Add(24 * time.Hour)
	c.Status(platform.Status{Connected: true})
	c.Directory(s)
	if !c.Ready() {
		t.Fatal("not usable at first")
	}
	now = now.Add(MaxAge)
	if !c.Ready() {
		t.Error("not usable for MaxAge")
	}
	now = now.Add(time.Second)
	if c.Ready() || c.Readable() {
		t.Error("usable for longer than MaxAge")
	}
	c.Directory(s)
	now = now.Add(time.Second)
	c.Status(platform.Status{})
	now = now.Add(time.Second)
	c.Status(platform.Status{Connected: true})
	if c.Ready() || c.Readable() {
		t.Error("usable on the next connection")
	}
}

// A snapshot brings all states: a resource without one in it is no device until a state
// comes, also if it had one before.
func TestASnapshotReplacesAllStates(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	h.States(platform.StateUpdate{States: []platform.State{on("sensor.c", "1")}})
	s := hostHouse()
	s.States = []platform.State{on("lock.b", "unlocked")}
	h.Directory(s)
	if got := slices.Sorted(maps.Keys(devicesOf(c))); !slices.Equal(got, []string{"lock.b"}) {
		t.Errorf("devices %v, want only lock.b", got)
	}
	if d, _ := c.Lookup("lock.b"); stateText(d) != "unlocked" {
		t.Errorf("lock.b = %+v", d)
	}
	// A refused snapshot changes no state.
	bad := hostHouse()
	bad.Started = time.Time{}
	h.Directory(bad)
	if d, ok := c.Lookup("lock.b"); !ok || stateText(d) != "unlocked" {
		t.Errorf("after a refused snapshot: lock.b = %+v, %v", d, ok)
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
	s := hostHouse()
	s.Resources[0].ID = "light.renamed"
	s.States[0].ID = "light.renamed"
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
	// The new device under the old ID has its own identity, so a command decided on the
	// old one is refused by the adapter.
	if d, ok := c.Lookup("lock.b"); !ok || d.Identity != "i-lock-2" || d.EntityID != "lock.b" {
		t.Errorf("lock.b = %+v, %v; want identity i-lock-2", d, ok)
	}
	if d, _ := c.Lookup("light.renamed"); d.Identity != "i-light" {
		t.Errorf("light.renamed identity %q; want i-light", d.Identity)
	}
}

// hostileScriptLimit bounds one hostile script, the oversized snapshot included.
const hostileScriptLimit = 60 * time.Second

// A hostile adapter never makes the catalog ready on what it must refuse, never makes it
// panic, and never replaces the last valid snapshot with an invalid one.
func TestHostileAdapters(t *testing.T) {
	for name := range fake.Hostile(hostHouse()) {
		t.Run(name, func(t *testing.T) {
			c, h := hostCatalog(t)
			base := hostHouse() // read on the connection
			script := fake.Hostile(base)[name]
			if name == "garbage" { // a name that is not UTF-8 has no JSON form
				h = fake.DirectoryOnly(c)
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
			valid := map[string]bool{"twice": true, "garbage": true, "identity changes": true, "hostile names": true}[name]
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

// A state update replaces the states it brings and removes those gone; a state the checks
// leave out as a whole removes the state of its resource, which is no device then.
// Readings and caps the checks leave out are dropped alone. Rejections are logged.
func TestStatesTakesStateUpdates(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	var buf bytes.Buffer
	logged(c, &buf)
	off := on("light.a", "off")
	off.Readings["volume"] = text("x")
	off.Caps = map[string]platform.ActionCap{"explode": {}}
	tooMany := on("lock.b", "locked")
	for i := range platform.MaxReadings {
		tooMany.Readings[fmt.Sprintf("r%d", i)] = text("x")
	}
	want := []platform.Rejection{{ID: "light.a", Code: platform.RejectCaps}, {ID: "light.a", Code: platform.RejectReading},
		{ID: "light.x", Code: platform.RejectState}, {ID: "lock.b", Code: platform.RejectState}}
	ack := h.States(platform.StateUpdate{States: []platform.State{off, {ID: "light.x"}, tooMany, on("sensor.c", "2")}})
	if ack.NeedFull || !slices.Equal(ack.Rejected, want) {
		t.Errorf("ack %+v, want %v rejected", ack, want)
	}
	devices := devicesOf(c)
	if d := devices["light.a"]; stateText(d) != "off" || len(d.Readings) != 1 || d.Caps != nil {
		t.Errorf("light.a = %+v", d)
	}
	if _, ok := devices["lock.b"]; ok {
		t.Error("lock.b keeps a state its update could not give")
	}
	if d := devices["sensor.c"]; stateText(d) != "2" {
		t.Errorf("sensor.c = %+v", d)
	}
	if !strings.Contains(buf.String(), "level=WARN msg=\"states or parts of them left out\" count=3") {
		t.Errorf("log = %q", buf.String())
	}
	buf.Reset()
	if ack := h.States(platform.StateUpdate{Gone: []string{"sensor.c", "light.x"}}); ack.NeedFull || len(ack.Rejected) != 1 {
		t.Errorf("gone: ack %+v", ack)
	}
	if _, ok := c.Lookup("sensor.c"); ok || !c.Ready() {
		t.Errorf("sensor.c still a device, or not ready %v", c.Ready())
	}
	if ack := h.States(platform.StateUpdate{States: []platform.State{on("light.a", "on")}}); ack.NeedFull || len(ack.Rejected) != 0 {
		t.Errorf("ack %+v", ack)
	}
	if buf.String() != "" && !strings.Contains(buf.String(), "count=1") {
		t.Errorf("log = %q", buf.String())
	}
}

// A state update refused as a whole changes nothing and asks for a snapshot; until it
// comes the catalog is not ready.
func TestARefusedStateUpdateAsksForASnapshot(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	var buf bytes.Buffer
	logged(c, &buf)
	off := on("light.a", "off")
	if ack := h.States(platform.StateUpdate{States: []platform.State{off, off}}); !ack.NeedFull || c.Ready() {
		t.Errorf("a state twice: ack %+v, ready %v; want a snapshot asked for, not ready", ack, c.Ready())
	}
	if !strings.Contains(buf.String(), "duplicate state") {
		t.Errorf("log = %q; want the reason of the refusal", buf.String())
	}
	if d, _ := c.Lookup("light.a"); stateText(d) != "on" {
		t.Errorf("light.a = %+v", d)
	}
	h.Directory(hostHouse())
	if !c.Ready() {
		t.Error("not ready after the snapshot")
	}
}

// An update applies to the last snapshot with the states of the state updates since.
func TestChangedKeepsTheStatesOfStateUpdates(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	h.States(platform.StateUpdate{States: []platform.State{on("sensor.c", "3"), on("light.x", "on")}, Gone: []string{"lock.b"}})
	s := hostHouse()
	ack := h.Changed(platform.Update{From: s.Rev, To: s.Rev + 1, Started: time.Now(),
		Changed: []platform.Resource{{ID: "light.x", Category: "light"}}})
	if ack.NeedFull {
		t.Fatalf("ack %+v", ack)
	}
	devices := devicesOf(c)
	if got := slices.Sorted(maps.Keys(devices)); !slices.Equal(got, []string{"light.a", "sensor.c"}) || stateText(devices["sensor.c"]) != "3" {
		t.Errorf("devices %v", devices)
	}
}

// Every hostile script of states leaves the catalog with only what the checks keep.
func TestHostileStates(t *testing.T) {
	for name, script := range fake.HostileStates(hostHouse()) {
		t.Run(name, func(t *testing.T) {
			c := New(nil)
			c.Status(platform.Status{Connected: true, Behind: 1})
			a := &fake.Adapter{Script: script}
			ctx, cancel := context.WithCancel(context.Background())
			done := make(chan error, 1)
			go func() { done <- a.Run(ctx, fake.DirectoryOnly(c)) }()
			waitWithin(t, hostileScriptLimit, "the script", func() bool { return len(a.Acks()) == len(script) })
			cancel()
			<-done
			for _, d := range c.All() {
				for n, r := range d.Readings {
					if kind, ok := platform.ReadingKind(d.Category, n); !ok || r.Quality != platform.QualityUnknown && r.Value.Kind != kind {
						t.Errorf("%s keeps reading %s %+v", d.EntityID, n, r)
					}
				}
				if len(d.Readings) > platform.MaxReadings {
					t.Errorf("%s keeps %d readings", d.EntityID, len(d.Readings))
				}
				for action := range d.Caps {
					if !vocabularyV0().Action(d.Category, action) {
						t.Errorf("%s keeps caps for %s", d.EntityID, action)
					}
				}
			}
			if d, ok := c.Lookup("light.a"); ok && name == "too many readings" {
				t.Errorf("light.a keeps a state with too many readings: %+v", d)
			}
		})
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

// The same bad state again is no news: the warning comes when the rejections of a resource
// change, every other time the log has a debug entry. A snapshot forgets the rejections
// of resources it no longer has.
func TestTheSameBadStateIsWarnedOfOnce(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	var buf bytes.Buffer
	c.log = slog.New(slog.NewTextHandler(&buf, &slog.HandlerOptions{Level: slog.LevelDebug}))
	bad := on("light.a", "off")
	bad.Readings["volume"] = text("x")
	worse := on("light.a", "off")
	worse.Readings["volume"] = text("x")
	worse.Caps = map[string]platform.ActionCap{"explode": {}}
	for _, step := range []struct {
		name  string
		u     platform.StateUpdate
		warns int
	}{
		{"bad", platform.StateUpdate{States: []platform.State{bad}}, 1},
		{"the same again", platform.StateUpdate{States: []platform.State{bad}}, 0},
		{"another resource, the same light", platform.StateUpdate{States: []platform.State{bad, on("sensor.c", "1")}}, 0},
		{"worse", platform.StateUpdate{States: []platform.State{worse}}, 1},
		{"good", platform.StateUpdate{States: []platform.State{on("light.a", "on")}}, 0},
		{"bad once more", platform.StateUpdate{States: []platform.State{bad}}, 1},
		{"unknown resource", platform.StateUpdate{States: []platform.State{on("light.x", "on")}}, 0},
		{"unknown resource again", platform.StateUpdate{States: []platform.State{on("light.x", "on")}}, 0},
	} {
		buf.Reset()
		h.States(step.u)
		if got := strings.Count(buf.String(), "level=WARN"); got != step.warns {
			t.Errorf("%s: %d warnings, want %d: %s", step.name, got, step.warns, buf.String())
		}
		if step.warns == 0 && strings.Contains(step.name, "again") && !strings.Contains(buf.String(), "level=DEBUG") {
			t.Errorf("%s: no debug entry: %s", step.name, buf.String())
		}
	}
	s := hostHouse()
	s.Resources = s.Resources[1:]
	s.States = s.States[1:]
	h.Directory(s)
	c.mu.RLock()
	_, kept := c.stateRejections["light.a"]
	c.mu.RUnlock()
	if kept {
		t.Error("the rejections of a resource the snapshot no longer has are kept")
	}
}

// The base of the next update keeps the states of a state update as checked: an invalid
// reading is not in it, and a state left out as a whole is not either. Changed still
// applies to it.
func TestTheBaseKeepsCheckedStates(t *testing.T) {
	c, h := hostCatalog(t)
	h.Directory(hostHouse())
	bad := on("light.a", "off")
	bad.Readings["volume"] = text("x")
	tooMany := on("lock.b", "unlocked")
	for i := range platform.MaxReadings {
		tooMany.Readings[fmt.Sprintf("r%d", i)] = text("x")
	}
	h.States(platform.StateUpdate{States: []platform.State{bad, tooMany, on("sensor.c", "3")}})
	c.mu.RLock()
	base := slices.Clone(c.sent.States)
	c.mu.RUnlock()
	byID := map[string]platform.State{}
	for _, st := range base {
		byID[st.ID] = st
	}
	if _, ok := byID["light.a"].Readings["volume"]; ok || stateText(Device{Available: true, Readings: byID["light.a"].Readings}) != "off" {
		t.Errorf("light.a in the base: %+v", byID["light.a"])
	}
	if _, ok := byID["lock.b"]; ok {
		t.Errorf("lock.b in the base: %+v", byID["lock.b"])
	}
	s := hostHouse()
	if ack := h.Changed(platform.Update{From: s.Rev, To: s.Rev + 1, Started: time.Now(),
		Changed: []platform.Resource{{ID: "light.x", Category: "light"}}}); ack.NeedFull {
		t.Fatalf("ack %+v", ack)
	}
	devices := devicesOf(c)
	if got := slices.Sorted(maps.Keys(devices)); !slices.Equal(got, []string{"light.a", "sensor.c"}) ||
		stateText(devices["light.a"]) != "off" || stateText(devices["sensor.c"]) != "3" {
		t.Errorf("devices %v", devices)
	}
}
