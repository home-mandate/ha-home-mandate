// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fake is an adapter for tests: it sends a script of messages to the core, can be
// hostile on purpose (Hostile, HostileStates), and passes every message through JSON on the way (JSON),
// as the wire to an adapter in another process will. Executor carries out commands from a
// script; HostileExecutors and HostileResults break the command contract, and ExecutorJSON
// passes commands and results through JSON. Notifier and Board deliver messages and record
// them, Press and Dismiss report a person's answer to an inbox, and InboxJSON passes answers
// through JSON.
package fake

import (
	"context"
	"fmt"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Step is one message of a script: exactly one of its fields is set.
type Step struct {
	Status   *platform.Status
	Snapshot *platform.Snapshot
	Update   *platform.Update
	States   *platform.StateUpdate
}

// Adapter sends Script to the host in order and then waits for the end of its context.
// With Hang it sends nothing and only waits, as an adapter whose platform does not answer.
type Adapter struct {
	Script []Step
	Hang   bool

	mu   sync.Mutex
	acks []platform.Ack
}

var _ platform.Adapter = (*Adapter)(nil)

// Run sends the script to h, step by step while ctx lasts. It returns the context's error
// once ctx ends, or an error for a step that does not hold exactly one message.
func (a *Adapter) Run(ctx context.Context, h platform.Host) error {
	if !a.Hang {
		for i, s := range a.Script {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := a.send(h, s); err != nil {
				return fmt.Errorf("fake: step %d: %w", i, err)
			}
		}
	}
	<-ctx.Done()
	return ctx.Err()
}

func (a *Adapter) send(h platform.Host, s Step) error {
	set := 0
	for _, isSet := range []bool{s.Status != nil, s.Snapshot != nil, s.Update != nil, s.States != nil} {
		if isSet {
			set++
		}
	}
	if set != 1 {
		return fmt.Errorf("%d messages, want 1", set)
	}
	switch {
	case s.Status != nil:
		h.Status(*s.Status)
	case s.Snapshot != nil:
		a.keep(h.Directory(*s.Snapshot))
	case s.States != nil:
		a.keep(h.States(*s.States))
	default:
		a.keep(h.Changed(*s.Update))
	}
	return nil
}

func (a *Adapter) keep(ack platform.Ack) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.acks = append(a.acks, ack)
}

// Acks returns the host's answers to the snapshots, updates and state updates sent so far,
// in order.
func (a *Adapter) Acks() []platform.Ack {
	a.mu.Lock()
	defer a.mu.Unlock()
	return append([]platform.Ack(nil), a.acks...)
}

// Hostile returns scripts of an adapter that errs or lies, by name, built on b (a valid
// snapshot with at least one resource). The core must stay safe with each: refuse, ask
// for a snapshot, or leave the resource out.
func Hostile(b platform.Snapshot) map[string][]Step {
	next := b.Started.Add(time.Second)
	first := b.Resources[0]
	snap := func(s platform.Snapshot) Step { return Step{Snapshot: &s} }
	upd := func(u platform.Update) Step { return Step{Update: &u} }
	with := func(resources ...platform.Resource) platform.Snapshot {
		s := b
		s.Resources = resources
		return s
	}
	renewed := first
	renewed.Identity += "-new"
	twin := first
	twin.ID += "_twin"
	noTime := b
	noTime.Started = time.Time{}
	return map[string][]Step{
		"gap":       {snap(b), upd(platform.Update{From: b.Rev + 1, To: b.Rev + 2, Started: next})},
		"twice":     {snap(b), snap(b)},
		"swapped":   {snap(b), upd(platform.Update{From: b.Rev + 1, To: b.Rev + 2, Started: next}), upd(platform.Update{From: b.Rev, To: b.Rev + 1, Started: next})},
		"step back": {snap(b), upd(platform.Update{From: b.Rev, To: b.Rev, Started: next})},
		"oversized": {snap(with(make([]platform.Resource, platform.MaxResources+1)...))},
		"garbage": {snap(with(
			platform.Resource{ID: "bad id", Identity: "g1", Category: first.Category},
			platform.Resource{ID: "bad.identity", Identity: "g 2", Category: first.Category},
			platform.Resource{ID: "bad.category", Identity: "g3", Category: "toaster"},
			platform.Resource{ID: "bad.area", Identity: "g4", Category: first.Category, Areas: []string{"nowhere"}},
			platform.Resource{ID: "bad.name", Identity: "g5", Category: first.Category, Name: "\xff"},
		))},
		"duplicate id":       {snap(with(first, first))},
		"duplicate identity": {snap(with(first, twin))},
		"no time":            {snap(noTime)},
		"identity changes":   {snap(b), upd(platform.Update{From: b.Rev, To: b.Rev + 1, Started: next, Changed: []platform.Resource{renewed}})},
	}
}
