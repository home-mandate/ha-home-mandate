// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/server"
)

// lockedBuffer is a buffer the gateway may write while the test reads it.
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

// environment is a process environment of vars.
func environment(vars map[string]string, stdout, stderr io.Writer) server.Env {
	e := server.ProcessEnv()
	e.Getenv = func(name string) string { return vars[name] }
	e.Unsetenv = func(name string) error { delete(vars, name); return nil }
	e.Stdin, e.Stdout, e.Stderr = strings.NewReader(""), stdout, stderr
	return e
}

func settings(t *testing.T) map[string]string {
	return map[string]string{"HM_DATA_DIR": t.TempDir(), "HM_MCP_ADDR": "127.0.0.1:0", "HM_PUBLIC_URL": "http://127.0.0.1:1",
		"HM_CT_WATCH": "off", envPassword: t.Name()}
}

// The program runs the gateway on the house, its commands work on the same data, and it ends
// with the context.
func TestServe(t *testing.T) {
	vars, logs := settings(t), &lockedBuffer{}
	last := filepath.Join(t.TempDir(), "house.json")
	vars[envLastView] = last
	out, stdout := io.Pipe()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	code := make(chan int, 1)
	go func() {
		code <- commandLine(environment(vars, stdout, logs)).Run(ctx, []string{"serve"})
		_ = stdout.CloseWithError(errors.New("serve ended"))
	}()
	line, err := bufio.NewReader(out).ReadBytes('\n')
	if err != nil {
		t.Fatalf("no addresses: %v\n%s", err, logs)
	}
	var at Addresses
	if err := json.Unmarshal(line, &at); err != nil {
		t.Fatal(err)
	}
	res, err := http.Get("http://" + at.Control + "/house")
	if err != nil {
		t.Fatal(err)
	}
	var v View
	if err := json.NewDecoder(res.Body).Decode(&v); err != nil || len(v.States) == 0 {
		t.Errorf("house %+v, %v", v, err)
	}
	_ = res.Body.Close()
	if res, err = http.Get("http://" + at.SignIn + "/signin"); err != nil || res.StatusCode != http.StatusBadRequest {
		t.Errorf("sign-in page without a callback = %v, %v", res, err)
	}
	if err == nil {
		_ = res.Body.Close()
	}
	for deadline := time.Now().Add(testwait.Long); !strings.Contains(logs.String(), "home-mandate started"); time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("not started:\n%s", logs)
		}
	}
	var printed bytes.Buffer
	if c := commandLine(environment(map[string]string{"HM_DATA_DIR": vars["HM_DATA_DIR"]}, &printed, logs)).Run(ctx, []string{"audit", "verify"}); c != server.ExitOK {
		t.Errorf("audit verify = %d\n%s%s", c, &printed, logs)
	}
	cancel()
	if c := <-code; c != server.ExitOK {
		t.Errorf("exit code %d\n%s", c, logs)
	}
	// The house as it was at the end.
	var end View
	if data, err := os.ReadFile(last); err != nil || json.Unmarshal(data, &end) != nil || len(end.States) != len(v.States) {
		t.Errorf("last view: %v, %+v", err, end)
	}
	if _, kept := vars[envPassword]; kept {
		t.Error("the password stays in the environment")
	}
}

func TestServeRefusesToStart(t *testing.T) {
	for name, tc := range map[string]struct {
		edit func(map[string]string)
		want string
	}{
		"without a password":      {func(v map[string]string) { delete(v, envPassword) }, envPassword},
		"without a public URL":    {func(v map[string]string) { delete(v, "HM_PUBLIC_URL") }, "sign-in page"},
		"with a broken setting":   {func(v map[string]string) { v["HM_APPROVAL_WAIT"] = "1s" }, "HM_APPROVAL_WAIT"},
		"control for everyone":    {func(v map[string]string) { v[envControl] = "0.0.0.0:0" }, envControl},
		"control on any address":  {func(v map[string]string) { v[envControl] = ":0" }, envControl},
		"control on a name":       {func(v map[string]string) { v[envControl] = "localhost:0" }, envControl},
		"control on IPv6 for all": {func(v map[string]string) { v[envControl] = "[::]:0" }, envControl},
		"sign-in for everyone":    {func(v map[string]string) { v[envSignIn] = "192.0.2.1:0" }, envSignIn},
	} {
		t.Run(name, func(t *testing.T) {
			vars, logs := settings(t), &lockedBuffer{}
			tc.edit(vars)
			if code := commandLine(environment(vars, io.Discard, logs)).Run(t.Context(), nil); code != server.ExitFailure || !strings.Contains(logs.String(), tc.want) {
				t.Errorf("exit code %d\n%s", code, logs)
			}
		})
	}
}

func TestTheControlPortAlsoListensOnIPv6Loopback(t *testing.T) {
	ln, err := listen(environment(map[string]string{envControl: "[::1]:0"}, io.Discard, io.Discard), envControl)
	if errors.Is(err, errNotLoopback) {
		t.Fatal(err)
	}
	if err == nil { // a machine without IPv6 fails on its own
		_ = ln.Close()
	}
}

// A test that dies closes the standard input of the programs it started: they stop.
func TestServeEndsWithItsInput(t *testing.T) {
	vars, logs := settings(t), &lockedBuffer{}
	vars[envStdin] = stdinHolds
	e := environment(vars, io.Discard, logs)
	in, held := io.Pipe()
	e.Stdin = in
	code := make(chan int, 1)
	go func() { code <- commandLine(e).Run(t.Context(), []string{"serve"}) }()
	select {
	case got := <-code:
		t.Fatalf("serve = %d while its input is open\n%s", got, logs)
	case <-time.After(testwait.Never):
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	select {
	case got := <-code:
		if got != 0 {
			t.Errorf("serve = %d\n%s", got, logs)
		}
	case <-time.After(testwait.Long):
		t.Fatal("serve outlives its input")
	}
}
