// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"io"
	"math"
	"net"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// endsAfter is a context that ends by itself once it was asked left times whether it has:
// the same place of the start on every machine, whatever the machine's speed.
type endsAfter struct {
	mu   sync.Mutex
	left int
	done chan struct{}
	err  error
}

func newEndsAfter(asked int) *endsAfter { return &endsAfter{left: asked, done: make(chan struct{})} }

func (c *endsAfter) ask() {
	if c.left--; c.left < 0 {
		c.end()
	}
}

func (c *endsAfter) end() {
	if c.err == nil {
		c.err = context.Canceled
		close(c.done)
	}
}

// Write ends c once the gateway logs that it started: the start is over.
func (c *endsAfter) Write(line []byte) (int, error) {
	if strings.Contains(string(line), "home-mandate started") {
		c.mu.Lock()
		defer c.mu.Unlock()
		c.end()
	}
	return len(line), nil
}

func (c *endsAfter) Done() <-chan struct{} {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ask()
	return c.done
}

func (c *endsAfter) Err() error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.ask()
	return c.err
}

func (*endsAfter) Deadline() (time.Time, bool) { return time.Time{}, false }
func (*endsAfter) Value(any) any               { return nil }

// A stop during the start is no failure, whichever step it meets: the exit code is ExitOK
// and the log has neither an error nor a warning, also of what
// began beside the servers when the start was over. The one start finds a database without a
// key for the checkpoints, the other records what changed among the settings. In a platform
// there is no warning about the user of the process, which depends on the machine.
func TestAStopDuringTheStartIsNoFailure(t *testing.T) {
	first := Config{InPlatform: true, DataDir: newCLI(t).envVars["HM_DATA_DIR"], MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org", DPoP: "off"}
	startOnce(t, first)
	changed, noKey := first, first
	changed.PublicURL, changed.DPoP = "https://hm.example.net", "required"
	noKey.DataDir = newCLI(t).envVars["HM_DATA_DIR"]
	anchored(t, noKey.DataDir)
	anchored(t, changed.DataDir)
	for name, cfg := range map[string]Config{"without a key": noKey, "changed settings": changed} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const least, most = 50, 5000                            // places a start asks its context at once the database is open
			const over = 10                                         // starts in a row that get through at the end
			opened := asksToOpen(t, cfg) - 20                       // the last may still ask while the next step begins
			for asked := 0; asked < opened; asked += opened/5 + 1 { // one step for all of them
				stopAfter(t, cfg, asked)
			}
			// How often opening the database asks differs, so one start may get through early.
			// The places are over once enough starts in a row get through.
			stopped, through, places := 0, 0, 0
			for ; through < over && places < most && !t.Failed(); places++ {
				if stopAfter(t, cfg, opened+places) {
					through++
				} else {
					stopped, through = stopped+1, 0
				}
			}
			t.Logf("stopped at %d of %d places after %d", stopped, places, opened)
			if !t.Failed() && (stopped < least || places == most) {
				t.Errorf("stopped at %d of %d places: the start does not run on the context it gets", stopped, places)
			}
		})
	}
}

// anchored makes the database in dir one whose position was sent to the approvers just now.
// Otherwise the gateway tries that at once, and without approvers says so, rightly, if it
// comes that far before the stop.
func anchored(t *testing.T, dir string) {
	t.Helper()
	s, err := openTestStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.SetSetting(t.Context(), settingAnchored, time.Now().UTC().Format(time.RFC3339)); err != nil {
		t.Error(err)
	}
	if err := s.store.Close(); err != nil {
		t.Error(err)
	}
}

// asksToOpen tells how often opening the database of cfg asks its context.
func asksToOpen(t *testing.T, cfg Config) int {
	t.Helper()
	const enough = 1 << 20
	ctx := newEndsAfter(enough)
	s, err := openTestStore(ctx, cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	ctx.mu.Lock()
	defer ctx.mu.Unlock()
	return enough - ctx.left
}

// stopAfter starts the gateway on a copy of the data directory of cfg, with a context that
// ends once it was asked that often, and tells whether the start was over before.
func stopAfter(t *testing.T, cfg Config, asked int) (started bool) {
	t.Helper()
	dir, err := os.MkdirTemp(t.TempDir(), "data")
	if err != nil {
		t.Fatal(err)
	}
	defer os.RemoveAll(dir)
	files, err := filepath.Glob(filepath.Join(cfg.DataDir, "*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, name := range files {
		data, err := os.ReadFile(name)
		if err == nil {
			err = os.WriteFile(filepath.Join(dir, filepath.Base(name)), data, 0o600)
		}
		if err != nil {
			t.Fatal(err)
		}
	}
	cfg.DataDir = dir
	ctx, logs := newEndsAfter(asked), &lockedBuffer{}
	code := New(cfg, wholeAdapter(), Program{}, io.MultiWriter(logs, ctx)).Run(ctx)
	log := logs.String()
	if code != ExitOK || len(complaints(log)) > 0 {
		t.Errorf("ended after %d questions: exit %d, log %s", asked, code, log)
	}
	return strings.Contains(log, `"msg":"home-mandate started"`)
}

// startOnce starts the gateway of cfg and stops it once it runs.
func startOnce(t *testing.T, cfg Config) {
	t.Helper()
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- New(cfg, wholeAdapter(), Program{}, logs).Run(ctx) }()
	waitUntil(t, func() bool { return strings.Contains(logs.String(), "home-mandate started") })
	cancel()
	if code := <-done; code != ExitOK {
		t.Fatalf("exit %d: %s", code, logs)
	}
}

// endsOn ends a context once the gateway logs text, before it does anything else.
type endsOn struct {
	text string
	end  context.CancelFunc
}

func (e endsOn) Write(line []byte) (int, error) {
	if strings.Contains(string(line), e.text) {
		e.end()
	}
	return len(line), nil
}

// A stop once the addresses are taken, but before anything serves on them, frees them: the
// caller may start another gateway on them.
func TestAStopDuringTheStartFreesTheAddresses(t *testing.T) {
	cfg := Config{InPlatform: true, DataDir: dataDirFor(t), MCPAddr: "127.0.0.1:0", UIAddr: "127.0.0.1:0"}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	logs := &lockedBuffer{}
	code := New(cfg, wholeAdapter(), Program{}, io.MultiWriter(logs, endsOn{"UI listening for Ingress", cancel})).Run(ctx)
	log := logs.String()
	if code != ExitOK || strings.Contains(log, "home-mandate started") {
		t.Fatalf("exit %d, log %s", code, log)
	}
	isFree(t, uiListens, log)
	isFree(t, mcpListens, log)
}

// So does a start that fails because the UI's address is taken.
func TestAFailedStartFreesTheAddressOfTheAgents(t *testing.T) {
	taken, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer taken.Close()
	ctx, logs := newEndsAfter(math.MaxInt), &lockedBuffer{} // ends if it does start
	cfg := Config{InPlatform: true, DataDir: dataDirFor(t), MCPAddr: "127.0.0.1:0", UIAddr: taken.Addr().String()}
	if code := New(cfg, wholeAdapter(), Program{}, io.MultiWriter(logs, ctx)).Run(ctx); code != ExitFailure {
		t.Fatalf("exit %d, log %s", code, logs)
	}
	isFree(t, mcpListens, logs.String())
}

// isFree checks that the address log names, found by listens, can be listened on again.
func isFree(t *testing.T, listens *regexp.Regexp, log string) {
	t.Helper()
	found := listens.FindStringSubmatch(log)
	if found == nil {
		t.Fatalf("no %s in the log %s", listens, log)
	}
	l, err := net.Listen("tcp", found[1])
	if err != nil {
		t.Errorf("still taken: %v", err)
		return
	}
	_ = l.Close()
}

// Neither leaves a goroutine: its bubble would not end.
func TestAStartThatEndsEarlyLeavesNothingRunning(t *testing.T) {
	cfg := Config{InPlatform: true, MCPAddr: "127.0.0.1:0", UIAddr: "127.0.0.1:0"}
	t.Run("stopped", func(t *testing.T) {
		synctest.Test(t, func(t *testing.T) {
			cfg.DataDir = dataDirFor(t)
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			if code := New(cfg, wholeAdapter(), Program{}, endsOn{"UI listening for Ingress", cancel}).Run(ctx); code != ExitOK {
				t.Errorf("exit %d", code)
			}
		})
	})
	t.Run("failed", func(t *testing.T) {
		taken, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatal(err)
		}
		defer taken.Close()
		synctest.Test(t, func(t *testing.T) {
			cfg.DataDir, cfg.UIAddr = dataDirFor(t), taken.Addr().String()
			if code := New(cfg, wholeAdapter(), Program{}, io.Discard).Run(t.Context()); code != ExitFailure {
				t.Errorf("exit %d", code)
			}
		})
	})
}
