// SPDX-License-Identifier: AGPL-3.0-or-later

// Package fake is an adapter for tests: a whole platform.Adapter without a platform. It
// offers the parts a test gives it, sends a script of messages to the core and then what
// the test tells it (Send): the household and its own account, a connection that goes and
// comes back (Goes, Connects), answers, changes of the channels; End ends it, also as one
// whose credentials the platform refuses. It can be hostile on purpose (Hostile,
// HostileStates, HostileHomes), and JSON and AdapterJSON pass every message through JSON on
// the way, as the wire to an adapter in another process will. Executor carries out commands
// from a script; HostileExecutors and HostileResults break the command contract. Notifier
// and Board deliver messages and record them, Press and Dismiss report a person's answer to
// an inbox. Channels, Identity, SignIn and Frontend are the other parts. HostileNotifiers,
// HostileBoards, HostileChannels, HostileIdentities and HostileSignIns are parts that fail,
// hang or lie, HostileAnswers and HostileDismissals what must not count.
package fake

import (
	"context"
	"fmt"
	"sync"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Step is one message of a script: exactly one of its fields is set.
type Step struct {
	Status   *platform.Status
	Snapshot *platform.Snapshot
	Update   *platform.Update
	States   *platform.StateUpdate
	Home     *platform.Home
	Account  *platform.Account
	// Channels says that the channels changed (ChannelsChanged).
	Channels  bool
	Answer    *platform.Answer
	Dismissal *platform.Dismissal
}

// Adapter is a whole adapter without a platform: it offers Offers, sends Script to the
// host in order and then what the test tells it (Send, End), until its context ends. With
// Hang it sends nothing of the script and only waits, as an adapter whose platform does
// not answer. Set the fields before Run.
type Adapter struct {
	// ID is the adapter's name; empty means DefaultAdapter.
	ID string
	// Offers are the parts it returns.
	Offers platform.Parts
	Script []Step
	Hang   bool
	// Stuck, if set, keeps Run from returning until it is closed, also after its context
	// ended.
	Stuck <-chan struct{}

	mu      sync.Mutex
	acks    []platform.Ack
	host    platform.Host
	end     chan error
	running chan struct{} // closed once Run has a host
}

var _ platform.Adapter = (*Adapter)(nil)

// Name returns ID, or DefaultAdapter.
func (a *Adapter) Name() string {
	if a.ID == "" {
		return DefaultAdapter
	}
	return a.ID
}

// Parts returns Offers.
func (a *Adapter) Parts() platform.Parts { return a.Offers }

// Run sends the script to h, step by step while ctx lasts, and then waits. It returns the
// context's error once ctx ends, what End gave it, or an error for a step that does not
// hold exactly one message.
func (a *Adapter) Run(ctx context.Context, h platform.Host) error {
	defer func() {
		if a.Stuck != nil {
			<-a.Stuck
		}
	}()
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
	ended, running := a.live()
	a.mu.Lock()
	a.host = h
	a.mu.Unlock()
	close(running)
	select {
	case err := <-ended:
		return err
	case <-ctx.Done():
		return ctx.Err()
	}
}

// live returns the channels between Run and Send or End, made by whoever comes first.
func (a *Adapter) live() (end chan error, running chan struct{}) {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.end == nil {
		a.end, a.running = make(chan error, 1), make(chan struct{})
	}
	return a.end, a.running
}

// Send sends steps to the host of Run from the caller's goroutine, once Run has sent its
// script; it returns ctx's error if that ends first. It also sends after Run returned, as
// an adapter that does not stop.
func (a *Adapter) Send(ctx context.Context, steps ...Step) error {
	_, running := a.live()
	select {
	case <-running:
	case <-ctx.Done():
		return ctx.Err()
	}
	a.mu.Lock()
	h := a.host
	a.mu.Unlock()
	for i, s := range steps {
		if err := a.send(h, s); err != nil {
			return fmt.Errorf("fake: step %d: %w", i, err)
		}
	}
	return nil
}

// End makes Run return err once it sent its script, e.g. Refused().
func (a *Adapter) End(err error) {
	end, _ := a.live()
	select {
	case end <- err:
	default: // it ends already
	}
}

// Refused is the error of an adapter whose platform refuses the gateway's credentials.
func Refused() error {
	return fmt.Errorf("fake: the platform says no: %w", platform.ErrCredentialsRefused)
}

// Connects returns the messages of a connection that comes up, as an adapter sends them:
// it is confirmed, then the household, the gateway's own account and the directory follow.
// Revision s.Rev must be above that of the connection before.
func Connects(s platform.Snapshot, h platform.Home, own platform.Account) []Step {
	return []Step{{Status: &platform.Status{Connected: true, Behind: s.Rev, Missed: s.Rev}}, {Home: &h}, {Account: &own}, {Snapshot: &s}}
}

// Goes returns the message of a connection that is lost, a change of revision rev.
func Goes(rev uint64) Step {
	return Step{Status: &platform.Status{Behind: rev, Missed: rev}}
}

func (s Step) messages() (n int) {
	for _, set := range []bool{s.Status != nil, s.Snapshot != nil, s.Update != nil, s.States != nil,
		s.Home != nil, s.Account != nil, s.Channels, s.Answer != nil, s.Dismissal != nil} {
		if set {
			n++
		}
	}
	return n
}

func (a *Adapter) send(h platform.Host, s Step) error {
	if n := s.messages(); n != 1 {
		return fmt.Errorf("%d messages, want 1", n)
	}
	switch {
	case s.Status != nil:
		h.Status(*s.Status)
	case s.Snapshot != nil:
		a.keep(h.Directory(*s.Snapshot))
	case s.States != nil:
		a.keep(h.States(*s.States))
	case s.Home != nil:
		h.Home(*s.Home)
	case s.Account != nil:
		h.Account(*s.Account)
	case s.Channels:
		h.ChannelsChanged()
	case s.Answer != nil:
		h.Answered(*s.Answer)
	case s.Dismissal != nil:
		h.Dismissed(*s.Dismissal)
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

// DirectoryOnly returns a host for a test of the directory alone: it hands the directory
// to h and drops every other message.
func DirectoryOnly(h platform.DirectoryHost) platform.Host { return directoryOnly{h} }

type directoryOnly struct{ platform.DirectoryHost }

func (directoryOnly) Home(platform.Home)           {}
func (directoryOnly) Account(platform.Account)     {}
func (directoryOnly) ChannelsChanged()             {}
func (directoryOnly) Answered(platform.Answer)     {}
func (directoryOnly) Dismissed(platform.Dismissal) {}
