package catalog

import (
	"context"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// While a registry change is fetched, the last directory can still be read, but nothing
// is decided on it (#285).
func TestReadableWhileARegistryChangeIsFetched(t *testing.T) {
	r := loaded(t, house())
	r.handle(event(t, "area_registry_updated", map[string]any{"action": "update"}))
	if r.c.Ready() {
		t.Fatal("ready with a pending registry change")
	}
	if !r.c.Readable() {
		t.Fatal("not readable with a pending registry change")
	}
	if err := r.refresh(); err != nil || !r.c.Ready() || !r.c.Readable() {
		t.Errorf("after the refresh: err %v, ready %v, readable %v", err, r.c.Ready(), r.c.Readable())
	}
}

// The last directory is read for at most StaleReadMax after it fell behind.
func TestNotReadableOnceTheDirectoryIsBehindTooLong(t *testing.T) {
	r := loaded(t, house())
	start := time.Now()
	now := start
	r.c.mu.Lock()
	r.c.now = func() time.Time { return now }
	r.c.loaded = start
	r.c.mu.Unlock()
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update"}))
	now = start.Add(StaleReadMax / 2)
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update"}))
	now = start.Add(StaleReadMax)
	if !r.c.Readable() {
		t.Error("not readable at StaleReadMax")
	}
	now = now.Add(time.Nanosecond)
	if r.c.Readable() {
		t.Error("readable beyond StaleReadMax; a later change must not move the start")
	}
	r.c.mu.Lock()
	r.c.now = time.Now
	r.c.mu.Unlock()
	if err := r.refresh(); err != nil || !r.c.Readable() {
		t.Fatalf("after the refresh: err %v, readable %v", err, r.c.Readable())
	}
	// A new change starts a new limit.
	r.c.mu.Lock()
	start = time.Now()
	now = start
	r.c.now = func() time.Time { return now }
	r.c.mu.Unlock()
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update"}))
	now = start.Add(StaleReadMax)
	if !r.c.Readable() {
		t.Error("the limit of an earlier change still counts")
	}
}

// After the connection was lost, events may be missing: the states of the last directory
// may be old, and nothing is read until a directory of the new connection is taken.
func TestNotReadableAfterTheConnectionWasLost(t *testing.T) {
	r := loaded(t, house())
	r.dir.Disconnected()
	if r.c.Readable() {
		t.Error("readable while disconnected")
	}
	r.dir.Reconnected(context.Background())
	if r.c.Readable() {
		t.Error("readable after a reconnect, before a directory of the new connection")
	}
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update"}))
	if r.c.Readable() {
		t.Error("readable after a reconnect and a registry change")
	}
	if err := r.refresh(); err != nil || !r.c.Readable() || !r.c.Ready() {
		t.Errorf("after the refresh: err %v, ready %v, readable %v", err, r.c.Ready(), r.c.Readable())
	}
}

// Readable is never looser than Ready on anything but a fetched registry change.
func TestNotReadableWhereNotReady(t *testing.T) {
	t.Run("before the first directory", func(t *testing.T) {
		if connected(t, house()).c.Readable() {
			t.Error("readable")
		}
	})
	t.Run("a refused directory", func(t *testing.T) {
		r := loaded(t, house())
		r.c.refuse(platform.ErrGap)
		if r.c.Readable() {
			t.Error("readable")
		}
	})
	t.Run("too old", func(t *testing.T) {
		r := loaded(t, house())
		r.c.mu.Lock()
		at := r.c.loaded.Add(MaxAge + time.Second)
		r.c.now = func() time.Time { return at }
		r.c.mu.Unlock()
		if r.c.Readable() {
			t.Error("readable")
		}
	})
	t.Run("renames overflow", func(t *testing.T) {
		r := loaded(t, house())
		aliases := &overflowAliases{Renames: newTestAliases(), overflow: true}
		r.c.SetAliases(aliases)
		if r.c.Readable() {
			t.Error("readable")
		}
	})
}

// A removed entity's ID may be taken by another one (a rename onto it): its states would
// go to the old resource, under the old name and areas. Nothing is read until the next
// snapshot.
func TestNotReadableAfterAnEntityWasRemoved(t *testing.T) {
	src := house()
	r := loaded(t, src)
	r.handle(stateRemoved(t, "light.kitchen"))
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": "light.kitchen"}))
	r.handle(stateChanged(t, state("light.kitchen", "on", map[string]any{"friendly_name": "Bedroom"})))
	if r.c.Readable() {
		d, _ := r.c.Lookup("light.kitchen")
		t.Fatalf("readable after a removal, light.kitchen = %+v", d)
	}
	if err := r.refresh(); err != nil || !r.c.Readable() {
		t.Errorf("after the refresh: err %v, readable %v", err, r.c.Readable())
	}
}

// A removal alone changes no decision: while the catalog is ready, it stays readable.
func TestAReadyCatalogStaysReadableAfterARemoval(t *testing.T) {
	r := loaded(t, house())
	r.handle(stateRemoved(t, "light.kitchen"))
	if !r.c.Ready() || !r.c.Readable() {
		t.Errorf("ready %v, readable %v", r.c.Ready(), r.c.Readable())
	}
	r.handle(event(t, "entity_registry_updated", map[string]any{"action": "update"}))
	if r.c.Readable() {
		t.Error("readable behind a change after a removal")
	}
}

// Events the adapter could not read are lost: the last directory's states may be old,
// so it is not read until a snapshot taken after them (platform.Status.Missed).
func TestNotReadableAfterAnEventWasLost(t *testing.T) {
	r := loaded(t, house())
	r.handle(event(t, "state_changed", map[string]any{"entity_id": 7}))
	if r.c.Readable() {
		t.Error("readable after a malformed state event")
	}
	if err := r.refresh(); err != nil || !r.c.Readable() {
		t.Errorf("after the refresh: err %v, readable %v", err, r.c.Readable())
	}
}
