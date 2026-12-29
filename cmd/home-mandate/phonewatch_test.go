// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// Changes of the phones make the approvers be looked at again, but a burst of changes
// makes one look at first and at most one more per period, never a storm; a change
// after a quiet period is looked at again.
func TestPhoneWatchLooksBoundedly(t *testing.T) {
	var looks atomic.Int32
	w := newPhoneWatch(50*time.Millisecond, func(context.Context) { looks.Add(1) })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	for range 100 {
		w.changed()
	}
	time.Sleep(200 * time.Millisecond)
	if n := looks.Load(); n < 1 || n > 2 {
		t.Errorf("%d looks for a burst", n)
	}
	before := looks.Load()
	w.changed()
	deadline := time.Now().Add(2 * time.Second)
	for looks.Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if looks.Load() != before+1 {
		t.Errorf("a later change: %d looks, want %d", looks.Load(), before+1)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not end with its context")
	}
	w.changed() // does not block once it stopped
}
