// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"fmt"
	"slices"
	"testing"
	"time"
)

func TestRenamesAreReportedAfterTheRefresh(t *testing.T) {
	src := house()
	r := newRig(t, src)
	r.c.SetAliases(newTestAliases())
	reports := make(chan []Rename, 4)
	r.c.OnRefresh(func(renames []Rename) { reports <- renames })
	r.run(t, 5*time.Millisecond)
	r.dir.reconnected()
	if got := <-reports; len(got) != 0 {
		t.Fatalf("first refresh reported renames %v", got)
	}

	rename(src, "light.kitchen", "light.kitchen_ceiling")
	r.dir.changed()
	got := <-reports
	if len(got) != 1 || got[0] != (Rename{Old: "light.kitchen", New: "light.kitchen_ceiling", Identity: "reg-light.kitchen"}) {
		t.Fatalf("renames = %v", got)
	}
	if _, ok := r.c.Lookup("light.kitchen_ceiling"); !ok {
		t.Error("the hook ran before the new snapshot")
	}

	// A change of the directory without a rename reports an empty list: the directory changed.
	r.dir.changed()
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

// The renamed resource is never decided on without its mark or its former ID: both move
// with the snapshot that brings the new ID, before it can be looked up.
func TestRenameMovesTheMarkWithTheSnapshot(t *testing.T) {
	src := house()
	r := loaded(t, src)
	marks := holdingMarks{"light.kitchen": true}
	r.c.SetMarks(marks)
	aliases := newTestAliases()
	r.c.SetAliases(aliases)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	rename(src, "light.kitchen", "light.kitchen_ceiling")
	r.dir.changed()
	// The state of the new ID may arrive before the snapshot.
	r.dir.state(on("light.kitchen_ceiling", "on"))
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); ok || r.c.Ready() {
		t.Errorf("renamed resource before the snapshot: %+v, ready %v", d, r.c.Ready())
	}
	if err := r.refresh(); err != nil || !r.c.Ready() {
		t.Fatalf("refresh: %v", err)
	}
	if d, ok := r.c.Lookup("light.kitchen_ceiling"); !ok || !d.Critical || !slices.Equal(d.Formers, []string{"light.kitchen"}) {
		t.Errorf("renamed resource = %+v, %v; want it critical, with its former ID", d, ok)
	}
}

// Renames found while Home-Mandate was away take effect with the first snapshot after.
func TestRenamesWhileAwayTakeEffect(t *testing.T) {
	src := house()
	r := loaded(t, src)
	aliases := newTestAliases()
	r.c.SetAliases(aliases)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	r.dir.disconnected()
	rename(src, "light.kitchen", "light.kitchen_ceiling")
	rename(src, "lock.front_door", "lock.entrance")
	r.dir.reconnected()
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
