// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// lockedBuffer is a buffer the server may write while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

// bareEnv has no configuration at all.
func bareEnv() (Env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return Env{
		Getenv:   func(string) string { return "" },
		ReadFile: os.ReadFile,
		Stat:     os.Stat,
		Unsetenv: func(string) error { return nil },
		Stdin:    strings.NewReader(""),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, &stdout, &stderr
}

func TestRunVersion(t *testing.T) {
	e, stdout, stderr := bareEnv()
	c := commandLine(e)
	c.Program.Version = "1.2.3-test"
	code := c.Run(context.Background(), []string{"--version"})

	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d (stderr: %q)", code, ExitOK, stderr.String())
	}
	if got, want := stdout.String(), "home-mandate 1.2.3-test\n"; got != want {
		t.Errorf("stdout = %q, want %q", got, want)
	}
	if stderr.Len() != 0 {
		t.Errorf("stderr = %q, want empty", stderr.String())
	}
}

func TestRunHelpExitsCleanly(t *testing.T) {
	e, _, stderr := bareEnv()
	code := run(context.Background(), []string{"-h"}, e)

	if code != ExitOK {
		t.Fatalf("exit code = %d, want %d", code, ExitOK)
	}
	if !strings.Contains(stderr.String(), "-version") || !strings.Contains(stderr.String(), "mandate import") {
		t.Errorf("usage is incomplete: %q", stderr.String())
	}
}

func TestRunRejectsInvalidArguments(t *testing.T) {
	tests := []struct {
		name string
		args []string
	}{
		{"unknown flag", []string{"--unlock-everything"}},
		{"unknown command", []string{"frobnicate"}},
		{"flag value for boolean", []string{"--version=maybe"}},
		{"argument for serve", []string{"serve", "now"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			e, stdout, stderr := bareEnv()
			code := run(context.Background(), tt.args, e)

			if code != ExitUsage {
				t.Errorf("exit code = %d, want %d", code, ExitUsage)
			}
			if stdout.Len() != 0 {
				t.Errorf("stdout = %q, want empty", stdout.String())
			}
			if stderr.Len() == 0 {
				t.Error("stderr is empty, want an error message")
			}
		})
	}
}

func TestServeStopsWhenContextIsCancelled(t *testing.T) {
	c := newCLI(t)
	e, _, _ := c.env("")
	stderr := &lockedBuffer{}
	e.Stderr = stderr
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)

	go func() { done <- run(ctx, []string{"serve"}, e) }()

	// Cancel only once the gateway runs: a fixed wait made slow CI machines cancel during
	// start-up, so the test (and the coverage) depended on the machine.
	started := time.After(testwait.Long)
	for !strings.Contains(stderr.String(), "home-mandate started") {
		select {
		case code := <-done:
			t.Fatalf("run returned %d before the context was cancelled: %s", code, stderr)
		case <-started:
			t.Fatalf("gateway did not start: %s", stderr)
		case <-time.After(10 * time.Millisecond):
		}
	}

	cancel()

	select {
	case code := <-done:
		if code != ExitOK {
			t.Errorf("exit code = %d, want %d", code, ExitOK)
		}
	case <-time.After(testwait.Long):
		t.Fatal("run did not return after the context was cancelled")
	}
}

func TestServeRefusesABrokenAuditLog(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	c.register("B")
	if err := tamper(c.envVars["HM_DATA_DIR"] + "/home-mandate.db"); err != nil {
		t.Fatal(err)
	}
	e, _, stderr := c.env("")
	if code := run(context.Background(), []string{"serve"}, e); code != ExitFailure || !strings.Contains(stderr.String(), "audit log") {
		t.Errorf("exit code = %d, stderr %q", code, stderr.String())
	}
}

// A deleted beginning that no checkpoint covers, although the log has checkpoints, is
// tampering: the gateway does not start, as with a broken chain.
func TestServeRefusesATruncationBehindTheCheckpoints(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	forgeTruncation(t, c, true)
	e, _, stderr := c.env("")
	if code := run(context.Background(), []string{"serve"}, e); code != ExitFailure || !strings.Contains(stderr.String(), "audit log is broken") {
		t.Errorf("exit code = %d, stderr %q", code, stderr.String())
	}
}

// A deleted beginning in a log without any checkpoint cannot be told apart from an old
// truncation: the gateway starts, but says so as an error.
func TestServeReportsAnUnanchoredTruncation(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	forgeTruncation(t, c, false)
	e, _, _ := c.env("")
	stderr := &lockedBuffer{}
	e.Stderr = stderr
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve"}, e) }()
	deadline := time.After(testwait.Long)
	for !strings.Contains(stderr.String(), "home-mandate started") {
		select {
		case code := <-done:
			t.Fatalf("run returned %d: %s", code, stderr)
		case <-deadline:
			t.Fatalf("gateway did not start: %s", stderr)
		case <-time.After(10 * time.Millisecond):
		}
	}
	cancel()
	<-done
	if !strings.Contains(stderr.String(), `"level":"ERROR","msg":"audit log beginning deleted without a verified checkpoint"`) {
		t.Errorf("no error about the truncation: %s", stderr)
	}
}
