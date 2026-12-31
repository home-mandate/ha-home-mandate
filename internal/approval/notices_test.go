// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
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
	for _, reason := range []string{"reason=unsupported", `reason="cannot be asked"`, `reason="another device"`} {
		if n := strings.Count(je.logs.String(), reason); n != 1 {
			t.Errorf("%d lines with %s, want 1, log:\n%s", n, reason, je.logs)
		}
	}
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

// hangs is a notifier whose phone at address never answers; the others get a message only
// while there is time for it.
type hangs struct {
	*fakeNotifier
	address string
}

func (h hangs) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if ch.Address == h.address {
		<-ctx.Done()
	}
	if ctx.Err() != nil {
		return ctx.Err()
	}
	return h.fakeNotifier.Send(ctx, ch, m)
}

// A phone that never answers takes no time from the next one, neither when the notice is
// sent nor when the adapter is asked for the phone.
func TestAPhoneThatHangsLeavesTimeForTheNext(t *testing.T) {
	t.Run("sending", func(t *testing.T) {
		je := owing(t, idOpen)
		je.journal.noticeTimeout = 200 * time.Millisecond
		if n, err := je.journal.Announce(t.Context(), hangs{je.notifier, "mobile_app_markus"}, nil); err != nil || n != 1 {
			t.Errorf("Announce = %d, %v; want 1", n, err)
		}
		if s := je.notifier.count(); s != 1 {
			t.Errorf("%d sent, want one to the other phone", s)
		}
	})
	t.Run("asking", func(t *testing.T) {
		je := owing(t, idOpen)
		je.journal.noticeTimeout, je.approvers.resolveTimeout = 300*time.Millisecond, 200*time.Millisecond
		je.nobodyReached(true)
		je.announce(t, 0)
		je.nobodyReached(false)
		je.approvers.SetResolver(LegacyAdapter, func(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
			if len(chs) > 1 || chs[0].Address == "mobile_app_markus" {
				<-ctx.Done()
				return nil, ctx.Err()
			}
			return []platform.ChannelStatus{{Channel: chs[0], State: platform.ChannelOK}}, nil
		}, nil)
		if n, err := je.journal.Announce(t.Context(), hangs{je.notifier, ""}, je.approvers); err != nil || n != 1 {
			t.Errorf("Announce = %d, %v; want 1", n, err)
		}
	})
}

// A row that cannot be marked does not hold up the notices after it.
func TestARowThatCannotBeMarkedHoldsUpNoOther(t *testing.T) {
	je := owing(t, idOpen, idExecuting)
	if _, err := je.db.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON approval_journal WHEN OLD.id = '` + idOpen + `' BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
		t.Fatal(err)
	}
	if n, err := je.journal.Announce(t.Context(), je.notifier, nil); !errors.Is(err, ErrJournal) || n != 2 {
		t.Errorf("Announce = %d, %v; want 2 and an error", n, err)
	}
	if rows := je.rows(t); rows[0].Notice == "" || rows[1].Notice != "" {
		t.Errorf("notices %q and %q, want only the second marked", rows[0].Notice, rows[1].Notice)
	}
}

// A row that names nobody and cannot be marked is no notice that arrived, and an error of
// its content once.
func TestARowWithNobodyToTellThatCannotBeMarked(t *testing.T) {
	je := owing(t, idOpen)
	for _, s := range []string{`UPDATE approval_journal SET notified = '{'`,
		`CREATE TRIGGER broken BEFORE UPDATE ON approval_journal BEGIN SELECT RAISE(ABORT, 'broken'); END`} {
		if _, err := je.db.Exec(s); err != nil {
			t.Fatal(err)
		}
	}
	for range 2 {
		if n, err := je.journal.Announce(t.Context(), je.notifier, nil); !errors.Is(err, ErrJournal) || errors.Is(err, ErrNoticeUnmarked) || n != 0 {
			t.Errorf("Announce = %d, %v", n, err)
		}
	}
	if n := strings.Count(je.logs.String(), "level=ERROR"); n != 1 {
		t.Errorf("%d errors, want 1:\n%s", n, je.logs)
	}
}

// A notice goes out until its request ended a day ago, also if the row is there still.
func TestANoticeIsSentForADay(t *testing.T) {
	for age, want := range map[time.Duration]int{keepEnded: 1, keepEnded + time.Millisecond: 0} {
		je := owing(t, idOpen)
		je.now = je.now.Add(age)
		je.announce(t, want)
	}
}

// Notices deleted while they are owed are a warning with their number, whatever deletes
// them; one that arrived and only could not be marked is not among them.
func TestNoticesGivenUpAreLogged(t *testing.T) {
	const warning = `level=WARN msg="notices after a restart given up: they reached nobody within a day" notices=1`
	idUnmarked := strings.Repeat("5", 32)
	for name, deleted := range map[string]func(je *journalEnv, round int) error{
		"retention": func(je *journalEnv, _ int) error { _, err := je.journal.Expire(t.Context()); return err },
		"new request": func(je *journalEnv, round int) error {
			je.open(t, strings.Repeat(string(rune('6'+round)), 32))
			return nil
		},
	} {
		t.Run(name, func(t *testing.T) {
			je := owing(t, idUnmarked)
			if _, err := je.db.Exec(`CREATE TRIGGER broken BEFORE UPDATE ON approval_journal WHEN OLD.id = '` + idUnmarked + `' BEGIN SELECT RAISE(ABORT, 'broken'); END`); err != nil {
				t.Fatal(err)
			}
			if n, err := je.journal.Announce(t.Context(), je.notifier, nil); err == nil || n != 1 {
				t.Fatalf("Announce = %d, %v", n, err)
			}
			for _, id := range []string{idOpen, idExecuting} {
				je.open(t, id)
			}
			if _, err := je.journal.Recover(t.Context(), je.log); err != nil {
				t.Fatal(err)
			}
			if _, err := je.db.Exec(`UPDATE approval_journal SET notice = '' WHERE id = ?`, idExecuting); err != nil {
				t.Fatal(err)
			}
			je.now = je.now.Add(keepEnded + time.Millisecond)
			for round := range 2 {
				if err := deleted(je, round); err != nil {
					t.Fatal(err)
				}
			}
			if n := strings.Count(je.logs.String(), warning); n != 1 || strings.Count(je.logs.String(), "given up") != 1 {
				t.Errorf("warned %d times, want once, log:\n%s", n, je.logs)
			}
		})
	}
}

// Two calls at once send a notice once: the second waits and finds nothing owed.
func TestTwoAttemptsAtOnceSendANoticeOnce(t *testing.T) {
	je := owing(t, idOpen)
	begun, release := make(chan struct{}, 8), make(chan struct{})
	je.notifier.before = func(string) { begun <- struct{}{}; <-release }
	told := make(chan int, 2)
	announce := func() {
		n, err := je.journal.Announce(t.Context(), je.notifier, nil)
		if err != nil {
			t.Error(err)
		}
		told <- n
	}
	go announce()
	<-begun
	go announce()
	select {
	case <-begun:
		t.Error("a second attempt sends during the first")
	case <-time.After(testwait.Never):
	}
	close(release)
	if n := <-told + <-told; n != 1 || je.notifier.count() != 2 {
		t.Errorf("%d told with %d messages, want 1 with one to each phone", n, je.notifier.count())
	}
}

// An attempt called off is not the first failure: the next one that fails still warns.
func TestACalledOffAttemptIsNoFirstFailure(t *testing.T) {
	je := owing(t, idOpen)
	je.nobodyReached(true)
	ctx, cancel := context.WithCancel(t.Context())
	je.notifier.before = func(string) { cancel() }
	if n, err := je.journal.Announce(ctx, je.notifier, nil); err != nil || n != 0 {
		t.Errorf("Announce = %d, %v; want 0", n, err)
	}
	const warning = `level=WARN msg="notice after a restart not delivered"`
	if strings.Contains(je.logs.String(), warning) {
		t.Errorf("warned of an attempt called off:\n%s", je.logs)
	}
	je.announce(t, 0)
	if n := strings.Count(je.logs.String(), warning); n != 2 {
		t.Errorf("%d warnings of the first failure, want one for each phone:\n%s", n, je.logs)
	}
}
