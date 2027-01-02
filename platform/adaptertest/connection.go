// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"errors"
	"reflect"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The checks of the adapter as a whole: its parts, and what it reports on its connections.

func checkName(e *env) {
	name := e.name()
	if !platform.ValidAdapterName(name) {
		e.Errorf("the name %q is not 1 to %d letters, digits, \"_\" or \"-\" (platform.ValidAdapterName)", name, platform.MaxTermLength)
	}
	e.start()
	e.settle()
	if again := e.name(); again != name {
		e.Errorf("the name was %q and is %q now: it must never change", name, again)
	}
}

func checkRequiredParts(e *env) {
	e.name()
	e.offers()
	err := e.call("Name or Parts", func(context.Context) error { _, err := platform.CheckAdapter(e.Adapter); return err })
	if errors.Is(err, platform.ErrIncompleteAdapter) && err.Error() != platform.ErrIncompleteAdapter.Error()+": name" {
		e.Error(err)
	}
}

// Before Run nobody is connected: the parts say so at once.
func checkBeforeRun(e *env) {
	e.take()
	e.partsFail()
	if n := e.Commands(); n != 0 {
		e.Errorf("the platform got %d commands before Run", n)
	}
}

// partsFail checks that the parts answer without a connection with an error, and at once.
func (e *env) partsFail() {
	e.Helper()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // for a call that still waits
	var refused bool
	if e.promptly("Execute without a connection", func() { refused = !e.parts.Executor.Execute(ctx, e.command(commandTime)).Outcome.Sent() }) && !refused {
		e.Error("Execute without a connection says that the command may have been sent")
	}
	for what, call := range e.questions() {
		var err error
		if e.promptly(what+" without a connection", func() { err = call(ctx) }) && err == nil {
			e.Errorf("%s without a connection returns no error", what)
		}
	}
}

// questions are the calls of the parts that need the platform.
func (e *env) questions() map[string]func(context.Context) error {
	out := map[string]func(context.Context) error{
		"Identity.Persons":          func(ctx context.Context) error { _, err := e.parts.Identity.Persons(ctx); return err },
		"Identity.HouseholdPersons": func(ctx context.Context) error { _, err := e.parts.Identity.HouseholdPersons(ctx); return err },
	}
	if n := e.parts.Notifier; n != nil {
		out["Notifier.Send"] = func(ctx context.Context) error { return n.Send(ctx, e.Channel, message(keyA, "a question")) }
		out["Notifier.Clear"] = func(ctx context.Context) error { return n.Clear(ctx, e.Channel, keyA) }
	}
	if b := e.parts.Board; b != nil {
		out["Board.Ring"] = func(ctx context.Context) error { return b.Ring(ctx, hintA, hint("a hint")) }
		out["Board.Clear"] = func(ctx context.Context) error { return b.Clear(ctx, hintA) }
		out["Board.Leftovers"] = func(ctx context.Context) error { _, err := b.Leftovers(ctx); return err }
	}
	if d := e.parts.Channels; d != nil {
		out["Channels.Channels"] = func(ctx context.Context) error { _, err := d.Channels(ctx, nil); return err }
		if e.parts.Notifier != nil {
			out["Channels.Resolve"] = func(ctx context.Context) error {
				_, err := d.Resolve(ctx, []platform.Channel{e.Channel})
				return err
			}
		}
	}
	return out
}

// On a connection the status comes first, then the household, the account and the
// directory in any order, one message of the directory at a time.
func checkConnectionOrder(e *env) {
	e.running()
	e.wait("the household and the account", (*core).complete)
	// The core decides on no other (platform.Status).
	e.wait("a directory whose Started is not before the connection", func(c *core) bool { return c.settled() && !c.started.Before(c.since) })
	e.newDirectory(func() {
		e.ChangeDirectory()
		e.ChangeState()
	})
	for _, b := range e.core.broken(ruleOrder) {
		e.Error(b)
	}
}

// complete reports whether the core has all a connection brings; c.mu is held.
func (c *core) complete() bool { return c.settled() && c.told.home > 0 && c.told.account > 0 }

// newDirectory makes a change and waits for the directory that has it, which may be there
// before change returns.
func (e *env) newDirectory(change func()) {
	e.Helper()
	var n int
	e.core.read(func(c *core) { n = c.told.directory })
	change()
	e.wait("the directory after a change", func(c *core) bool { return c.told.directory > n && c.settled() })
}

// A lost connection is told at once, nothing comes until the next one, and there
// everything is read and told again.
func checkReconnect(e *env) {
	e.running()
	e.wait("the household and the account", (*core).complete)
	rules := []rule{ruleOrder, ruleReports}
	early := map[rule]bool{} // what is wrong from the start is reported by its own check
	for _, r := range rules {
		early[r] = len(e.core.broken(r)) > 0
	}
	e.lose()
	time.Sleep(underWay) // what comes from now on was started after the loss
	e.ChangeState()
	e.ChangeDirectory()
	time.Sleep(never)
	e.Reconnect()
	e.wait("the household, the account and the directory of the next connection", func(c *core) bool { return c.connection > 1 && c.complete() })
	e.core.read(func(c *core) {
		if c.started.Before(c.since) {
			e.Errorf("the directory of the new connection was read %v before it", c.since.Sub(c.started))
		}
	})
	for _, r := range rules {
		for _, b := range e.core.broken(r) {
			if !early[r] {
				e.Errorf("after the first connection: %s", b)
			}
		}
	}
}

func checkReports(e *env) {
	e.running()
	e.wait("the household and the account", (*core).complete)
	e.newDirectory(e.ChangeDirectory)
	e.ChangeState()
	e.wait("the new state", func(c *core) bool { return len(c.states) > 0 })
	for _, b := range e.core.broken(ruleReports) {
		e.Error(b)
	}
	e.core.read(func(c *core) {
		for _, r := range c.base.Resources {
			if r.ID == e.Command.Target.ID && r.Identity == e.Command.Target.Identity && r.Category == e.Command.Target.Category {
				return
			}
		}
		e.Errorf("the directory lacks the target of Platform.Command: %+v", e.Command.Target)
	})
}

// Every change of the directory is counted: the directory that has it has a higher Rev. An
// adapter that sends a change at once need not say before that it is behind, so a status
// without it is no fault; but what a status does count never goes back.
func checkRevisions(e *env) {
	e.running()
	for range 2 {
		var old platform.Snapshot
		e.core.read(func(c *core) { old = *c.base })
		e.ChangeDirectory()
		e.wait("the change of the directory", func(c *core) bool {
			return c.settled() && !sameDirectory(old, *c.base)
		})
		e.core.read(func(c *core) {
			if c.rev <= old.Rev {
				e.Errorf("the directory changed, but its Rev is %d as before", c.rev)
			}
		})
	}
	e.lose()
	e.Reconnect()
	e.settle()
	for _, b := range e.core.broken(ruleRevisions) {
		e.Error(b)
	}
}

func sameDirectory(a, b platform.Snapshot) bool {
	return reflect.DeepEqual(a.Areas, b.Areas) && reflect.DeepEqual(a.Resources, b.Resources)
}

// A change of a state reaches the core without a question, in a state update, and a device
// out of reach, if the platform has one, is reported as one whose state nobody knows.
func checkStates(e *env) {
	e.running()
	id := e.Command.Target.ID
	for range 2 {
		var before platform.State
		var updates int
		e.core.read(func(c *core) { before, updates = c.current[id], len(c.states) })
		e.ChangeState()
		e.wait("another state of the device of Platform.Command than before", func(c *core) bool {
			return len(c.states) > updates && !reflect.DeepEqual(c.current[id], before)
		})
	}
	for _, b := range e.core.broken(ruleStates) {
		e.Error(b)
	}
	var away bool
	e.core.read(func(c *core) { away = c.away })
	if !away && !e.Failed() {
		e.Skip(neverAway)
	}
}

const neverAway = "no device was out of reach, also not after Platform.ChangeState: what the adapter reports then was not checked"

// A core that refuses a directory gets a whole one.
func checkWholeDirectoryAgain(e *env) {
	e.core.read(func(c *core) { c.refuse = 1 })
	e.start()
	e.wait("a whole directory after it refused the first", (*core).settled)
	var n int
	e.core.read(func(c *core) { c.refuse, n = 1, c.snapshots })
	e.ChangeDirectory()
	e.wait("a whole directory after it refused a change", func(c *core) bool { return c.refuse == 0 && c.snapshots > n && c.settled() })
}

// A lost connection is told at once, also while the core still takes a directory.
func checkLossDuringDirectory(e *env) {
	taking, held := make(chan struct{}, 1), make(chan struct{})
	release := sync.OnceFunc(func() { close(held) })
	e.running()
	e.Cleanup(release) // before the adapter has to end
	e.wait("the household and the account", (*core).complete)
	e.core.read(func(c *core) {
		c.during = func() {
			select {
			case taking <- struct{}{}:
			default:
			}
			<-held
		}
	})
	e.ChangeDirectory()
	if !within(e.left(long), func() { <-taking }) {
		e.Fatal("the core did not get the directory after a change")
	}
	lost := make(chan struct{})
	go func() { // the platform may wait for the adapter, and that for the core
		defer close(lost)
		e.Disconnect()
	}()
	e.wait("a status that is not connected while it still takes a directory", func(c *core) bool { return !c.status.Connected })
	release()
	if !within(e.left(long), func() { <-lost }) {
		e.Fatal("Platform.Disconnect did not return")
	}
}

// The core may call the parts before it answers a directory: to store it, it tells people.
func checkPartsDuringDirectory(e *env) {
	asked := make(chan error, 1)
	e.core.read(func(c *core) {
		c.during = func() {
			late, err := answer(prompt, func(ctx context.Context) error { _, err := e.parts.Identity.Persons(ctx); return err })
			if late != "" {
				err = errors.New("it " + late)
			}
			select {
			case asked <- err:
			default: // the first answer counts
			}
		}
	})
	e.start()
	limit := time.NewTimer(e.left(long))
	defer limit.Stop()
	select {
	case err := <-asked:
		if err != nil {
			e.Errorf("Identity.Persons while the core takes a directory: %v (the directory must not come from the goroutine that reads the platform, nor with a lock held)", err)
		}
	case <-limit.C:
		e.Fatal("the core did not get a directory")
	}
}

// Run returns when its context ends. Then nothing is reported, and the parts answer with
// an error.
func checkEndOfRun(e *env) {
	e.running()
	e.cancel()
	e.promptly("Run after its context ended", func() { <-e.ended })
	select {
	case <-e.ended:
	default:
		return // it has not returned: the rest cannot be told
	}
	var got int
	e.core.read(func(c *core) { got = c.got })
	e.ChangeDirectory()
	e.ChangeState()
	time.Sleep(never)
	e.core.read(func(c *core) {
		if c.got != got {
			e.Errorf("the core got %d messages after Run returned", c.got-got)
		}
	})
	e.partsFail()
}

// Without a connection the parts answer with an error: no old answer, no waiting.
func checkPartsAway(e *env) {
	e.running()
	e.lose()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel() // for a call that still waits
	for what, call := range e.questions() {
		var err error
		if !e.promptly(what+" while the connection is lost", func() { err = call(ctx) }) {
			continue
		}
		if err == nil {
			e.Errorf("%s returns no error while the connection is lost", what)
		}
		if (what == "Notifier.Send" || what == "Notifier.Clear") && !errors.Is(err, platform.ErrUnreachableChannel) {
			e.Errorf("%s while the connection is lost: %v does not wrap ErrUnreachableChannel", what, err)
		}
	}
}

// A call of a part returns when its context ends, also when the platform does not answer.
func checkEndOfContext(e *env) {
	e.running()
	over, cancel := context.WithCancel(context.Background())
	cancel()
	for what, call := range e.questions() {
		e.promptly(what+" with a context that ended", func() { _ = call(over) })
	}
}

// So does one that waits for a platform that does not answer.
func checkSilentPlatform(e *env) {
	if e.Silent == nil {
		e.Skip("Platform.Silent is missing: calls that wait for the platform were not checked")
	}
	e.running()
	release := e.Silent()
	defer release()
	for what, call := range e.questions() {
		ctx, cancel := context.WithTimeout(context.Background(), never)
		e.promptly(what+" with a silent platform and a context that ended", func() { _ = call(ctx) })
		cancel()
	}
}
