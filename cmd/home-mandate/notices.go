// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"sync"
)

// noticeSender tries the notices about requests a restart ended (gateway.announceRecovered)
// until none is owed: on every connection once the open requests asked again (connected),
// and after a change of the phones (try). One attempt runs at a time; what asks for one
// meanwhile makes one more after it. An attempt ends with its connection.
type noticeSender struct {
	kick     chan struct{}
	announce func(ctx context.Context)

	mu   sync.Mutex
	conn context.Context // the connection the notices may go out on; nil before the first
}

func newNoticeSender(announce func(ctx context.Context)) *noticeSender {
	return &noticeSender{kick: make(chan struct{}, 1), announce: announce}
}

// connected lets the notices go out on the connection of conn from now on, and tries them.
func (s *noticeSender) connected(conn context.Context) {
	s.mu.Lock()
	if conn.Err() == nil { // else a later one may be there already
		s.conn = conn
	}
	s.mu.Unlock()
	s.try()
}

// try asks for an attempt; it never blocks. Without a connection the next one makes it.
func (s *noticeSender) try() {
	select {
	case s.kick <- struct{}{}:
	default:
	}
}

// run makes the attempts until ctx ends, which ends the one under way too.
func (s *noticeSender) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-s.kick:
		}
		s.mu.Lock()
		conn := s.conn
		s.mu.Unlock()
		if conn != nil && conn.Err() == nil && ctx.Err() == nil {
			s.attempt(ctx, conn)
		}
	}
}

func (s *noticeSender) attempt(ctx, conn context.Context) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(conn, cancel)()
	s.announce(ctx)
}

// announceRecovered replaces, on the approvers' devices, the notifications of requests
// the restart ended, as far as that is owed (approval.Journal.Announce).
func (g *gateway) announceRecovered(ctx context.Context) {
	n, err := g.state.journal.Announce(ctx, g.notifier, g.state.approvers)
	if n > 0 {
		g.logger.Info("approvers told about requests the restart ended", "requests", n)
	}
	if err != nil && ctx.Err() == nil {
		g.logger.Error("approvers not told about requests the restart ended", "error", err)
	}
}
