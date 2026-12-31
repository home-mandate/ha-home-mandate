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
	"os"
	_ "time/tzdata" // the time zones of platform.CheckHome, also where the system has none

	"github.com/home-mandate/ha-home-mandate/server"
)

// version and commit are set at build time via -ldflags "-X main.version=… -X main.commit=…".
var (
	version = "dev"
	commit  = "unknown"
)

func main() { os.Exit(server.Main(os.Args[1:], version, commit)) }
