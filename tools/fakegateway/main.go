// SPDX-License-Identifier: AGPL-3.0-or-later

// Command fakegateway is the gateway on a house for tests (platform/fake/house) instead of
// Home Assistant. It is no part of a release: the end-to-end tests without Home Assistant
// (e2e/core) run it as a process of its own.
//
// It takes the command line of home-mandate, so that the administration commands work on its
// data directory, and the gateway's own settings (HM_DATA_DIR, HM_PUBLIC_URL …). serve takes
// these as well:
//
//	HOUSE_PASSWORD      password of everyone on the house's sign-in page (required)
//	HOUSE_CONTROL_ADDR  listen address of the control port, loopback only (127.0.0.1:0)
//	HOUSE_SIGNIN_ADDR   listen address of the sign-in page, loopback only (127.0.0.1:0)
//	HOUSE_STDIN         "hold": it stops once its standard input ends, so that it never
//	                    outlives the test that started it
//	HOUSE_LAST_VIEW     a file it writes the house to (View, as JSON) after the gateway has
//	                    stopped in order: what happened up to the end
//
// Once both listen, it prints one line of JSON with their addresses on stdout (Addresses).
// What the control port takes is in control.go.
package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/netip"
	"os"
	"os/signal"
	"syscall"
	"time"
	_ "time/tzdata" // the time zones of platform.CheckHome, also where the system has none

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
	"github.com/home-mandate/ha-home-mandate/server"
)

const (
	envPassword = "HOUSE_PASSWORD"
	envControl  = "HOUSE_CONTROL_ADDR"
	envSignIn   = "HOUSE_SIGNIN_ADDR"
	envStdin    = "HOUSE_STDIN"
	envLastView = "HOUSE_LAST_VIEW"
	stdinHolds  = "hold"
	anyPort     = "127.0.0.1:0"

	readTimeout = 10 * time.Second
)

var program = server.Program{Version: "test", Commit: "unknown"}

func main() {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	code := commandLine(server.ProcessEnv()).Run(ctx, os.Args[1:])
	stop()
	os.Exit(code)
}

// commandLine are the commands of home-mandate, with the house as the gateway's platform.
func commandLine(e server.Env) server.CommandLine {
	return server.CommandLine{Env: e, Program: program, Adapter: house.Name, CheckChannel: house.CheckChannel,
		Serve: func(ctx context.Context) int {
			code, err := serve(ctx, e)
			if err != nil {
				return server.StartFailed(e.Stderr, "run the house", err)
			}
			return code
		}}
}

// Addresses are where the program listens besides the gateway, as host:port.
type Addresses struct {
	Control string `json:"control"`
	SignIn  string `json:"sign_in"`
}

// serve runs the gateway on a new house until ctx ends and returns its exit code, or why it
// did not start.
func serve(ctx context.Context, e server.Env) (int, error) {
	cfg, err := server.LoadConfig(e, nil)
	if err != nil {
		return 0, err
	}
	cfg.Mode = "container"
	password := e.Getenv(envPassword)
	if password == "" {
		return 0, errors.New(envPassword + " is required")
	}
	if err := e.Unsetenv(envPassword); err != nil {
		return 0, err
	}
	if e.Getenv(envStdin) == stdinHolds {
		var stop context.CancelFunc
		ctx, stop = context.WithCancel(ctx)
		defer stop()
		go func() {
			_, _ = io.Copy(io.Discard, e.Stdin) // an input that cannot be read has ended
			stop()
		}()
	}
	control, err := listen(e, envControl)
	if err != nil {
		return 0, err
	}
	defer control.Close()
	signIn, err := listen(e, envSignIn)
	if err != nil {
		return 0, err
	}
	defer signIn.Close()

	h, err := house.New(house.Options{SignInPage: "http://" + signIn.Addr().String(), Gateway: cfg.PublicURL, Password: password})
	if err != nil {
		return 0, err
	}
	for ln, handler := range map[net.Listener]http.Handler{control: newControl(h), signIn: h.SignInPage()} {
		srv := &http.Server{Handler: handler, ReadHeaderTimeout: readTimeout}
		defer srv.Close()
		go func() { _ = srv.Serve(ln) }() // ends with the listener
	}
	if err := json.NewEncoder(e.Stdout).Encode(Addresses{Control: control.Addr().String(), SignIn: signIn.Addr().String()}); err != nil {
		return 0, err
	}
	code := server.New(cfg, h, program, e.Stderr).Run(ctx)
	if name := e.Getenv(envLastView); name != "" {
		if err := writeView(name, h); err != nil {
			return 0, err
		}
	}
	return code, nil
}

// writeView writes the house as it is to the file name.
func writeView(name string, h *house.House) error {
	data, err := json.Marshal(viewOf(h))
	if err != nil {
		return err
	}
	return os.WriteFile(name, data, 0o600)
}

// errNotLoopback refuses an address others could reach: whoever reaches the control port
// answers every request.
var errNotLoopback = errors.New("must be a loopback IP address with a port")

// listen listens on the address of the variable name, any free loopback port without one.
func listen(e server.Env, name string) (net.Listener, error) {
	addr := e.Getenv(name)
	if addr == "" {
		addr = anyPort
	}
	ap, err := netip.ParseAddrPort(addr)
	if err != nil || !ap.Addr().Unmap().IsLoopback() {
		return nil, fmt.Errorf("%s %w", name, errNotLoopback)
	}
	return net.Listen("tcp", ap.String())
}
