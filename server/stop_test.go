// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// stopBound is what the stop may take in the worst case: the executions under way settle,
// the notifications of ended requests go, and one budget for everything after.
const stopBound = shutdownTimeout + clearDrain + shutdownTimeout

// stopSlack is for a busy machine; the bounds of the steps one after the other would be far
// beyond it.
const stopSlack = 2 * time.Second

// Nothing of an adapter that hangs everywhere adds up: a confirmed command, a removal, its
// Run and a client that never ends its request together stay within the bound of the stop,
// and what became of the command is recorded.
func TestTheStopHasOneBudget(t *testing.T) {
	t.Parallel()
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	begun := make(chan struct{})
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.adapter.Stuck = release
		f.adapter.Offers.Notifier = clearHangs{f.notifier, release}
		f.executor.After = func(_ context.Context, c platform.Command) {
			if c.Target.ID == "lock.back" {
				close(begun)
				<-release
			}
		}
	})
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	f.press(f.question(1)) // its notification is never removed
	waitUntil(t, func() bool { return len(f.sent()) == 1 })
	f.asks("lock.back", "unlock")
	f.press(f.question(2)) // never answered
	select {
	case <-begun:
	case <-time.After(testwait.Long):
		t.Fatal("not executed")
	}
	slow, err := net.Dial("tcp", f.gateway.listener.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer slow.Close()
	if _, err := io.WriteString(slow, "POST /mcp HTTP/1.1\r\nHost: hm\r\nContent-Length: 10\r\n\r\n"); err != nil {
		t.Fatal(err)
	}
	time.Sleep(testwait.Never) // the server has begun with it

	start := time.Now()
	recorded := make(chan string, 1)
	go func() {
		for time.Since(start) < testwait.Long {
			if strings.Contains(f.audit(), `"error":"outcome_unknown"`) {
				recorded <- fmt.Sprint(time.Since(start).Round(100 * time.Millisecond))
				return
			}
			time.Sleep(20 * time.Millisecond)
		}
		recorded <- "never"
	}()
	f.stop()
	code := f.ended()
	took := time.Since(start)
	t.Logf("stopped after %v, recorded after %s", took.Round(100*time.Millisecond), <-recorded)
	if code != exitOK || took > stopBound+stopSlack {
		t.Errorf("exit code %d after %v, want at most %v", code, took, stopBound)
	}
	f.quietStore()
}

// The wait for an adapter that hangs is taken from what everything after it may take.
func TestTheWaitForTheAdapterCountsForTheRestOfTheStop(t *testing.T) {
	stuck := make(chan struct{})
	defer close(stuck)
	a := wholeAdapter()
	a.Stuck = stuck
	g, err := bareGateway(t, config.Config{}, a)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	deadline, err := g.runAdapter(ctx)
	if left := time.Until(deadline); err != nil || left > shutdownTimeout-adapterStop {
		t.Errorf("%v left, want at most %v; %v", left, shutdownTimeout-adapterStop, err)
	}
}

// An error Run returns during the stop is in the log, unless it only says that it was
// stopped.
func TestTheStopLogsWhyTheAdapterFailed(t *testing.T) {
	const msg = `"level":"WARN","msg":"the platform's adapter ended with an error at the stop","adapter":"hass","error":"lost the wire`
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"an error":            {errors.New("lost the wire"), 1},
		"stopped":             {fmt.Errorf("fake: %w", context.Canceled), 0},
		"none":                {nil, 0},
		"credentials refused": {fake.Refused(), 0},
		"hostile text":        {errHostile, 1},
	} {
		t.Run(name, func(t *testing.T) {
			s := &endsWith{err: tc.err}
			logs := &lockedBuffer{}
			g, err := bareGatewayLogging(t, config.Config{}, s.of(wholeAdapter()), jsonLogger(logs))
			if err != nil {
				t.Fatal(err)
			}
			ctx, cancel := context.WithCancel(t.Context())
			cancel()
			code, want := g.run(ctx), exitOK
			if name == "credentials refused" {
				want = exitFailure
			}
			if log := logs.String(); code != want || strings.Count(log, msg) != tc.want || !fitForTheLog(log) || tc.want == 0 && strings.Contains(log, "ended with an error") {
				t.Errorf("exit code %d, log %s", code, log)
			}
		})
	}
}

// errHostile is an error of an adapter with a bidi override, a line break and more text
// than the log takes.
var errHostile = errors.New("lost the wire\u202e\n" + strings.Repeat("x", 5000))

// fitForTheLog reports whether nothing of errHostile but its harmless beginning is in log.
func fitForTheLog(log string) bool {
	return !strings.Contains(log, "\u202e") && !strings.Contains(log, `\u202e`) && !strings.Contains(log, strings.Repeat("x", maxFailureShown))
}

// What could not be settled until the end of the stop is in the log, once: the last look
// tells it if the first one did not, or there was none because the adapter ended itself.
func TestTheStopTellsOnceOfWhatIsNotSettled(t *testing.T) {
	for name, end := range map[string]func(*fakePlatform){
		"stopped":          func(f *fakePlatform) { f.stop() },
		"the adapter ends": func(f *fakePlatform) { f.adapter.End(errors.New("lost the wire")) },
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release, begun := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(release) })
			f := newFakePlatform(t, func(f *fakePlatform) {
				f.executor.After = func(context.Context, platform.Command) { close(begun); <-release }
			})
			f.admit()
			f.connects()
			f.asks("lock.front", "unlock")
			f.press(f.question(1))
			select {
			case <-begun:
			case <-time.After(testwait.Long):
				t.Fatal("not executed")
			}
			// Nothing can be written meanwhile, so the end of the command is not recorded.
			held, err := f.state.store.DB().Begin()
			if err != nil {
				t.Fatal(err)
			}
			if _, err := held.Exec(`UPDATE audit_log SET entry = entry WHERE seq = -1`); err != nil {
				t.Fatal(err)
			}
			const msg = "approval requests still being settled at the stop"
			ended := make(chan struct{})
			go func() {
				defer close(ended)
				defer func() { _ = held.Rollback() }()
				start := time.Now()
				for time.Since(start) < shutdownTimeout+clearDrain+shutdownTimeout+stopSlack {
					if name == "the adapter ends" && strings.Contains(f.logs.String(), msg) {
						return
					}
					time.Sleep(20 * time.Millisecond)
				}
			}()
			end(f)
			<-ended
			f.ended()
			if n := strings.Count(f.logs.String(), msg); n != 1 {
				t.Errorf("told %d times, log %s", n, f.logs)
			}
		})
	}
}

// endsWith is an adapter whose Run ends with err once it is stopped.
type endsWith struct {
	platform.Adapter
	err error
}

func (e *endsWith) of(a platform.Adapter) *endsWith { e.Adapter = a; return e }

func (e *endsWith) Run(ctx context.Context, _ platform.Host) error {
	<-ctx.Done()
	return e.err
}
