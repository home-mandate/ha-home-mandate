// SPDX-License-Identifier: AGPL-3.0-or-later

package server_test

import (
	"context"
	"errors"
	"log/slog"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/example"
	"github.com/home-mandate/ha-home-mandate/server"
)

// The program docs/adapters.md shows: the gateway with the adapter of the guide. It uses only
// what code outside this module can use.

var errNoPhones = errors.New("the bus has no phones")

// gateway runs the command of args, serve without one, until ctx ends.
func gateway(ctx context.Context, e server.Env, args []string) int {
	program := server.Program{Version: "0.1", Commit: "unknown"}
	return server.CommandLine{Env: e, Program: program, Adapter: example.Name,
		CheckChannel: func(platform.Channel) error { return errNoPhones },
		Serve: func(ctx context.Context) int {
			cfg, err := server.LoadConfig(e, nil) // HM_DATA_DIR, HM_PUBLIC_URL, HM_TLS_CERT, …
			if err != nil {
				return server.StartFailed(e.Stderr, "read the configuration", err)
			}
			cfg.Mode = "container"
			password, err := server.ReadSecret(e, "BUS_PASSWORD") // or BUS_PASSWORD_FILE
			if err != nil {
				return server.StartFailed(e.Stderr, "read the password", err)
			}
			a := example.New(example.NewBus("open-the-bus"), password, slog.New(slog.NewJSONHandler(e.Stderr, nil)))
			return server.New(cfg, a, program, e.Stderr).Run(ctx)
		}}.Run(ctx, args)
}

// output is a buffer that is written and read at once.
type output struct {
	mu   sync.Mutex
	text strings.Builder
}

func (o *output) Write(p []byte) (int, error) {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.Write(p)
}

func (o *output) String() string {
	o.mu.Lock()
	defer o.mu.Unlock()
	return o.text.String()
}

// tookTheLamp reports whether the gateway with its data in dir took the directory of the bus:
// it stores the areas of every device it takes.
func tookTheLamp(t *testing.T, dir string) bool {
	st, err := store.Open(t.Context(), filepath.Join(dir, "home-mandate.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer st.Close()
	var n int
	if err := st.DB().QueryRowContext(t.Context(), `SELECT count(*) FROM directory_areas WHERE entity_id = ?`, example.Lamp).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n == 1
}

func TestTheProgramOfTheGuide(t *testing.T) {
	var stdout, stderr output
	e := server.ProcessEnv()
	e.Stdout, e.Stderr = &stdout, &stderr
	vars := map[string]string{"HM_DATA_DIR": t.TempDir(), "HM_MCP_ADDR": "127.0.0.1:0", "HM_CT_WATCH": "off", "BUS_PASSWORD": "open-the-bus"}
	e.Getenv = func(name string) string { return vars[name] }
	e.Unsetenv = func(name string) error { delete(vars, name); return nil }

	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan int, 1)
	go func() { ended <- gateway(ctx, e, nil) }()
	late := time.After(testwait.Long)
	for !strings.Contains(stderr.String(), "home-mandate started") || !tookTheLamp(t, vars["HM_DATA_DIR"]) {
		select {
		case code := <-ended:
			t.Fatalf("it ended with %d: %s", code, &stderr)
		case <-late:
			t.Fatalf("it did not start, or has no directory: %s", &stderr)
		case <-time.After(10 * time.Millisecond):
		}
	}
	if _, left := vars["BUS_PASSWORD"]; left {
		t.Error("the password is still in the environment")
	}
	cancel()
	if code := <-ended; code != server.ExitOK {
		t.Errorf("exit code %d: %s", code, &stderr)
	}
	if code := gateway(t.Context(), e, []string{"household"}); code != server.ExitOK || stdout.String() == "" {
		t.Errorf("household: exit code %d, %q", code, &stdout)
	}
	vars["BUS_PASSWORD"], vars["BUS_PASSWORD_FILE"] = "open-the-bus", "/run/secrets/bus"
	if code := gateway(t.Context(), e, nil); code != server.ExitFailure {
		t.Errorf("the password given twice: exit code %d", code)
	}
	vars["HM_DATA_DIR"] = "relative"
	if code := gateway(t.Context(), e, nil); code != server.ExitFailure {
		t.Errorf("a wrong setting: exit code %d", code)
	}
}
