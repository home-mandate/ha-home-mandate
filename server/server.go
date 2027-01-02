// SPDX-License-Identifier: AGPL-3.0-or-later

// Package server is the gateway: it runs the core on one platform.Adapter (New, Run) and has
// the commands that administer it (CommandLine). It knows no platform: whoever builds the
// program reads the platform's settings, makes its adapter and fills Config with what the
// platform decides about the gateway.
//
// With the packages platform and server, code outside this module can build a gateway for
// a platform; no exported name uses a type of an internal package. Every such program has the
// time zones of platform.CheckHome, also where the system has none.
package server

import (
	"context"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"sync/atomic"
	_ "time/tzdata" // the time zones of platform.CheckHome

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Exit codes of the program.
const (
	ExitOK      = 0
	ExitFailure = 1
	ExitUsage   = 2
)

// Program names the program that runs the gateway, for its UI, its log and its -version.
type Program struct {
	Version, Commit string
}

// Env is the environment of the process: ProcessEnv in production. Every field is required.
type Env struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	Stat     func(string) (fs.FileInfo, error)
	// Unsetenv takes a secret out of the environment once it is read.
	Unsetenv func(string) error
	Stdin    io.Reader
	Stdout   io.Writer
	Stderr   io.Writer
}

// ProcessEnv is the environment of this process.
func ProcessEnv() Env {
	return Env{Getenv: os.Getenv, ReadFile: os.ReadFile, Stat: os.Stat, Unsetenv: os.Unsetenv, Stdin: os.Stdin, Stdout: os.Stdout, Stderr: os.Stderr}
}

// Server is a gateway that Run runs once.
type Server struct {
	cfg     Config
	adapter platform.Adapter
	program Program
	stderr  io.Writer
	ran     atomic.Bool
}

// New returns the gateway of cfg on adapter; it does nothing before Run, which also checks
// both. It logs JSON lines to stderr. adapter and stderr are required.
func New(cfg Config, adapter platform.Adapter, program Program, stderr io.Writer) *Server {
	return &Server{cfg: cfg, adapter: adapter, program: program, stderr: stderr}
}

// Run opens the database, connects the adapter and serves until ctx ends, which is ExitOK
// also during the start. It returns ExitFailure if the gateway cannot start, e.g. with a
// configuration LoadConfig would refuse, an adapter platform.CheckAdapter refuses or a
// broken audit log, if a listener fails, or if the adapter ends by itself, e.g. because
// the platform refuses its credentials; the log says why. A configuration or an adapter
// that cannot be used is reported in any case, also if ctx ended before. A second Run is
// refused: New makes another gateway.
func (s *Server) Run(ctx context.Context) int { return s.serve(ctx) }

// StartFailed logs to stderr, as a JSON line like everything the gateway logs, that err kept
// it from starting before Run, and returns ExitFailure. An error of the configuration
// (ErrInvalidConfig) is logged as such; what names any other. A file this process may not
// open comes with a hint how to fix that.
func StartFailed(stderr io.Writer, what string, err error) int {
	return startFailed(slog.New(slog.NewJSONHandler(stderr, nil)), what, err)
}
