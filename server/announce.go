// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import "sync"

// announcer runs tell in the background after something changed, at most one at a time:
// changes meanwhile make one more run after it, which tells the newest state. So however
// often the adapter reports, one goroutine reads the database for it.
type announcer struct {
	background *sync.WaitGroup // knows the goroutine while there is one
	tell       func()

	mu      sync.Mutex
	running bool
	again   bool
}

// changed tells that something changed; it never blocks.
func (a *announcer) changed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.running {
		a.again = true
		return
	}
	a.running = true
	a.background.Go(a.run)
}

func (a *announcer) run() {
	for more := true; more; more = a.next() {
		a.tell()
	}
}

// next reports whether something changed since the run before, else the goroutine ends.
func (a *announcer) next() bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.running, a.again = a.again, false
	return a.running
}
