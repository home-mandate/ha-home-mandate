// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"maps"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// testAdapter is the name of the adapter in the tests: the one the stored channels of before
// #238 belong to.
const testAdapter = approval.LegacyAdapter

// carrier carries out the commands an adapter took, as its platform.
type carrier interface {
	carryOut(ctx context.Context, c platform.Command) platform.Result
	Connected() bool
}

// fakeHA is the platform of the harness: it records what it did and answers done, or fails
// as a test says.
type fakeHA struct {
	mu        sync.Mutex
	connected bool
	// fails, if its outcome is set, is the answer to every command; none is recorded then.
	fails platform.Result
	calls []platform.Command
	// onCall runs before each command, outside the lock.
	onCall func()
}

func (f *fakeHA) carryOut(_ context.Context, c platform.Command) platform.Result {
	f.mu.Lock()
	onCall := f.onCall
	f.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.fails.Outcome != "" {
		return f.fails
	}
	c.Params = maps.Clone(c.Params)
	f.calls = append(f.calls, c)
	return platform.Result{Outcome: platform.OutcomeDone}
}

func (f *fakeHA) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeHA) set(fn func(*fakeHA)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// recorded are the commands carried out so far.
func (f *fakeHA) recorded() []platform.Command {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]platform.Command(nil), f.calls...)
}

// How a command fails, as an adapter answers it. The detail is for the log alone: agents
// and the audit log never see it.
var (
	notConnected      = platform.Result{Outcome: platform.OutcomeNotSent, Detail: "secret detail: not connected"}
	refusedByPlatform = platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "secret detail"}
	answerLost        = platform.Result{Outcome: platform.OutcomeUnknown, Detail: "secret detail: disconnected after sending"}
)

// notSent is the answer to a command whose time ended with err before it was sent.
func notSent(err error) platform.Result {
	return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "secret detail: " + err.Error()}
}

// adapter is an adapter in front of c, as strict as the contract: it sends nothing that is no
// valid command, names no device the adapter has under this category and identity, or whose
// time is over.
func (h *harness) adapter(c carrier) Executor { return strictAdapter{h, c} }

type strictAdapter struct {
	h *harness
	carrier
}

func (a strictAdapter) Execute(ctx context.Context, c platform.Command) platform.Result {
	refused := func(why string) platform.Result {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: why}
	}
	if ctx.Err() != nil || !time.Now().Before(c.Deadline) {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "ended before it was sent"}
	}
	if err := platform.CheckCommand(c, coreVocabulary{}, time.Now()); err != nil {
		return refused(err.Error())
	}
	if known, ok := a.h.adapterTarget(c.Target.ID); !ok || known != c.Target {
		return refused("no such device")
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	return a.carryOut(ctx, c)
}

// adapterTarget is the device id as the adapter has it: the catalog's, with the identity a
// test set for the adapter alone (setAdapterIdentity).
func (h *harness) adapterTarget(id string) (platform.Target, bool) {
	h.mu.Lock()
	identity, changed := h.identities[id]
	h.mu.Unlock()
	d, ok := h.catalog.resource(id)
	if !changed {
		identity = d.Identity
	}
	return platform.Target{ID: id, Category: d.Category, Identity: identity}, ok
}

// setAdapterIdentity makes the adapter know id under identity from now on, while the
// catalog keeps what it had: another device under the same ID, as the adapter sees it
// before the core does.
func (h *harness) setAdapterIdentity(id, identity string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.identities == nil {
		h.identities = map[string]string{}
	}
	h.identities[id] = identity
}

// sentOnly tells whether calls are one command: action on the device id of category.
func sentOnly(calls []platform.Command, category, action, id string) bool {
	return len(calls) == 1 && calls[0].Target.Category == category && calls[0].Action == action && calls[0].Target.ID == id
}

// sentParam is the parameter name of c as it was sent: a float64 or a string, nil without one.
func sentParam(c platform.Command, name string) any {
	v, ok := c.Params[name]
	switch {
	case !ok:
		return nil
	case v.Kind == platform.KindNumber:
		return v.Number
	default:
		return v.Text
	}
}
