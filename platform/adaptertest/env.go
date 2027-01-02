// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"fmt"
	"maps"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// env is one check at work: its adapter on its platform, and the core it reports to.
type env struct {
	testing.TB
	Platform
	vocabulary platform.Vocabulary
	parts      platform.Parts
	core       *core
	cancel     context.CancelFunc
	ended      chan struct{} // closed when Run returned
	runErr     error         // what Run returned, once ended is closed
	commands   int           // for the IDs of the commands
	end        time.Time     // when the time of the check is over
}

func newEnv(t testing.TB, c Config) *env {
	t.Helper()
	p := c.New(t)
	for hook, missing := range map[string]bool{
		"Adapter": p.Adapter == nil, "Disconnect": p.Disconnect == nil, "Reconnect": p.Reconnect == nil,
		"ChangeDirectory": p.ChangeDirectory == nil, "ChangeState": p.ChangeState == nil,
		"Commands": p.Commands == nil, "HoldCommands": p.HoldCommands == nil, "Command.Params": len(p.Command.Params) == 0,
	} {
		if missing {
			t.Fatalf("adaptertest: Platform.%s is missing", hook)
		}
	}
	return &env{TB: t, Platform: p, vocabulary: c.Vocabulary, core: newCore(c.Vocabulary), end: time.Now().Add(checkTime)}
}

// take takes the adapter's parts. Without the required ones only the check required_parts
// fails; the others cannot run.
func (e *env) take() {
	e.Helper()
	parts := e.offers()
	if parts.Executor == nil || parts.Identity == nil {
		e.Skip("the adapter lacks a required part: see required_parts")
	}
	e.parts = parts
}

// start runs the adapter until the end of the check.
func (e *env) start() {
	e.Helper()
	e.take()
	ctx, cancel := context.WithCancel(context.Background())
	e.cancel, e.ended = cancel, make(chan struct{})
	go func() {
		defer close(e.ended)
		e.runErr = e.Adapter.Run(ctx, e.core)
	}()
	e.Cleanup(func() {
		cancel()
		if !within(long, func() { <-e.ended }) {
			e.Logf("Run did not return within %v after its context ended: see end_of_run", long)
		}
	})
}

// runs fails the check if Run returned, which it must not before its context ends.
func (e *env) runs() {
	e.Helper()
	select {
	case <-e.ended:
		e.Fatalf("Run ended before its context did: %v", e.runErr)
	default:
	}
}

// settle waits until the core has the directory of the connection, with every change the
// adapter knows of.
func (e *env) settle() {
	e.Helper()
	e.wait("the directory of the connection", (*core).settled)
}

// running starts the adapter and waits for its directory.
func (e *env) running() {
	e.Helper()
	e.start()
	e.settle()
}

// wait waits until cond holds for what the core got.
func (e *env) wait(what string, cond func(*core) bool) {
	e.Helper()
	limit := time.NewTimer(e.left(long))
	defer limit.Stop()
	for {
		news, ok := e.core.look(cond)
		if ok {
			return
		}
		e.runs()
		select {
		case <-news:
		case <-e.ended:
		case <-limit.C:
			e.Fatalf("the core did not get %s", what)
		}
	}
}

// eventually waits until cond holds for the platform.
func (e *env) eventually(what string, cond func() bool) {
	e.Helper()
	for end := time.Now().Add(e.left(long)); !cond(); time.Sleep(poll) {
		e.runs()
		if time.Now().After(end) {
			e.Fatalf("the platform did not get %s", what)
		}
	}
}

// lose ends the connection and waits until the core knows.
func (e *env) lose() {
	e.Helper()
	e.Disconnect()
	e.wait("a status that is not connected", func(c *core) bool { return !c.status.Connected })
}

// promptly runs fn, which must not wait, and reports whether it returned in time.
func (e *env) promptly(what string, fn func()) bool {
	e.Helper()
	if !within(prompt, fn) {
		e.Errorf("%s did not return within %v", what, prompt)
		return false
	}
	return true
}

// within runs fn and reports whether it returned within limit.
func within(limit time.Duration, fn func()) bool {
	done := make(chan struct{})
	go func() {
		defer close(done)
		fn()
	}()
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// offered skips the check if the adapter does not have part, and fails it if the platform
// lacks one of the hooks it needs.
func (e *env) offered(part string, has bool, hooks map[string]bool) {
	e.Helper()
	if !has {
		e.Skipf("the adapter offers no %s: nothing to check", part)
	}
	for hook, there := range hooks {
		if !there {
			e.Fatalf("adaptertest: the adapter offers a %s, so Platform.%s is required", part, hook)
		}
	}
}

// command returns a new command like Platform.Command with time to live.
func (e *env) command(life time.Duration) platform.Command {
	e.commands++
	c := e.Command
	c.ID = fmt.Sprintf("adaptertest-%d", e.commands)
	c.Params = maps.Clone(c.Params)
	c.Deadline = time.Now().Add(life)
	return c
}

// execution is a command on its way.
type execution struct{ result chan platform.Result }

// execute hands c to the executor.
func (e *env) execute(ctx context.Context, c platform.Command) execution {
	x := execution{result: make(chan platform.Result, 1)}
	go func() { x.result <- e.parts.Executor.Execute(ctx, c) }()
	return x
}

// outcome waits for the answer to x for at most limit.
func (e *env) outcome(x execution, limit time.Duration) platform.Outcome {
	e.Helper()
	limit = e.left(limit)
	timer := time.NewTimer(limit)
	defer timer.Stop()
	select {
	case r := <-x.result:
		return r.Outcome
	case <-timer.C:
		e.Fatalf("Execute did not return within %v", limit)
		return ""
	}
}
