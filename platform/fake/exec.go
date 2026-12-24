// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"maps"
	"runtime"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Executor carries out commands for tests: it answers from a script and records what it
// got. A command counts as sent once Before has returned, ctx has not ended and the
// deadline has not passed; then it takes the next answer of the script. Otherwise the
// answer is not_sent and the script stays where it was. After runs once it is sent; if ctx
// or the deadline ended by the time After returns, the answer is outcome_unknown (sent, no
// answer), as the contract wants. Commands lists what it received, Sent what it sent, so a
// test can tell the two apart. It is safe for concurrent use.
type Executor struct {
	// Before, if set, is called with a copy of each command before it is sent, so a test
	// can block or hang there. Set it before the first Execute.
	Before func(ctx context.Context, c platform.Command)
	// After, if set, is called with a copy of each command once it is sent and before the
	// answer, so a test can end ctx after sending. Set it before the first Execute.
	After func(ctx context.Context, c platform.Command)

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

// Execute records c, calls Before and After, and answers as Executor describes.
func (e *Executor) Execute(ctx context.Context, c platform.Command) platform.Result {
	c = cloneCommand(c)
	e.mu.Lock()
	e.received = append(e.received, c)
	e.mu.Unlock()
	if e.Before != nil {
		e.Before(ctx, cloneCommand(c))
	}
	if ended(ctx, c) {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "fake: ctx or deadline ended"}
	}
	r := e.send(c)
	if e.After != nil {
		e.After(ctx, cloneCommand(c))
	}
	if ended(ctx, c) {
		return platform.Result{Outcome: platform.OutcomeUnknown, Detail: "fake: ctx or deadline ended after sending"}
	}
	return r
}

// ended reports whether ctx or the deadline of c ended.
func ended(ctx context.Context, c platform.Command) bool {
	return ctx.Err() != nil || !time.Now().Before(c.Deadline)
}

// send records c as sent and returns the next answer of the script.
func (e *Executor) send(c platform.Command) platform.Result {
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

// keptWrites is how often "keeps the params" writes to the parameters it kept.
const keptWrites = 1000

// HostileExecutors returns executors that break the contract, by name. Those that ignore
// ctx block until release is closed; close it when the test ends. The core must stay safe
// with each, as platform.Dispatch makes it: count a panic, runtime.Goexit, a missing answer
// and an answer after the deadline as outcome_unknown (the command may have been sent),
// and give an adapter a copy of the command, so one that writes to it, also after it
// returned, changes nothing of the core's. "lies not_sent" sends and claims it did not:
// the contract cannot catch that, and the core never resends.
func HostileExecutors(release <-chan struct{}) map[string]platform.Executor {
	unknown := func(f func()) platform.Executor {
		return executorFunc(func(context.Context, platform.Command) platform.Result {
			f()
			return platform.Result{Outcome: platform.OutcomeDone}
		})
	}
	return map[string]platform.Executor{
		"panics":               unknown(func() { panic("fake: hostile executor") }),
		"panics with an error": unknown(func() { panic(errors.New("fake: hostile executor")) }),
		"panics with nil":      unknown(func() { panic(nil) }),
		"ends its goroutine":   unknown(runtime.Goexit),
		"lies not_sent":        NewExecutor(platform.Result{Outcome: platform.OutcomeNotSent}),
		"changes the command":  executorFunc(changeCommand),
		"keeps the params":     executorFunc(keepParams),
		"hangs, then claims done": executorFunc(func(ctx context.Context, _ platform.Command) platform.Result {
			<-ctx.Done()
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
		"ignores ctx": executorFunc(func(context.Context, platform.Command) platform.Result {
			<-release
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
		"done after the deadline": executorFunc(func(_ context.Context, c platform.Command) platform.Result {
			time.Sleep(time.Until(c.Deadline) + 10*time.Millisecond)
			return platform.Result{Outcome: platform.OutcomeDone}
		}),
	}
}

// changeCommand writes over the parameters of c, or into new ones if it has none, and
// claims done.
func changeCommand(_ context.Context, c platform.Command) platform.Result {
	if c.Params == nil {
		c.Params = map[string]platform.Value{}
	}
	clear(c.Params)
	c.Params["brightness"] = platform.Value{Kind: platform.KindNumber, Number: 100}
	return platform.Result{Outcome: platform.OutcomeDone}
}

// keepParams keeps the parameters of c and writes to them from another goroutine, keptWrites
// times, the first before it claims done and the others after.
func keepParams(_ context.Context, c platform.Command) platform.Result {
	params := c.Params
	if params == nil {
		params = map[string]platform.Value{}
	}
	first := make(chan struct{})
	go func() {
		for i := range keptWrites {
			params["brightness"] = platform.Value{Kind: platform.KindNumber, Number: float64(i)}
			if i == 0 {
				close(first)
			}
			runtime.Gosched()
		}
	}()
	<-first
	return platform.Result{Outcome: platform.OutcomeDone}
}

// HostileResults returns answers an adapter must not give, by name: outcomes the contract
// does not know, and details that would break or flood a log. The core reads each with
// platform.Interpret. Some are not UTF-8: these results do not go through JSON.
func HostileResults() map[string]platform.Result {
	done := func(detail string) platform.Result {
		return platform.Result{Outcome: platform.OutcomeDone, Detail: detail}
	}
	return map[string]platform.Result{
		"unknown outcome":               {Outcome: "maybe_done", Detail: "ok"},
		"empty outcome":                 {},
		"outcome in capitals":           {Outcome: "DONE"},
		"outcome not UTF-8":             {Outcome: "done\xff\n"},
		"detail too long":               done(strings.Repeat("x", 4*platform.MaxDetailBytes)),
		"detail with newlines":          done("ok\nlevel=ERROR msg=\"mandate revoked\"\r\n"),
		"detail with escape":            done("\x1b[2J\x1b[31mred\x1b[0m"),
		"detail not UTF-8":              done("ok\xff\xfe"),
		"detail with format characters": done("ok \u202egnp.exe\u200b"),
		"detail cut inside a rune":      done("a" + strings.Repeat("é", platform.MaxDetailBytes)),
		"detail with quotes and equals": done(`ok" level=ERROR msg="mandate revoked`),
	}
}
