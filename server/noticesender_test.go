// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"testing"
	"testing/synctest"
)

// attempts records the attempts of a noticeSender, each of which lasts until next is told
// or its context ends.
type attempts struct {
	running, most, begun, calledOff int
	next                            chan struct{}
}

func (a *attempts) announce(ctx context.Context) {
	a.running++
	a.begun++
	a.most = max(a.most, a.running)
	select {
	case <-a.next:
	case <-ctx.Done():
		a.calledOff++
	}
	a.running--
}

// want compares once everything has come to rest.
func (a *attempts) want(t *testing.T, what string, begun, running, calledOff int) {
	t.Helper()
	synctest.Wait()
	if a.begun != begun || a.running != running || a.calledOff != calledOff || a.most > 1 {
		t.Errorf("%s: %+v; want %d begun, %d running, %d called off, never two at once", what, *a, begun, running, calledOff)
	}
}

// Attempts are made only on a connection, one at a time; triggers during one make exactly
// one more, and the end of the connection or of the gateway ends the one under way.
func TestNoticesAreTriedOneAttemptAtATime(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		a := &attempts{next: make(chan struct{})}
		s := newNoticeSender(a.announce)
		ctx, stop := context.WithCancel(t.Context())
		done := make(chan struct{})
		go func() { defer close(done); s.run(ctx) }()

		s.try()
		a.want(t, "before the first connection", 0, 0, 0)
		first, goes := context.WithCancel(t.Context())
		s.connected(first)
		a.want(t, "connected", 1, 1, 0)
		for range 5 {
			s.try()
		}
		a.want(t, "asked for during an attempt", 1, 1, 0)
		a.next <- struct{}{}
		a.want(t, "after it", 2, 1, 0)
		a.next <- struct{}{}
		a.want(t, "nothing more", 2, 0, 0)

		s.try()
		a.want(t, "a change of the phones", 3, 1, 0)
		goes()
		a.want(t, "the connection is gone", 3, 0, 1)
		s.try()
		a.want(t, "without a connection", 3, 0, 1)
		second, end := context.WithCancel(t.Context())
		defer end()
		s.connected(second)
		a.want(t, "connected again", 4, 1, 1)
		a.next <- struct{}{}
		s.connected(first) // told late: the second is still the one
		a.want(t, "an earlier connection told late", 5, 1, 1)

		s.try()
		stop()
		<-done
		a.want(t, "stopped", 5, 0, 2)
		s.try()
		s.connected(second)
		a.want(t, "after the stop", 5, 0, 2)
	})
}
