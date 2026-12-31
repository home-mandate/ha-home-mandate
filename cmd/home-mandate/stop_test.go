// SPDX-License-Identifier: AGPL-3.0-or-later

package main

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
	const msg = `"level":"WARN","msg":"the platform's adapter ended with an error at the stop","adapter":"hass","error":"lost the wire"`
	for name, tc := range map[string]struct {
		err  error
		want int
	}{
		"an error":            {errors.New("lost the wire"), 1},
		"stopped":             {fmt.Errorf("fake: %w", context.Canceled), 0},
		"none":                {nil, 0},
		"credentials refused": {fake.Refused(), 0},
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
			if log := logs.String(); code != want || strings.Count(log, msg) != tc.want || tc.want == 0 && strings.Contains(log, "ended with an error") {
				t.Errorf("exit code %d, log %s", code, log)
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
