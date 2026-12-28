// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"time"
)

// phoneLookEvery bounds how often a change of Home Assistant's phones makes the gateway
// look at the approvers' devices again (approval.Approvers.List): that binds the devices
// at their first resolution and warns of those that turned bad, without waiting for the
// next request.
const phoneLookEvery = 2 * time.Second

// phoneLookTimeout bounds one look.
const phoneLookTimeout = 30 * time.Second

// phoneWatch runs look after the phones changed (changed), at most once per period:
// changes meanwhile make one more look after it, never a storm.
type phoneWatch struct {
	kick  chan struct{}
	every time.Duration
	look  func(ctx context.Context)
}

func newPhoneWatch(every time.Duration, look func(ctx context.Context)) *phoneWatch {
	return &phoneWatch{kick: make(chan struct{}, 1), every: every, look: look}
}

// changed tells that the phones may have changed; it never blocks (it runs on the
// client's read loop).
func (w *phoneWatch) changed() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// run looks after each change until ctx ends.
func (w *phoneWatch) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
		}
		w.look(ctx)
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.every):
		}
	}
}
