// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"context"
	"database/sql"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// stopper is everything a round asks. At one of the calls it ends the round's context, as
// the stop of the gateway does, and lets that call fail with it or still work.
type stopper struct {
	h     *harness
	at    string
	fails bool
	end   context.CancelFunc
	err   error // what the call fails with instead of the context
	met   bool
}

func (s *stopper) call(ctx context.Context, name string) error {
	if name == s.at && !s.met {
		s.met = true
		s.end()
		if s.err != nil || !s.fails {
			return s.err
		}
	}
	if s.met && s.fails {
		return ctx.Err()
	}
	return nil
}

func (s *stopper) Key(ctx context.Context, recheck bool) (Digest, error) {
	name := "key"
	if recheck {
		name = "key again"
	}
	if err := s.call(ctx, name); err != nil {
		return Digest{}, err
	}
	return s.h.key.Key(ctx, recheck)
}

func (s *stopper) Name() string { return s.h.spotter.Name() }
func (s *stopper) Fetch(ctx context.Context, name, cursor string) (Batch, error) {
	if err := s.call(ctx, "fetch"); err != nil {
		return Batch{}, err
	}
	b, err := s.h.spotter.Fetch(ctx, name, cursor)
	b.Unread = 0 // a finding of its own, whatever the context
	return b, err
}

func (s *stopper) List(ctx context.Context) ([]approval.Approver, error) {
	if err := s.call(ctx, "approvers"); err != nil {
		return nil, err
	}
	return s.h.appr.List(ctx)
}
func (s *stopper) HoldsLogin(ctx context.Context, person, subject string) (bool, error) {
	return s.h.appr.HoldsLogin(ctx, person, subject)
}
func (s *stopper) Logins(ctx context.Context, ids []string) (people.Logins, error) {
	return s.h.appr.Logins(ctx, ids)
}

func (s *stopper) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if err := s.call(ctx, "send"); err != nil {
		return err
	}
	return s.h.ha.Send(ctx, ch, m)
}
func (s *stopper) Clear(ctx context.Context, ch platform.Channel, key string) error {
	if err := s.call(ctx, "take back"); err != nil {
		return err
	}
	return s.h.ha.Clear(ctx, ch, key)
}

func (s *stopper) AppendTx(ctx context.Context, tx *sql.Tx, e audit.Entry) (int64, error) {
	if err := s.call(ctx, "record"); err != nil {
		return 0, err
	}
	return s.h.audit.AppendTx(ctx, tx, e)
}
func (s *stopper) RecordCTStatus(ctx context.Context, status string) error {
	if err := s.call(ctx, "status"); err != nil {
		return err
	}
	return s.h.audit.RecordCTStatus(ctx, status)
}

// stoppedBell is the bell of a stopper.
type stoppedBell struct{ s *stopper }

func (b stoppedBell) Ring(ctx context.Context, id string, m platform.Message) error {
	if err := b.s.call(ctx, "ring"); err != nil {
		return err
	}
	return b.s.h.ha.ring(ctx, id, m)
}
func (b stoppedBell) Clear(ctx context.Context, id string) error { return b.s.h.ha.clearBell(ctx, id) }

// failures are the errors and warnings of a log, without the finding itself.
func failures(log string) []string {
	return slices.DeleteFunc(strings.Split(log, "\n"), func(line string) bool {
		return !strings.Contains(line, "level=ERROR") && !strings.Contains(line, "level=WARN") ||
			strings.Contains(line, "certificate for the public name not obtained by Home-Mandate")
	})
}

// A stop during a round is no failure, whatever the round is at: the next start makes
// another. The round finds a certificate that is not the gateway's, tells the approvers and
// takes back a confirmation nobody answered; "fetch nothing" finds none.
func TestAStopDuringARoundIsNoFailure(t *testing.T) {
	for _, at := range []string{"before", "key", "fetch", "fetch nothing", "record", "key again", "approvers", "send", "ring", "status", "take back"} {
		for _, fails := range []bool{true, false} {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s, _ := newStopper(t, at)
			s.fails, s.end = fails, cancel
			h := s.h
			if at == "before" {
				s.met = true
				cancel()
			}
			h.w.Round(ctx)
			if said := failures(h.logs.String()); len(said) > 0 || !s.met {
				t.Errorf("%s, fails %v: reached %v, log %s", at, fails, s.met, said)
			}
		}
	}
}

// newStopper is a stopper at a call of the next round, and the database of its store.
func newStopper(t *testing.T, at string) (*stopper, *sql.DB) {
	t.Helper()
	h := newHarness(t)
	store, db := newStore(t)
	h.store, h.w.cfg.Store, h.audit = store, store, audit.New(db, "household:t")
	h.w.cfg.Audit = h.audit
	ackFor(t, h)
	h.clock.advance(5 * time.Minute)
	if at == "fetch nothing" {
		at = "fetch"
	} else {
		h.spotter.add(foreign("another", t0, t0.Add(90*24*time.Hour)))
	}
	s := &stopper{h: h, at: at, end: func() {}}
	c := &h.w.cfg
	c.Key, c.Sources, c.Approvers, c.Notifier, c.Bell, c.Audit = s, []Source{s}, s, s, stoppedBell{s}, s
	h.logs.reset()
	return s, db
}

// What fails at the same places while the gateway runs is reported: a call that fails, or
// the database from that call on.
func TestAFailureDuringARoundIsReported(t *testing.T) {
	const store, record = "store unavailable", "audit log write failed"
	for at, want := range map[string]struct{ call, database []string }{
		"key":           {[]string{"own certificate not readable"}, []string{"server key not stored", store, store, store}},
		"fetch":         {[]string{"query failed"}, []string{"certificate not stored", store, store}},
		"fetch nothing": {[]string{"query failed"}, []string{store, store, store}},
		"record":        {[]string{record}, nil},
		"key again":     {[]string{"own certificate not readable"}, []string{"server key not stored", store, store}},
		"approvers":     {[]string{"approvers unreadable"}, []string{store, store}},
		"send":          {[]string{"notification not delivered"}, []string{store, store}},
		"ring":          {[]string{"hint on the platform not updated"}, []string{store}},
		"status":        {[]string{record}, []string{record}},
		"take back":     {[]string{"notification not removed"}, nil},
	} {
		check := func(what string, s *stopper, want []string) {
			t.Helper()
			s.h.round()
			said := failures(s.h.logs.String())
			ok := s.met && len(said) == len(want)
			for i := 0; ok && i < len(want); i++ {
				ok = strings.Contains(said[i], want[i])
			}
			if !ok {
				t.Errorf("%s, %s: reached %v, log %q, want %q", at, what, s.met, said, want)
			}
		}
		s, _ := newStopper(t, at)
		s.err = errors.New("broken")
		check("the call", s, want.call)
		if want.database != nil {
			s, db := newStopper(t, at)
			s.end = func() { _ = db.Close() }
			check("the database", s, want.database)
		}
	}
	s, _ := newStopper(t, "send") // no device at all
	s.fails, s.err = false, nil
	s.h.ha.failAll = true
	s.h.round()
	if said := s.h.logs.String(); !strings.Contains(said, "no approver's device reached") {
		t.Errorf("log %s", said)
	}
}

// A round that runs out of its own time did fail.
func TestARoundOutOfTimeIsAFailure(t *testing.T) {
	h := newHarness(t)
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	h.w.Round(ctx)
	if !errors.Is(ctx.Err(), context.DeadlineExceeded) || !strings.Contains(h.logs.String(), "store unavailable") {
		t.Errorf("%v, log %s", ctx.Err(), h.logs)
	}
}
