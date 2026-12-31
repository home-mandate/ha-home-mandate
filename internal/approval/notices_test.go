// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Tests of the notices about requests a restart ended (Journal.Announce, issue #302).

// owing is a journal with a notice owed for each of ids, logging everything as text.
func owing(t *testing.T, ids ...string) *journalEnv {
	t.Helper()
	je := newJournalEnv(t)
	je.journal = je.nextProcess()
	for _, id := range ids {
		je.open(t, id)
	}
	if _, err := je.journal.Recover(t.Context(), je.log); err != nil {
		t.Fatal(err)
	}
	return je
}

// nextProcess is the journal as another process has it.
func (je *journalEnv) nextProcess() *Journal {
	j := NewJournal(je.db, slog.New(slog.NewTextHandler(je.logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	j.SetClock(je.journal.now)
	return j
}

// nobodyReached makes every phone fail, or work again.
func (je *journalEnv) nobodyReached(fail bool) {
	je.notifier.setFail("mobile_app_markus", fail)
	je.notifier.setFail("mobile_app_anna", fail)
}

func (je *journalEnv) announce(t *testing.T, want int) {
	t.Helper()
	if n, err := je.journal.Announce(t.Context(), je.notifier, nil); err != nil || n != want {
		t.Fatalf("Announce = %d, %v; want %d", n, err, want)
	}
}

// Only what reached somebody is counted: neither a notice that failed nor one of a row that
// names nobody.
func TestAnnounceCountsWhatWasDelivered(t *testing.T) {
	je := owing(t, idOpen, idExecuting)
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = '[]' WHERE id = ?`, idExecuting); err != nil {
		t.Fatal(err)
	}
	je.nobodyReached(true)
	je.announce(t, 0)
	je.nobodyReached(false)
	je.announce(t, 1)
	je.announce(t, 0)
	if n := je.notifier.count(); n != 2 {
		t.Errorf("%d sent, want one to each phone", n)
	}
}

// A notice that keeps failing is a warning once per process, whatever fails.
func TestANoticeThatKeepsFailingWarnsOnce(t *testing.T) {
	je := owing(t, idOpen)
	if _, err := je.db.Exec(`UPDATE approval_journal SET decision = '{', notified = replace(notified, '[', '[{},')`); err != nil {
		t.Fatal(err)
	}
	je.nobodyReached(true)
	loud := func() int {
		return strings.Count(je.logs.String(), "level=WARN") + strings.Count(je.logs.String(), "level=ERROR")
	}
	je.announce(t, 0)
	first := loud()
	if first != 4 { // the devices, the decision, and each phone
		t.Errorf("%d warnings of the first failure, log:\n%s", first, je.logs)
	}
	for range 3 {
		je.announce(t, 0)
	}
	if n := loud(); n != first {
		t.Errorf("%d more warnings, log:\n%s", n-first, je.logs)
	}
	if !strings.Contains(je.logs.String(), `level=DEBUG msg="notice after a restart not delivered"`) {
		t.Errorf("the later failures are not in the log:\n%s", je.logs)
	}
	je.journal = je.nextProcess()
	je.announce(t, 0)
	if n := loud(); n != 2*first {
		t.Errorf("%d warnings of the next process, want %d", n-first, first)
	}
}

// Once a notice failed its phones are asked for before it is tried again: the adapter, which
// warns of each message it refuses, gets one only for a phone it reaches now.
func TestANoticeIsTriedAgainOnlyOnPhonesThatReach(t *testing.T) {
	je := owing(t, idOpen)
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = ?`,
		`[{"user_id":"`+u1+`","adapter":"hass","kind":"push","address":"mobile_app_markus","binding":"dev-1","lang":"de"}]`); err != nil {
		t.Fatal(err)
	}
	markus := boundPhone("mobile_app_markus", "dev-1")
	r := &resolver{}
	set := func(st platform.ChannelStatus, err error) {
		r.mu.Lock()
		defer r.mu.Unlock()
		r.status, r.err = map[string]platform.ChannelStatus{"mobile_app_markus": st}, err
	}
	je.approvers.SetResolver(LegacyAdapter, r.resolve, nil)
	var tries atomic.Int32
	je.notifier.before = func(string) { tries.Add(1) }
	je.notifier.setFail("mobile_app_markus", true)
	announce := func(what string, want int32, delivered int) {
		t.Helper()
		if n, err := je.journal.Announce(t.Context(), boundOnly{je.notifier}, je.approvers); err != nil || n != delivered || tries.Load() != want {
			t.Errorf("%s: %d delivered, %v, %d messages so far; want %d and %d", what, n, err, tries.Load(), delivered, want)
		}
	}
	set(platform.ChannelStatus{Channel: markus, State: platform.ChannelUnsupported}, nil)
	announce("the first time", 1, 0)
	announce("no service yet", 1, 0)
	set(platform.ChannelStatus{}, context.DeadlineExceeded)
	announce("the adapter cannot be asked", 1, 0)
	set(platform.ChannelStatus{Channel: boundPhone("mobile_app_markus", "dev-2"), State: platform.ChannelOK}, nil)
	announce("another phone", 1, 0)
	je.notifier.setFail("mobile_app_markus", false)
	set(platform.ChannelStatus{Channel: markus, State: platform.ChannelOK}, nil)
	announce("the service is there", 2, 1)
	announce("told", 2, 0)
}

// A notice that arrived but could not be marked is not sent again by this process, only
// marked.
func TestADeliveredNoticeIsOnlyMarkedAgain(t *testing.T) {
	je := owing(t, idOpen)
	if _, err := je.db.Exec(`CREATE TRIGGER full BEFORE UPDATE ON approval_journal BEGIN SELECT RAISE(ABORT, 'disk full'); END`); err != nil {
		t.Fatal(err)
	}
	if n, err := je.journal.Announce(t.Context(), je.notifier, nil); err == nil || n != 1 {
		t.Errorf("Announce = %d, %v; want 1 and an error", n, err)
	}
	if _, err := je.db.Exec(`DROP TRIGGER full`); err != nil {
		t.Fatal(err)
	}
	je.announce(t, 0)
	if n := je.notifier.count(); n != 2 {
		t.Errorf("%d sent, want one to each phone", n)
	}
	if rows := je.rows(t); rows[0].Notice != "" {
		t.Errorf("owed still: %+v", rows[0])
	}
}

// When the attempt is called off, a notice that arrived is marked nevertheless; the next
// ones are not tried, are owed still, and nothing is a warning.
func TestAnnounceCalledOff(t *testing.T) {
	je := owing(t, idOpen, idExecuting)
	ctx, cancel := context.WithCancel(t.Context())
	je.notifier.before = func(string) { cancel() }
	if n, err := je.journal.Announce(ctx, je.notifier, nil); err != nil || n != 1 {
		t.Errorf("Announce = %d, %v; want 1", n, err)
	}
	if rows := je.rows(t); rows[0].Notice != "" || rows[1].Notice == "" {
		t.Errorf("notices %q and %q, want only the second owed", rows[0].Notice, rows[1].Notice)
	}
	if log := je.logs.String(); strings.Contains(log, "notice after a restart") {
		t.Errorf("log:\n%s", log)
	}
}
