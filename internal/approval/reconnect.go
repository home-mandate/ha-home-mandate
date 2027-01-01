// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// maxMissedRemovals bounds the removals kept for the next connection; past it the oldest
// go, and their notifications stay on the device with buttons that do nothing.
const maxMissedRemovals = 256

// removal is a notification to remove from a device; tries counts the refusals because
// the channel did not reach its device (platform.ErrUnreachableChannel, checked).
type removal struct {
	channel platform.Channel
	tag     string
	tries   int
}

// Home Assistant takes connections before its integrations are up: for a while after a
// restart notify.mobile_app_… does not exist yet (not_found). What fails after a reconnect
// is tried again on the same connection, for about five minutes.
const (
	reconnectRetry    = 5 * time.Second
	reconnectRetryMax = time.Minute
	reconnectAttempts = 8
)

// missedAsk is a person's devices that did not get a request again after a reconnect.
type missedAsk struct {
	p       *pending
	person  Approver
	devices []platform.Channel
}

// Reconnected runs after the connection to Home Assistant came back (issue #34). Answers
// tapped during the gap never arrived: each request that is still open replaces its
// notifications under the same tag, with the same buttons and a note, so that the person
// can answer again, once per request. since is when the connection could carry answers
// again: a request made from then on missed nothing and does not ask again, which would
// also use up its one time before a real gap. A request that reached no device yet, as its
// first notification is still being sent, keeps its one time as well. Without answers, which
// the connection then does not report, none asks: its answer would be lost like the first.
// Removals that failed during the gap follow.
//
// ctx is the connection's and ends before Disconnected is called for it: once it has
// ended, Reconnected does nothing, as the next connection may be there already.
func (s *Service) Reconnected(ctx context.Context, since time.Time, answers bool) {
	s.mu.Lock()
	if ctx.Err() != nil {
		s.mu.Unlock()
		return
	}
	s.deaf = !answers
	if s.deaf && len(s.pending) > 0 && !s.stopped {
		s.cfg.Logger.Warn("open approval requests do not ask again: this connection reports no answers from the devices")
	}
	if !s.stopped && answers {
		for _, p := range s.pending {
			// Once per request: an unsteady connection must not wear the approvers down
			// (SPEC-v0 section 11.1 item 7). Without an answer the request is denied.
			if p.done || p.reasked || !p.created.Before(since) {
				continue
			}
			for _, r := range p.recipients {
				if devices := p.devicesOf(r.UserID); len(devices) > 0 {
					p.reasked = true
					s.unasked = append(s.unasked, missedAsk{p, r.Approver, devices})
				}
			}
		}
	}
	s.retryRun++
	run := s.retryRun
	s.mu.Unlock()
	if s.catchUp(ctx) {
		s.retryLater(run, 0)
	}
}

// Disconnected runs when the connection is lost. Retries of it go on, but ask nobody: until
// Reconnected, nothing says that an answer would arrive on the next one.
func (s *Service) Disconnected() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.deaf = true
}

// retryLater runs catchUp again after a wait, until nothing is left, the attempts are used
// up or another reconnect took over. Removals left then wait for the next connection. Not
// waited for on shutdown, like a resend.
func (s *Service) retryLater(run uint64, attempt int) {
	wait := min(s.cfg.ReconnectRetry<<attempt, reconnectRetryMax)
	time.AfterFunc(wait, func() {
		s.mu.Lock()
		current := run == s.retryRun && !s.stopped
		s.mu.Unlock()
		if current && s.catchUp(context.Background()) && attempt+1 < reconnectAttempts {
			s.retryLater(run, attempt+1)
		}
	})
}

// catchUp carries out the missed removals and asks and reports whether any failed again.
// Asks wait while no connection reports answers (deaf). It waits for another one under way
// until wait ends, the context of the connection: what is left is then for the next one, and
// a platform that reconnects without end does not leave one waiting for each connection.
func (s *Service) catchUp(wait context.Context) bool {
	select {
	case s.catching <- struct{}{}:
		defer func() { <-s.catching }()
	case <-wait.Done():
		s.cfg.Logger.Debug("a connection ended before its turn to ask open approval requests again; left to the next one")
		return false
	}
	ctx, cancel := context.WithTimeout(context.Background(), deliverTimeout)
	defer cancel()
	s.mu.Lock()
	missed, unasked := s.missed, s.unasked
	s.missed, s.unasked = nil, nil
	s.mu.Unlock()
	for _, m := range missed {
		s.remove(ctx, m)
	}
	for _, a := range unasked {
		s.askAgain(ctx, a)
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.missed) > 0 || len(s.unasked) > 0 && !s.deaf
}

// askAgain sends the person's notification of a request again, with the note, to the
// devices that had it; those it fails for wait for the next try, all of them if the
// connection was lost meanwhile.
func (s *Service) askAgain(ctx context.Context, a missedAsk) {
	s.mu.Lock()
	n, ok := a.p.notices[a.person.UserID]
	if ok && s.deaf {
		s.unasked = append(s.unasked, a)
		ok = false
	}
	s.mu.Unlock()
	if !ok {
		return
	}
	failed := s.send(ctx, a.p, a.person.UserID, a.devices, withNote(n, i18n.T(s.language(a.person), i18n.ApprovalReconnected, nil)))
	if len(failed) == 0 || s.ended(a.p) {
		return
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.unasked = append(s.unasked, missedAsk{a.p, a.person, failed})
}

// withNote is m with note as its first line; the choices are shared, not changed.
func withNote(m platform.Message, note string) platform.Message {
	m.Body = note + "\n" + m.Body
	return m
}

// remove removes a notification; if that fails it waits for the next connection. One
// the adapter refuses because the channel does not reach its device is tried
// reconnectAttempts times in all and then given up, with one log line: that device may
// never be reachable again. A refusal because the channel could not be checked
// (platform.ErrUncheckedChannel, e.g. without a connection) is no such try.
func (s *Service) remove(ctx context.Context, r removal) {
	err := s.cfg.Clearer.Clear(ctx, r.channel, r.tag)
	switch {
	case err == nil:
		return
	case errors.Is(err, platform.ErrUncheckedChannel):
		// The adapter logged why; tried again.
	case errors.Is(err, platform.ErrUnreachableChannel):
		r.tries++
		if r.tries >= reconnectAttempts {
			s.cfg.Logger.Warn("notification of an ended approval request not removed: the device is not reachable, given up",
				"notify_service", r.channel.Address, "error", err)
			return
		}
	default:
		s.cfg.Logger.Warn("notification of an ended approval request not removed", "notify_service", r.channel.Address, "error", err)
	}
	s.missedRemoval(r)
}

// missedRemoval keeps a removal for the next connection.
func (s *Service) missedRemoval(r removal) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.missed) == maxMissedRemovals {
		s.missed = append([]removal(nil), s.missed[1:]...)
	}
	s.missed = append(s.missed, r)
}
