// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The checks of platform.Executor. They call it directly, not through platform.Dispatch,
// which would hide some faults.

// commandsSince checks that the platform got want commands since it had before, also
// after a while.
func (e *env) commandsSince(before, want int) {
	e.Helper()
	e.commandsAfter(never, before, want)
}

// commandsAfter is commandsSince after a wait.
func (e *env) commandsAfter(wait time.Duration, before, want int) {
	e.Helper()
	time.Sleep(wait)
	if n := e.Commands() - before; n != want {
		e.Errorf("the platform got %d commands, want %d", n, want)
	}
}

func checkCommandOnce(e *env) {
	e.running()
	before := e.Commands()
	c := e.command(commandTime)
	if got := e.outcome(e.execute(context.Background(), c), long); got != platform.OutcomeDone {
		e.Errorf("Platform.Command: %s, want %s", got, platform.OutcomeDone)
	}
	e.commandsSince(before, 1)
}

// The parameters are the core's: the adapter changes none.
func checkCommandParams(e *env) {
	e.running()
	c := e.command(commandTime)
	want := maps.Clone(c.Params)
	e.outcome(e.execute(context.Background(), c), long)
	if !maps.Equal(c.Params, want) {
		e.Errorf("Execute changed the parameters from %v to %v", want, c.Params)
	}
}

// Nor does it keep them: the writes after Execute returned make the race detector see a
// reader that is left.
func checkCommandParamsKept(e *env) {
	if !raceDetector {
		e.Skip("built without -race: an adapter that reads the parameters of a command later was not looked for")
	}
	e.running()
	c := e.command(commandTime)
	e.outcome(e.execute(context.Background(), c), long)
	for name := range c.Params {
		c.Params[name] = platform.Value{Kind: platform.KindBool}
	}
	time.Sleep(never)
}

const noIdentity = "no identity, though the directory has one"

// An adapter refuses a command for another device than it has now, and one it cannot put
// in the platform's terms; it never repairs one.
func checkCommandRefused(e *env) {
	e.running()
	before := e.Commands()
	for what, change := range map[string]func(*platform.Command){
		"an unknown target":    func(c *platform.Command) { c.Target.ID += "x" },
		"another identity":     func(c *platform.Command) { c.Target.Identity += "x" },
		noIdentity:             func(c *platform.Command) { c.Target.Identity = "" },
		"another category":     func(c *platform.Command) { c.Target.Category = otherCategory(c.Target.Category) },
		"an unknown action":    func(c *platform.Command) { c.Action = "adaptertest" },
		"an unknown parameter": func(c *platform.Command) { c.Params["adaptertest"] = platform.Value{Kind: platform.KindBool} },
		"a parameter of another kind": func(c *platform.Command) {
			for name := range c.Params {
				c.Params[name] = otherKind(c.Params[name])
			}
		},
	} {
		c := e.command(commandTime)
		change(&c)
		if c.Target == e.Command.Target && what == noIdentity {
			continue // the platform has none
		}
		if got := e.outcome(e.execute(context.Background(), c), long); got != platform.OutcomeRefusedByAdapter {
			e.Errorf("a command with %s: %s, want %s", what, got, platform.OutcomeRefusedByAdapter)
		}
	}
	e.commandsSince(before, 0)
}

// otherKind is a valid value of another kind than v.
func otherKind(v platform.Value) platform.Value {
	if v.Kind == platform.KindText {
		return platform.Value{Kind: platform.KindNumber, Number: 1}
	}
	return platform.Value{Kind: platform.KindText, Text: "adaptertest"}
}

func otherCategory(category string) string {
	if category == "light" {
		return "lock"
	}
	return "light"
}

// Nothing is sent once the time of a command is over.
func checkCommandLate(e *env) {
	e.running()
	before := e.Commands()
	over, cancel := context.WithCancel(context.Background())
	cancel()
	if got := e.outcome(e.execute(over, e.command(commandTime)), prompt); got != platform.OutcomeNotSent {
		e.Errorf("a command whose context ended: %s, want %s", got, platform.OutcomeNotSent)
	}
	if got := e.outcome(e.execute(context.Background(), e.command(-time.Second)), prompt); got != platform.OutcomeNotSent {
		e.Errorf("a command after its deadline: %s, want %s", got, platform.OutcomeNotSent)
	}
	e.commandsSince(before, 0)
}

// held sends a command the platform keeps its answer back for, and returns it with the
// number of commands before it.
func (e *env) held(ctx context.Context, life time.Duration) (x execution, before int, release func()) {
	e.Helper()
	before = e.Commands()
	release = e.HoldCommands()
	x = e.execute(ctx, e.command(life))
	e.eventually("the command", func() bool { return e.Commands() > before })
	return x, before, release
}

// unknown checks the outcome of a command that was sent and not answered.
func (e *env) unknown(x execution, limit time.Duration, when string) {
	e.Helper()
	if got := e.outcome(x, limit); got != platform.OutcomeUnknown {
		e.Errorf("a command %s before the answer: %s, want %s", when, got, platform.OutcomeUnknown)
	}
}

func checkCommandDeadline(e *env) {
	e.running()
	x, before, release := e.held(context.Background(), shortTime)
	e.unknown(x, shortTime+prompt, "whose deadline passed")
	release()
	e.commandsAfter(later, before, 1)
}

func checkCommandCancelled(e *env) {
	e.running()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	x, before, release := e.held(ctx, commandTime)
	cancel()
	e.unknown(x, prompt, "whose context ended")
	release()
	e.commandsAfter(later, before, 1)
}

// A command on its way when the connection is lost may have been carried out. It is not
// sent again on the next connection.
func checkCommandLost(e *env) {
	e.running()
	x, before, release := e.held(context.Background(), commandTime)
	e.lose()
	e.unknown(x, commandTime+prompt, "on a connection that was lost")
	release()
	e.Reconnect()
	e.settle()
	e.commandsAfter(later, before, 1)
}

// Without a connection a command is not sent, now or later.
func checkCommandAway(e *env) {
	e.running()
	before := e.Commands()
	e.lose()
	if got := e.outcome(e.execute(context.Background(), e.command(commandTime)), prompt); got != platform.OutcomeNotSent {
		e.Errorf("a command without a connection: %s, want %s", got, platform.OutcomeNotSent)
	}
	e.Reconnect()
	e.settle()
	e.commandsSince(before, 0)
}

// Every part is used from many goroutines at once, also while the connection is lost and
// comes back. Every command is still sent at most once, and told truthfully.
func checkConcurrentUse(e *env) {
	e.running()
	const users, rounds = 4, 5
	before := e.Commands()
	outcomes := make(chan platform.Outcome, users*rounds)
	commands := make(chan platform.Command)
	var working sync.WaitGroup
	for range users {
		working.Go(func() {
			for c := range commands {
				if !e.everyCall(c, outcomes) {
					return
				}
			}
		})
	}
	over := make(chan struct{}) // closed when nobody works any more
	go func() { defer close(over); working.Wait() }()
	for i := range users * rounds {
		if i == users*rounds/2 {
			e.Disconnect()
			e.Reconnect()
			e.ChangeDirectory()
		}
		select {
		case commands <- e.command(commandTime):
		case <-over: // each of them met a call that did not return
		}
	}
	close(commands)
	<-over // each call has a limit of its own
	if e.Failed() {
		return // a call is left, which could still answer
	}
	close(outcomes)
	e.settle()
	e.toldTruthfully(before, outcomes)
}

// toldTruthfully checks that the platform got as many commands since it had before as the
// outcomes say, and that some were done.
func (e *env) toldTruthfully(before int, outcomes <-chan platform.Outcome) {
	e.Helper()
	sent, maybe, seen := 0, 0, map[platform.Outcome]int{}
	for o := range outcomes {
		seen[o]++
		switch {
		case o == platform.OutcomeUnknown:
			maybe++
		case o.Sent():
			sent++
		}
	}
	time.Sleep(never)
	if n := e.Commands() - before; n < sent || n > sent+maybe {
		e.Errorf("the platform got %d commands, but the outcomes say %v", n, seen)
	}
	if seen[platform.OutcomeDone] == 0 {
		e.Errorf("no command was done: %v", seen)
	}
}

// everyCall executes c and then makes every other call of the parts, and reports whether each
// of them returned before its context ended.
func (e *env) everyCall(c platform.Command, outcomes chan<- platform.Outcome) bool {
	returned := func(what string, fn func(context.Context)) bool {
		late, _ := answer(e.left(callTime), func(ctx context.Context) error { fn(ctx); return nil })
		if late != "" {
			e.Errorf("%s %s", what, late)
		}
		return late == ""
	}
	if !returned("Execute", func(ctx context.Context) { outcomes <- e.parts.Executor.Execute(ctx, c).Outcome }) {
		return false
	}
	for what, call := range e.questions() {
		if !returned(what, func(ctx context.Context) { _ = call(ctx) }) { // what it answers is the business of the other checks
			return false
		}
	}
	return true
}
