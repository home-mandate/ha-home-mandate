// SPDX-License-Identifier: AGPL-3.0-or-later

// Command home-mandate is the gateway between AI agents and Home Assistant.
//
//	home-mandate [serve]            run the gateway (default)
//	home-mandate household          print the household principal
//	home-mandate agent …            list and revoke agents (local administration only)
//	home-mandate emergency-stop …   block all agents at once, or release the stop
//	home-mandate approver …         who receives approval requests, on which phone
//	home-mandate mandate …          manage mandates (local administration only)
//	home-mandate audit verify|export|key|accept-clock
//
// The administration commands work on the local database only; they are never
// reachable over the network.
package main

import (
	"context"
	"os"
	"os/signal"
	"syscall"
	_ "time/tzdata" // the time zones of platform.CheckHome, also where the system has none

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/hassconfig"
	"github.com/home-mandate/ha-home-mandate/server"
)

// version and commit are set at build time via -ldflags "-X main.version=… -X main.commit=…".
var (
	version = "dev"
	commit  = "unknown"
)

func main() { os.Exit(runUntilSignal(os.Args[1:], server.ProcessEnv())) }

// runUntilSignal runs the command until it ends or SIGINT or SIGTERM arrives.
func runUntilSignal(args []string, e server.Env) int {
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	return run(ctx, args, e)
}

// run runs the command of args.
func run(ctx context.Context, args []string, e server.Env) int { return commandLine(e).Run(ctx, args) }

// commandLine are the commands of the program, with Home Assistant as the gateway's platform.
func commandLine(e server.Env) server.CommandLine {
	program := server.Program{Version: version, Commit: commit}
	return server.CommandLine{Env: e, Program: program, DataDir: hassconfig.DataDir(e.Getenv),
		Adapter: hass.AdapterName, CheckChannel: hass.CheckChannel, Serve: func(ctx context.Context) int {
			cfg, adapter, code := hassconfig.Connect(ctx, e)
			if adapter == nil {
				return code
			}
			return server.New(cfg, adapter, program, e.Stderr).Run(ctx)
		}}
}
