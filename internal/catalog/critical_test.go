// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog_test

import (
	"context"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

func newMarks(t *testing.T) (*catalog.Marks, *store.Store) {
	t.Helper()
	s, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	m, err := catalog.LoadMarks(context.Background(), s.DB())
	if err != nil {
		t.Fatal(err)
	}
	return m, s
}

func TestMarksAreStoredAndSurviveARestart(t *testing.T) {
	m, s := newMarks(t)
	ctx := context.Background()
	if m.Critical("switch.door_opener") || len(m.All()) != 0 {
		t.Fatal("a new household has critical entities")
	}
	for _, id := range []string{"switch.door_opener", "cover.ground_floor"} {
		if err := m.Set(ctx, id, true, "user-1"); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.Set(ctx, "switch.door_opener", true, "user-2"); err != nil {
		t.Errorf("marking twice: %v", err)
	}
	if !m.Critical("switch.door_opener") || m.Critical("switch.other") || !slices.Equal(m.All(), []string{"cover.ground_floor", "switch.door_opener"}) {
		t.Errorf("marks = %v", m.All())
	}
	again, err := catalog.LoadMarks(ctx, s.DB())
	if err != nil || !slices.Equal(again.All(), m.All()) {
		t.Fatalf("after a restart: %v, %v", again.All(), err)
	}
	if err := m.Set(ctx, "cover.ground_floor", false, "user-1"); err != nil {
		t.Fatal(err)
	}
	if err := m.Set(ctx, "cover.never_marked", false, "user-1"); err != nil {
		t.Errorf("removing a mark that does not exist: %v", err)
	}
	if m.Critical("cover.ground_floor") || len(m.All()) != 1 {
		t.Errorf("marks after removing one = %v", m.All())
	}
}

func TestMarksRejectBadInput(t *testing.T) {
	m, s := newMarks(t)
	ctx := context.Background()
	for name, id := range map[string]string{"empty": "", "space": "switch door", "non-ASCII": "switch.tür", "too long": strings.Repeat("a", 256)} {
		if err := m.Set(ctx, id, true, "user-1"); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if err := m.Set(ctx, "switch.x", true, ""); err == nil {
		t.Error("mark without a user accepted")
	}
	_ = s.Close()
	if err := m.Set(ctx, "switch.x", true, "user-1"); err == nil || m.Critical("switch.x") {
		t.Error("a mark that could not be stored is in effect")
	}
	if _, err := catalog.LoadMarks(ctx, s.DB()); err == nil {
		t.Error("LoadMarks on a closed database succeeded")
	}
}

func TestCarryMarksTheNewIDOfARenamedEntity(t *testing.T) {
	m, s := newMarks(t)
	ctx := context.Background()
	if err := m.Set(ctx, "lock.cellar", true, "user-1"); err != nil {
		t.Fatal(err)
	}
	carried, err := m.Carry(ctx, "lock.cellar", "lock.cellar_door")
	if err != nil || !carried {
		t.Fatalf("Carry = %v, %v", carried, err)
	}
	// The old ID keeps its mark: an entity that takes it later is protected too.
	if !m.Critical("lock.cellar_door") || !m.Critical("lock.cellar") {
		t.Errorf("marks after carry: %v", m.All())
	}
	reloaded, err := catalog.LoadMarks(ctx, s.DB())
	if err != nil || !reloaded.Critical("lock.cellar_door") {
		t.Errorf("carried mark not stored: %v", err)
	}
	var by string
	if err := s.DB().QueryRowContext(ctx, `SELECT marked_by FROM critical_entities WHERE entity_id = 'lock.cellar_door'`).Scan(&by); err != nil || by != "system" {
		t.Errorf("marked_by = %q, %v", by, err)
	}

	carried, err = m.Carry(ctx, "light.kitchen", "light.kitchen_ceiling")
	if err != nil || carried || m.Critical("light.kitchen_ceiling") {
		t.Errorf("unmarked entity: Carry = %v, %v", carried, err)
	}
	if _, err := m.Carry(ctx, "lock.cellar", "lock. bad"); err == nil {
		t.Error("Carry accepted an invalid entity ID")
	}
}

func TestHoldMarksTheNewIDAtOnceInMemory(t *testing.T) {
	m, s := newMarks(t)
	ctx := context.Background()
	if err := m.Set(ctx, "lock.cellar", true, "user-1"); err != nil {
		t.Fatal(err)
	}
	if !m.Hold("lock.cellar", "lock.cellar_door") || !m.Critical("lock.cellar_door") {
		t.Fatal("Hold did not mark the new ID")
	}
	if m.Hold("lock.cellar", "lock.cellar_door") || m.Hold("light.kitchen", "light.x") || m.Hold("lock.cellar", "lock. bad") {
		t.Error("Hold marked again, an unmarked entity, or an invalid ID")
	}
	// Held, not stored: a restart before Carry would lose it, so Carry stores it.
	if reloaded, _ := catalog.LoadMarks(ctx, s.DB()); reloaded.Critical("lock.cellar_door") {
		t.Error("Hold wrote to the database")
	}
	if carried, err := m.Carry(ctx, "lock.cellar", "lock.cellar_door"); err != nil || !carried {
		t.Errorf("Carry after Hold = %v, %v", carried, err)
	}
	if reloaded, _ := catalog.LoadMarks(ctx, s.DB()); !reloaded.Critical("lock.cellar_door") {
		t.Error("Carry did not store the held mark")
	}
}

// Reading the marks (every decision does) never waits for a write that waits for the
// database, e.g. while an action holds the audit log.
func TestReadingMarksDoesNotWaitForAWrite(t *testing.T) {
	m, s := newMarks(t)
	ctx := context.Background()
	if err := m.Set(ctx, "lock.cellar", true, "user-1"); err != nil {
		t.Fatal(err)
	}
	busy, err := s.DB().BeginTx(ctx, nil) // holds the write lock
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan error, 1)
	go func() { done <- m.Set(ctx, "lock.garage", true, "user-1") }()
	time.Sleep(100 * time.Millisecond) // the write is waiting for the database now
	start := time.Now()
	if !m.Critical("lock.cellar") || m.Critical("lock.garage") {
		t.Error("marks read wrong while a write waits")
	}
	// A read that waited for the write would wait for the database's busy timeout (15 s).
	if waited := time.Since(start); waited > testwait.Never {
		t.Errorf("reading waited %v for the write", waited)
	}
	_ = busy.Rollback()
	if err := <-done; err != nil || !m.Critical("lock.garage") {
		t.Errorf("write after the database was free: %v", err)
	}
}
