// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"io"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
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
// and the log has neither an error nor a warning. The one start finds a database without a
// key for the checkpoints, the other records what changed among the settings. In a platform
// there is no warning about the user of the process, which depends on the machine.
func TestAStopDuringTheStartIsNoFailure(t *testing.T) {
	first := Config{InPlatform: true, DataDir: newCLI(t).envVars["HM_DATA_DIR"], MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org", DPoP: "off"}
	startOnce(t, first)
	changed, noKey := first, first
	changed.PublicURL, changed.DPoP = "https://hm.example.net", "required"
	noKey.DataDir = newCLI(t).envVars["HM_DATA_DIR"]
	s, err := openTestStore(t.Context(), noKey.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	if err := s.store.Close(); err != nil {
		t.Fatal(err)
	}
	for name, cfg := range map[string]Config{"without a key": noKey, "changed settings": changed} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			const least, most = 50, 5000                            // places a start asks its context at once the database is open
			opened := asksToOpen(t, cfg) - 20                       // the last may still ask while the next step begins
			for asked := 0; asked < opened; asked += opened/5 + 1 { // one step for all of them
				stopAfter(t, cfg, asked)
			}
			places := 0
			for started := false; !started && places < most && !t.Failed(); places++ {
				started = stopAfter(t, cfg, opened+places)
			}
			t.Logf("%d places after %d", places, opened)
			if !t.Failed() && (places < least || places == most) {
				t.Errorf("%d places: the start does not run on the context it gets", places)
			}
		})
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
	log, _, started := strings.Cut(logs.String(), `"msg":"home-mandate started"`)
	if code != ExitOK || strings.Contains(log, `"level":"ERROR"`) || strings.Contains(log, `"level":"WARN"`) {
		t.Errorf("ended after %d questions: exit %d, log %s", asked, code, log)
	}
	return started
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
