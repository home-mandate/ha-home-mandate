// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"flag"
	"fmt"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const usage = `Usage:
  home-mandate [-version] [serve]
  home-mandate household
  home-mandate agent list | revoke CLIENT_ID | remove [--with-mandates] CLIENT_ID | remove --all-revoked
  home-mandate emergency-stop on [--revoke-tokens] | off | status
  home-mandate approver add USER_ID NOTIFY_SERVICE [de|en] | list | remove USER_ID
  home-mandate mandate import FILE|- | list | revoke ID | remove ID | check
  home-mandate mandate template import NAME FILE|- | list | remove NAME
  home-mandate audit verify | export | key | accept-clock
`

// CommandLine are the commands of the program. All but serve work on the local database only
// and need nothing of the platform but its adapter's name and rules. Env, Adapter,
// CheckChannel and Serve are required.
type CommandLine struct {
	Env     Env
	Program Program
	// DataDir is the data directory where the platform decides it; empty means HM_DATA_DIR.
	// It must be the Config.DataDir that Serve runs on, and the Config.AuditKeyFile there
	// what HM_AUDIT_KEY_FILE says: otherwise the commands work on another database than the
	// gateway, or miss the key of its checkpoints.
	DataDir string
	// Adapter is the name of the platform's adapter (platform.Adapter.Name). approver add
	// takes the ID of a person: for "hass" the platform's user ID, for any other adapter the
	// ID the gateway gave them when it saw them first, e.g. as they signed in.
	Adapter string
	// CheckChannel is the check of the channels the adapter delivers to
	// (platform.ChannelDirectory.CheckChannel); approver add prints the reason it gives.
	// Without it approver add is refused.
	CheckChannel func(platform.Channel) error
	// Serve runs the gateway until ctx ends and returns the exit code.
	Serve func(ctx context.Context) int
}

// Run runs the command that args name, serve if they name none, and returns the exit code.
func (c CommandLine) Run(ctx context.Context, args []string) int {
	flags := flag.NewFlagSet("home-mandate", flag.ContinueOnError)
	flags.SetOutput(c.Env.Stderr)
	flags.Usage = func() {
		fmt.Fprint(c.Env.Stderr, usage)
		flags.PrintDefaults()
	}
	showVersion := flags.Bool("version", false, "print the version and exit")
	if err := flags.Parse(args); err != nil {
		if errors.Is(err, flag.ErrHelp) {
			return ExitOK
		}
		return ExitUsage
	}
	if *showVersion {
		fmt.Fprintln(c.Env.Stdout, "home-mandate", c.Program.Version)
		return ExitOK
	}

	rest := flags.Args()
	command := "serve"
	if len(rest) > 0 {
		command, rest = rest[0], rest[1:]
	}
	switch command {
	case "serve":
		if len(rest) > 0 {
			return usageError(c, "serve takes no arguments")
		}
		if c.Serve == nil {
			return incomplete(c, "there is no gateway to serve")
		}
		return c.Serve(ctx)
	case "household":
		if len(rest) > 0 {
			return usageError(c, "household takes no arguments")
		}
		return withState(ctx, c, func(s *state) error {
			fmt.Fprintln(c.Env.Stdout, s.household)
			return nil
		})
	case "agent":
		return agentCommand(ctx, c, rest)
	case "emergency-stop":
		return emergencyStopCommand(ctx, c, rest)
	case "approver":
		return approverCommand(ctx, c, rest)
	case "mandate":
		return mandateCommand(ctx, c, rest)
	case "audit":
		return auditCommand(ctx, c, rest)
	default:
		return usageError(c, fmt.Sprintf("unknown command %q", command))
	}
}

func usageError(c CommandLine, msg string) int {
	fmt.Fprintf(c.Env.Stderr, "home-mandate: %s\n%s", msg, usage)
	return ExitUsage
}

// incomplete reports what the program did not give its CommandLine.
func incomplete(c CommandLine, msg string) int {
	fmt.Fprintln(c.Env.Stderr, "home-mandate:", msg)
	return ExitFailure
}
