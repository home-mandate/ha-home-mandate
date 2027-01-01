// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"
)

// startScript answers whether Home Assistant has started, from a list of answers; the
// last one repeats. hook runs inside the call with its number, from 1.
type startScript struct {
	mu      sync.Mutex
	answers []bool
	err     error
	calls   int
	hook    func(call int)
}

func (s *startScript) running(context.Context) (bool, error) {
	s.mu.Lock()
	s.calls++
	n, err := s.calls, s.err
	ok := s.answers[min(n, len(s.answers))-1]
	hook := s.hook
	s.mu.Unlock()
	if hook != nil {
		hook(n)
	}
	return ok, err
}

func (s *startScript) count() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls
}

// startDir is newDir with script as Running, a log into the returned buffer, a short
// poll, and the first connection confirmed.
func startDir(t *testing.T, src DirectorySource, script *startScript) (*Directory, *recorder, *lockedBuffer) {
	t.Helper()
	logs := &lockedBuffer{}
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Running: script.running, Logger: slog.New(slog.NewTextHandler(logs, nil))})
	d.startPoll = time.Millisecond
	d.Attach(r)
	d.Reconnected(context.Background(), true)
	<-d.refresh
	return d, r, logs
}

func snapshotCount(r *recorder) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return len(r.snapshots)
}

func readCount(src *dirSource) int {
	src.mu.Lock()
	defer src.mu.Unlock()
	return src.calls
}

// Home Assistant answers on the WebSocket API while its integrations still load: the
// first fetch of a connection waits until it has started, so that no device is missing,
// and takes the directory only then. Later fetches of the same connection do not ask.
func TestTheFirstFetchWaitsUntilHomeAssistantHasStarted(t *testing.T) {
	src := dirHouse()
	script := &startScript{answers: []bool{false, false, true}}
	d, r, logs := startDir(t, src, script)
	script.hook = func(int) {
		if n, reads := snapshotCount(r), readCount(src); n != 0 || reads != 0 {
			t.Errorf("%d snapshots and %d reads while Home Assistant starts", n, reads)
		}
	}
	refreshed(t, d)
	if n := script.count(); n != 3 {
		t.Errorf("asked %d times, want 3", n)
	}
	if n := snapshotCount(r); n != 1 {
		t.Fatalf("%d snapshots, want 1", n)
	}
	if got := logs.String(); !strings.Contains(got, "waiting for home assistant to finish starting") ||
		!strings.Contains(got, "home assistant has started") || strings.Count(got, "waiting for") != 1 {
		t.Errorf("log:\n%s", got)
	}
	refreshed(t, d)
	if n := script.count(); n != 3 {
		t.Errorf("asked %d times after a second fetch, want still 3", n)
	}
}

// Started at once: no wait, and nothing about it in the log.
func TestAStartedHomeAssistantIsAskedOnceAndNotLogged(t *testing.T) {
	script := &startScript{answers: []bool{true}}
	d, r, logs := startDir(t, dirHouse(), script)
	refreshed(t, d)
	if n := script.count(); n != 1 || snapshotCount(r) != 1 {
		t.Errorf("asked %d times, %d snapshots; want 1 and 1", n, snapshotCount(r))
	}
	if got := logs.String(); strings.Contains(got, "starting") || strings.Contains(got, "started") {
		t.Errorf("log:\n%s", got)
	}
}

// Home Assistant may have restarted while the connection was lost: every new connection
// asks again.
func TestEveryNewConnectionAsksAgain(t *testing.T) {
	script := &startScript{answers: []bool{true, false, true}}
	d, r, _ := startDir(t, dirHouse(), script)
	refreshed(t, d)
	d.Disconnected()
	d.Reconnected(context.Background(), true)
	refreshed(t, d)
	if n := script.count(); n != 3 {
		t.Errorf("asked %d times, want 3", n)
	}
	if n := snapshotCount(r); n != 2 {
		t.Errorf("%d snapshots, want 2", n)
	}
}

// A connection confirmed while the question is on its way: the answer was for the one
// before, so the new one is asked again.
func TestAConnectionDuringTheQuestionIsAskedAgain(t *testing.T) {
	script := &startScript{answers: []bool{true}}
	d, _, _ := startDir(t, dirHouse(), script)
	script.hook = func(n int) {
		if n == 1 {
			d.Reconnected(context.Background(), true)
		}
	}
	refreshed(t, d)
	if n := script.count(); n != 2 {
		t.Errorf("asked %d times, want 2", n)
	}
}

// A start that does not end: after startWait since the connection the directory is
// taken as it is, with a warning, so the household still gets its devices.
func TestAStartThatDoesNotEndTakesTheDirectoryAfterTheWait(t *testing.T) {
	script := &startScript{answers: []bool{false}}
	d, r, logs := startDir(t, dirHouse(), script)
	var mu sync.Mutex
	clock := d.since
	d.now = func() time.Time { // each look at the clock is a minute later
		mu.Lock()
		defer mu.Unlock()
		clock = clock.Add(time.Minute)
		return clock
	}
	refreshed(t, d)
	if n := snapshotCount(r); n != 1 {
		t.Fatalf("%d snapshots, want 1", n)
	}
	if n, want := script.count(), int(startWait/time.Minute); n != want {
		t.Errorf("asked %d times, want %d", n, want)
	}
	if got := logs.String(); !strings.Contains(got, "level=WARN") || !strings.Contains(got, "taking its directory as it is") ||
		!strings.Contains(got, "waited=5m0s") {
		t.Errorf("log:\n%s", got)
	}
}

// A question that fails fails the fetch: nothing is read or sent, and Run tries again.
func TestAFailedQuestionFailsTheFetch(t *testing.T) {
	src := dirHouse()
	script := &startScript{answers: []bool{true}, err: errDown}
	d, r, _ := startDir(t, src, script)
	if err := d.Refresh(context.Background()); !errors.Is(err, errDown) {
		t.Fatalf("Refresh = %v, want %v", err, errDown)
	}
	if n, reads := snapshotCount(r), readCount(src); n != 0 || reads != 0 {
		t.Errorf("%d snapshots and %d reads after a failed question", n, reads)
	}
	script.mu.Lock()
	script.err = nil
	script.mu.Unlock()
	refreshed(t, d)
	if n := snapshotCount(r); n != 1 {
		t.Errorf("%d snapshots, want 1", n)
	}
}

// The wait ends with the context.
func TestTheWaitEndsWithTheContext(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	script := &startScript{answers: []bool{false}}
	d, r, _ := startDir(t, dirHouse(), script)
	script.hook = func(n int) {
		if n == 2 {
			cancel()
		}
	}
	if err := d.Refresh(ctx); !errors.Is(err, context.Canceled) {
		t.Errorf("Refresh = %v, want %v", err, context.Canceled)
	}
	if n := snapshotCount(r); n != 0 {
		t.Errorf("%d snapshots", n)
	}
}

// Before the first connection is confirmed nothing is taken, not even after startWait:
// the fetch fails, and Run tries again.
func TestNoFetchBeforeTheFirstConnection(t *testing.T) {
	src := dirHouse()
	script := &startScript{answers: []bool{true}}
	r := &recorder{}
	d := NewDirectory(DirectoryConfig{Source: src, Running: script.running})
	d.Attach(r)
	if err := d.Refresh(context.Background()); !errors.Is(err, errNoConnection) {
		t.Fatalf("Refresh = %v, want %v", err, errNoConnection)
	}
	if n, reads := snapshotCount(r), readCount(src); n != 0 || reads != 0 || script.count() != 0 {
		t.Errorf("%d snapshots, %d reads, %d questions before the first connection", n, reads, script.count())
	}
}

// One question has a deadline of its own, so a silent Home Assistant fails the fetch.
func TestAQuestionHasItsOwnDeadline(t *testing.T) {
	var left time.Duration
	script := &startScript{answers: []bool{true}}
	d, _, _ := startDir(t, dirHouse(), script)
	d.running = func(ctx context.Context) (bool, error) {
		deadline, ok := ctx.Deadline()
		if !ok {
			t.Error("no deadline")
		}
		left = time.Until(deadline)
		return true, nil
	}
	refreshed(t, d)
	if left <= 0 || left > startAskTimeout {
		t.Errorf("deadline in %v, want within %v", left, startAskTimeout)
	}
}

// Without Running, Home Assistant counts as started.
func TestWithoutRunningNothingWaits(t *testing.T) {
	d, r := newDir(t, dirHouse())
	refreshed(t, d)
	if n := snapshotCount(r); n != 1 {
		t.Errorf("%d snapshots, want 1", n)
	}
}

func TestHAConfigStarting(t *testing.T) {
	for state, want := range map[string][2]bool{ // Starting, KnownState
		"NOT_RUNNING": {true, true}, "STARTING": {true, true},
		"RUNNING": {false, true}, "STOPPING": {false, true}, "FINAL_WRITE": {false, true}, "STOPPED": {false, true},
		"": {false, false}, "starting": {false, false}, "LOADING": {false, false},
	} {
		c := HAConfig{State: state}
		if got := [2]bool{c.Starting(), c.KnownState()}; got != want {
			t.Errorf("%q: Starting, KnownState = %v, want %v", state, got, want)
		}
	}
}
