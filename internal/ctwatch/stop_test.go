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
	met   bool
}

func (s *stopper) call(ctx context.Context, name string) error {
	if name == s.at && !s.met {
		s.met = true
		s.end()
		if !s.fails {
			return nil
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
// takes back a confirmation nobody answered.
func TestAStopDuringARoundIsNoFailure(t *testing.T) {
	for _, at := range []string{"before", "key", "fetch", "record", "key again", "approvers", "send", "ring", "status", "take back"} {
		for _, fails := range []bool{true, false} {
			h := newHarness(t)
			ackFor(t, h)
			h.clock.advance(5 * time.Minute)
			h.spotter.add(foreign("another", t0, t0.Add(90*24*time.Hour)))
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			s := &stopper{h: h, at: at, fails: fails, end: cancel}
			c := &h.w.cfg
			c.Key, c.Sources, c.Approvers, c.Notifier, c.Bell, c.Audit = s, []Source{s}, s, s, stoppedBell{s}, s
			h.logs.reset()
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
