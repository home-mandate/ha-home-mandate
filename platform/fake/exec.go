// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"maps"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Executor carries out commands for tests: it answers from a script and records what it
// got. A command counts as sent once Before has returned, ctx has not ended and the
// deadline has not passed; then it takes the next answer of the script. Otherwise the
// answer is not_sent and the script stays where it was. Commands lists what it received,
// Sent what it sent, so a test can tell the two apart. It is safe for concurrent use.
type Executor struct {
	// Before, if set, is called with a copy of each command before it is sent, so a test
	// can block or hang there. Set it before the first Execute.
	Before func(ctx context.Context, c platform.Command)

	mu       sync.Mutex
	script   []platform.Result
	next     int
	received []platform.Command
	sent     []platform.Command
}

var _ platform.Executor = (*Executor)(nil)

// NewExecutor returns an executor that answers with results in order and then repeats the
// last; without results it answers done.
func NewExecutor(results ...platform.Result) *Executor {
	return &Executor{script: append([]platform.Result(nil), results...)}
}

// Execute records c, calls Before, and answers as Executor describes.
func (e *Executor) Execute(ctx context.Context, c platform.Command) platform.Result {
	c = cloneCommand(c)
	e.mu.Lock()
	e.received = append(e.received, c)
	e.mu.Unlock()
	if e.Before != nil {
		e.Before(ctx, cloneCommand(c))
	}
	if ctx.Err() != nil || !time.Now().Before(c.Deadline) {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "fake: ctx or deadline ended"}
	}
	e.mu.Lock()
	defer e.mu.Unlock()
	e.sent = append(e.sent, c)
	return e.answer()
}

// answer returns the next result of the script; e.mu is held.
func (e *Executor) answer() platform.Result {
	if len(e.script) == 0 {
		return platform.Result{Outcome: platform.OutcomeDone}
	}
	r := e.script[min(e.next, len(e.script)-1)]
	e.next++
	return r
}

// Commands returns copies of every command received so far, in order, sent or not.
func (e *Executor) Commands() []platform.Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneCommands(e.received)
}

// Sent returns copies of the commands sent so far, in order.
func (e *Executor) Sent() []platform.Command {
	e.mu.Lock()
	defer e.mu.Unlock()
	return cloneCommands(e.sent)
}

// cloneCommands returns copies of list that share no map with it.
func cloneCommands(list []platform.Command) []platform.Command {
	out := make([]platform.Command, len(list))
	for i, c := range list {
		out[i] = cloneCommand(c)
	}
	return out
}

// cloneCommand returns c with a copy of its parameters; nil stays nil.
func cloneCommand(c platform.Command) platform.Command {
	c.Params = maps.Clone(c.Params)
	return c
}

// executorFunc is a function as a platform.Executor.
type executorFunc func(ctx context.Context, c platform.Command) platform.Result

func (f executorFunc) Execute(ctx context.Context, c platform.Command) platform.Result {
	return f(ctx, c)
}

// HostileExecutors returns executors that break the contract, by name. The core must stay
// safe with each: count a panic, a missing answer and an answer after the deadline as
// outcome_unknown (the command may have been sent), and give an adapter a copy of the
// command, so one that writes to it changes nothing of the core's.
func HostileExecutors() map[string]platform.Executor {
	return map[string]platform.Executor{
		"panics": executorFunc(func(context.Context, platform.Command) platform.Result {
			panic("fake: hostile executor")
		}),
		"hangs, then claims done": executorFunc(func(ctx context.Context, _ platform.Command) platform.Result {
			<-ctx.Done()
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
		"done after the deadline": executorFunc(func(_ context.Context, c platform.Command) platform.Result {
			time.Sleep(time.Until(c.Deadline) + 10*time.Millisecond)
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
		"changes the command": executorFunc(func(_ context.Context, c platform.Command) platform.Result {
			clear(c.Params)
			c.Params["brightness"] = platform.Value{Kind: platform.KindNumber, Number: 100}
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
	}
}

// HostileResults returns answers an adapter must not give, by name: outcomes the contract
// does not know, and details that would break or flood a log. The core reads each with
// platform.Interpret. Some details are not UTF-8: these results do not go through JSON.
func HostileResults() map[string]platform.Result {
	done := func(detail string) platform.Result {
		return platform.Result{Outcome: platform.OutcomeDone, Detail: detail}
	}
	return map[string]platform.Result{
		"unknown outcome":               {Outcome: "maybe_done", Detail: "ok"},
		"empty outcome":                 {},
		"detail too long":               done(strings.Repeat("x", 4*platform.MaxDetailBytes)),
		"detail with newlines":          done("ok\nlevel=ERROR msg=\"mandate revoked\"\r\n"),
		"detail with escape":            done("\x1b[2J\x1b[31mred\x1b[0m"),
		"detail not UTF-8":              done("ok\xff\xfe"),
		"detail with format characters": done("ok \u202egnp.exe\u200b"),
		"detail cut inside a rune":      done("a" + strings.Repeat("é", platform.MaxDetailBytes)),
	}
}
