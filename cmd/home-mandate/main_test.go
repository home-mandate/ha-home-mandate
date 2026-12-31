// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"os/signal"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/server"
)

// waitLong bounds the wait for something that must happen; a passing test never waits that
// long.
const waitLong = 30 * time.Second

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

// cli runs commands against one temporary data directory in container mode.
type cli struct {
	t       *testing.T
	envVars map[string]string
}

func newCLI(t *testing.T) *cli {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "data")
	if err := os.Mkdir(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	return &cli{t: t, envVars: map[string]string{
		"HM_HA_URL":   "ws://localhost:1/api/websocket",
		"HM_HA_TOKEN": "test-token",
		"HM_DATA_DIR": dir,
		"HM_MCP_ADDR": "127.0.0.1:0",
	}}
}

func (c *cli) env(stdin string) (server.Env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return server.Env{
		Getenv:   func(k string) string { return c.envVars[k] },
		ReadFile: os.ReadFile,
		Stat:     os.Stat,
		Unsetenv: func(string) error { return nil },
		Stdin:    strings.NewReader(stdin),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, &stdout, &stderr
}

// bareEnv has no configuration at all.
func bareEnv() (server.Env, *bytes.Buffer, *bytes.Buffer) {
	var stdout, stderr bytes.Buffer
	return server.Env{
		Getenv:   func(string) string { return "" },
		ReadFile: os.ReadFile,
		Stat:     os.Stat,
		Unsetenv: func(string) error { return nil },
		Stdin:    strings.NewReader(""),
		Stdout:   &stdout,
		Stderr:   &stderr,
	}, &stdout, &stderr
}

func TestServeNeedsAValidConfiguration(t *testing.T) {
	e, _, stderr := bareEnv()
	if code := run(context.Background(), nil, e); code != server.ExitFailure || stderr.Len() == 0 {
		t.Errorf("exit code = %d, stderr %q", code, stderr.String())
	}
}

// The errors that stop the start before the configured logger exists are JSON lines like
// everything else the service logs, with the cause in "error" and without the doubled
// prefix of the configuration package (issue #32).
func TestServeLogsStartupErrorsAsJSON(t *testing.T) {
	tests := []struct {
		name    string
		prepare func(t *testing.T, c *cli, e *server.Env)
		msg     string
		cause   string
	}{
		{"no configuration", func(_ *testing.T, c *cli, _ *server.Env) { clear(c.envVars) },
			"invalid configuration", "HM_HA_URL must be a ws:// or wss:// URL"},
		{"one TLS file in app mode", func(_ *testing.T, c *cli, e *server.Env) {
			clear(c.envVars)
			c.envVars["SUPERVISOR_TOKEN"] = "s"
			e.ReadFile = func(name string) ([]byte, error) {
				if name != "/data/options.json" {
					return nil, fs.ErrNotExist
				}
				return []byte(`{"tls_certfile":"fullchain.pem","tls_keyfile":"","approval_timeout_seconds":120,"log_level":"info"}`), nil
			}
		}, "invalid configuration", "tls_keyfile is empty but tls_certfile is set"},
		{"token file readable by others", func(t *testing.T, c *cli, _ *server.Env) {
			file := filepath.Join(t.TempDir(), "ha-token")
			if err := os.WriteFile(file, []byte("test-token\n"), 0o644); err != nil {
				t.Fatal(err)
			}
			c.envVars["HM_HA_TOKEN"], c.envVars["HM_HA_TOKEN_FILE"] = "", file
		}, "invalid configuration", "chmod 600"},
		{"data directory is a file", func(t *testing.T, c *cli, _ *server.Env) {
			file := filepath.Join(t.TempDir(), "data")
			if err := os.WriteFile(file, nil, 0o600); err != nil {
				t.Fatal(err)
			}
			c.envVars["HM_DATA_DIR"] = file
		}, "cannot open the data store", "not a directory"},
		{"audit key is a directory", func(t *testing.T, c *cli, _ *server.Env) {
			c.envVars["HM_AUDIT_KEY_FILE"] = t.TempDir()
		}, "cannot open the audit checkpoint key", "not a regular file"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			c := newCLI(t)
			e, _, stderr := c.env("")
			tc.prepare(t, c, &e)

			if code := run(context.Background(), []string{"serve"}, e); code != server.ExitFailure {
				t.Fatalf("exit code = %d, want %d (stderr: %s)", code, server.ExitFailure, stderr)
			}

			lines := strings.Split(strings.TrimRight(stderr.String(), "\n"), "\n")
			if len(lines) != 1 {
				t.Errorf("stderr has %d lines, want 1: %s", len(lines), stderr)
			}
			for _, line := range lines {
				var entry struct{ Level, Msg, Error string }
				if err := json.Unmarshal([]byte(line), &entry); err != nil {
					t.Fatalf("not a JSON line: %q (%v)", line, err)
				}
				if entry.Level != "ERROR" || entry.Msg != tc.msg {
					t.Errorf("level %q, msg %q; want ERROR, %q", entry.Level, entry.Msg, tc.msg)
				}
				if !strings.Contains(entry.Error, tc.cause) || strings.Contains(entry.Error, "invalid configuration") ||
					strings.HasPrefix(entry.Error, entry.Msg) {
					t.Errorf("error %q, want the cause %q without a repeated prefix", entry.Error, tc.cause)
				}
			}
		})
	}
}

// A token file others can read stops the start; HM_HA_TOKEN is taken out of the
// environment once read.
func TestServeProtectsTheHomeAssistantToken(t *testing.T) {
	c := newCLI(t)
	file := filepath.Join(t.TempDir(), "ha-token")
	if err := os.WriteFile(file, []byte("test-token\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	c.envVars["HM_HA_TOKEN"], c.envVars["HM_HA_TOKEN_FILE"] = "", file
	e, _, stderr := c.env("")
	if code := run(context.Background(), []string{"serve"}, e); code != server.ExitFailure || !strings.Contains(stderr.String(), "chmod 600") {
		t.Errorf("token file 0644: exit %d, %q", code, stderr.String())
	}

	c.envVars["HM_HA_TOKEN"], c.envVars["HM_HA_TOKEN_FILE"] = "test-token", ""
	e, _, _ = c.env("")
	var unset []string
	e.Unsetenv = func(k string) error { unset = append(unset, k); return nil }
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // stops right after the configuration was read
	run(ctx, []string{"serve"}, e)
	if len(unset) != 1 || unset[0] != "HM_HA_TOKEN" {
		t.Errorf("unset = %v", unset)
	}
}

// A token file the container user may not read stops the start with the fix.
func TestServeExplainsAnUnreadableTokenFile(t *testing.T) {
	e, _, stderr := bareEnv()
	vars := map[string]string{
		"HM_HA_URL":        "ws://127.0.0.1:8123/api/websocket",
		"HM_HA_TOKEN_FILE": "/run/secrets/ha-token",
		"HM_DATA_DIR":      t.TempDir(),
	}
	e.Getenv = func(k string) string { return vars[k] }
	e.ReadFile = func(name string) ([]byte, error) {
		return nil, &fs.PathError{Op: "open", Path: name, Err: fs.ErrPermission}
	}
	// The file itself is private, only reading it fails (it belongs to another user).
	private := filepath.Join(t.TempDir(), "ha-token")
	if err := os.WriteFile(private, []byte("t"), 0o600); err != nil {
		t.Fatal(err)
	}
	e.Stat = func(string) (fs.FileInfo, error) { return os.Stat(private) }

	code := run(context.Background(), nil, e)

	if code != server.ExitFailure {
		t.Fatalf("exit code = %d, want %d", code, server.ExitFailure)
	}
	for _, want := range []string{"/run/secrets/ha-token", fmt.Sprintf("runs as uid %d", os.Getuid()), "chown"} {
		if !strings.Contains(stderr.String(), want) {
			t.Errorf("stderr = %q, want it to contain %q", stderr.String(), want)
		}
	}
}

// The commands work on the data directory of the app where the Supervisor runs it, whatever
// HM_DATA_DIR says, and on HM_DATA_DIR otherwise (server.TestDataDirOfTheCommands).
func TestTheCommandsUseTheDataDirectoryOfTheApp(t *testing.T) {
	c := newCLI(t)
	e, _, _ := c.env("")
	if dir := commandLine(e).DataDir; dir != "" {
		t.Errorf("container: %q, want HM_DATA_DIR to count", dir)
	}
	c.envVars["SUPERVISOR_TOKEN"] = "s"
	if dir := commandLine(e).DataDir; dir != "/data" {
		t.Errorf("app: %q", dir)
	}
}

// The administration commands work without anything of Home Assistant in the environment.
func TestTheCommandsNeedNoHomeAssistant(t *testing.T) {
	c := newCLI(t)
	c.envVars = map[string]string{"HM_DATA_DIR": c.envVars["HM_DATA_DIR"]}
	e, _, stderr := c.env("")
	if code := run(t.Context(), []string{"agent", "list"}, e); code != server.ExitOK {
		t.Errorf("agent list without credentials: exit %d, %s", code, stderr)
	}
}

// The commands get what is Home Assistant's: the check of its phones, the name of its
// adapter, which a phone is listed without, and the version of the program.
func TestTheCommandsKnowHomeAssistant(t *testing.T) {
	saved := version
	t.Cleanup(func() { version = saved })
	version = "1.2.3-test"
	c := newCLI(t)
	for _, tc := range []struct {
		args   []string
		code   int
		stdout string
		stderr string // its first line
	}{
		{[]string{"-version"}, server.ExitOK, "home-mandate 1.2.3-test\n", ""},
		{[]string{"approver", "add", "u1", "persistent_notification"}, server.ExitUsage, "",
			`home-mandate: "persistent_notification" cannot be added: not a notify service of the Companion App like mobile_app_pixel_9`},
		{[]string{"approver", "add", "u1", ""}, server.ExitUsage, "",
			`home-mandate: "" cannot be added: not a notify service of the Companion App like mobile_app_pixel_9`},
		{[]string{"approver", "add", "u1", "mobile_app_pixel_9"}, server.ExitOK, "", ""},
		{[]string{"approver", "list"}, server.ExitOK, "u1\tnotify.mobile_app_pixel_9\thousehold\t-\n", ""},
	} {
		e, stdout, stderr := c.env("")
		code := commandLine(e).Run(t.Context(), tc.args)
		if first, _, _ := strings.Cut(stderr.String(), "\n"); code != tc.code || stdout.String() != tc.stdout || first != tc.stderr {
			t.Errorf("%v: exit %d, %q, %s", tc.args, code, stdout, stderr)
		}
	}
	// The phone belongs to the adapter the gateway runs on: that is the one it is stored for.
	if got := commandLine(server.Env{Getenv: func(string) string { return "" }}).Adapter; got != hass.AdapterName {
		t.Errorf("adapter %q", got)
	}
}

// serve ends with the code of what kept it from starting, and a stop reaches the questions
// before the start: nothing is asked and nothing is logged.
func TestServeStopsBeforeItAsksTheSupervisor(t *testing.T) {
	c := newCLI(t)
	c.envVars["SUPERVISOR_TOKEN"] = "s"
	e, _, stderr := c.env("")
	e.ReadFile = func(name string) ([]byte, error) {
		if name != "/data/options.json" {
			return nil, fs.ErrNotExist
		}
		return []byte(`{"approval_timeout_seconds":120,"public_url":"https://hm.example.org","ha_browser_url":"https://ha.example.org"}`), nil
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if code := run(ctx, []string{"serve"}, e); code != server.ExitOK || stderr.Len() > 0 {
		t.Errorf("exit %d, log %s", code, stderr)
	}
}

// guardSIGTERM keeps SIGTERM from terminating the test process. It stays for the rest of
// the process: a signal the test sent can arrive after the test ended, and with no
// handler left it would kill the process (seen with -count=3 on two CPUs).
var guardSIGTERM = sync.OnceFunc(func() {
	guard := make(chan os.Signal, 1)
	signal.Notify(guard, syscall.SIGTERM)
	go func() {
		for range guard { // drained, so that no signal is dropped as undelivered
		}
	}()
})

func TestRunUntilSignalStopsOnSIGTERM(t *testing.T) {
	guardSIGTERM()

	c := newCLI(t)
	e, _, _ := c.env("")
	done := make(chan int, 1)
	go func() { done <- runUntilSignal([]string{"serve"}, e) }()

	// runUntilSignal installs its handler asynchronously, so repeat the signal until it returns.
	ticker := time.NewTicker(20 * time.Millisecond)
	defer ticker.Stop()
	timeout := time.After(waitLong)
	for {
		select {
		case code := <-done:
			if code != server.ExitOK {
				t.Errorf("exit code = %d, want %d", code, server.ExitOK)
			}
			return
		case <-ticker.C:
			if err := syscall.Kill(syscall.Getpid(), syscall.SIGTERM); err != nil {
				t.Fatalf("send SIGTERM: %v", err)
			}
		case <-timeout:
			t.Fatal("runUntilSignal did not return after SIGTERM")
		}
	}
}
