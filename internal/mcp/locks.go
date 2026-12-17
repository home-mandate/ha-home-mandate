// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"errors"
	"sync"
)

// lockMap holds one lock per exact name: the idempotency key of an agent (dedup.go,
// directkey.go), or a device whose turn one command holds at a time (recheck.go). A lock
// exists only while someone holds or waits for it, so the map is bounded by the requests
// under way, whatever names agents choose; two names never share a lock. A wait ends with
// its context. The zero value is ready to use.
//
// The lock is not fair, and not FIFO: when it is let go, a newcomer whose lock finds it
// free (the non-blocking send) may take it before a waiter that has waited longer, and
// waiters are woken in no promised order. That is acceptable because no wait is
// unbounded and no order is promised: the device's turn is waited for at most
// CallTimeout and while the agent's request lasts (deviceTurn), one waiting command per
// agent and device (errAlreadyWaiting), so a waiter that keeps losing gets device_busy
// within that bound and may try again; a key's lock is the agent's own, waited for while
// its request lasts, and whichever call with the key gets it first decides for all of
// them. Each command checks the device again once it has its turn (recheck), so the order
// of commands on a device changes what is checked against, never what is sent unchecked.
type lockMap struct {
	mu    sync.Mutex
	locks map[string]*namedLock
}

// namedLock is the lock of one name.
type namedLock struct {
	held chan struct{} // capacity 1: full while held
	// users hold or wait for the lock; it is dropped when none is left. waiting are the
	// waiters that gave a name (lock), at most one wait each. Both guarded by lockMap.mu.
	users   int
	waiting map[string]bool
}

// errAlreadyWaiting is the answer of lock to a waiter that already waits for the name.
var errAlreadyWaiting = errors.New("mcp: already waiting for this lock")

// lock takes the lock of name and returns what lets it go; calling that more than once
// does nothing. A free lock is taken also if ctx has ended: what got it records its own
// outcome. Otherwise it waits while ctx lasts and returns ctx's error when it ends. A
// waiter (not empty) waits once per name at a time: a second wait of the same waiter is
// refused at once with errAlreadyWaiting.
func (m *lockMap) lock(ctx context.Context, name, waiter string) (func(), error) {
	m.mu.Lock()
	if m.locks == nil {
		m.locks = map[string]*namedLock{}
	}
	l := m.locks[name]
	if l == nil {
		l = &namedLock{held: make(chan struct{}, 1), waiting: map[string]bool{}}
		m.locks[name] = l
	}
	select {
	case l.held <- struct{}{}:
		l.users++
		m.mu.Unlock()
		return m.unlocker(name, l), nil
	default:
	}
	if waiter != "" && l.waiting[waiter] {
		m.mu.Unlock()
		return nil, errAlreadyWaiting
	}
	l.users++
	if waiter != "" {
		l.waiting[waiter] = true
	}
	m.mu.Unlock()
	var err error
	select {
	case l.held <- struct{}{}:
	case <-ctx.Done():
		err = ctx.Err()
	}
	m.mu.Lock()
	delete(l.waiting, waiter)
	m.mu.Unlock()
	if err != nil {
		m.leave(name, l)
		return nil, err
	}
	return m.unlocker(name, l), nil
}

// unlocker lets l go once.
func (m *lockMap) unlocker(name string, l *namedLock) func() {
	return sync.OnceFunc(func() {
		<-l.held
		m.leave(name, l)
	})
}

// leave ends one user of l, and drops l with the last.
func (m *lockMap) leave(name string, l *namedLock) {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l.users--; l.users == 0 {
		delete(m.locks, name)
	}
}

// size is the number of names held or waited for.
func (m *lockMap) size() int {
	m.mu.Lock()
	defer m.mu.Unlock()
	return len(m.locks)
}

// users is the number of holders and waiters of name.
func (m *lockMap) users(name string) int {
	m.mu.Lock()
	defer m.mu.Unlock()
	if l := m.locks[name]; l != nil {
		return l.users
	}
	return 0
}
