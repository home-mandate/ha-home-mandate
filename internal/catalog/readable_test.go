package catalog

import (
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
	r.dir.Reconnected()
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
