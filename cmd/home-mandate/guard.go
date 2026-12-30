// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// adapterGrace is how long a call into the adapter may still take after its context, or the
// adapter, has ended: enough for an answer that says what became of it.
const adapterGrace = time.Second

var (
	// errAdapterGone: the adapter ended and a call into it did not return in time.
	errAdapterGone = errors.New("the platform's adapter does not answer")
	// errNoReturn: a call into the adapter ended its goroutine.
	errNoReturn = errors.New("the platform's adapter did not return")
	// errNoNotifier: the platform delivers no messages.
	errNoNotifier = fmt.Errorf("the platform has no notifications: %w", platform.ErrUnreachableChannel)
)

// guarded returns the parts with every call into the adapter bounded: its context ends with
// the caller's and with gone, and at most adapterGrace later the caller goes on without an
// answer. So an adapter that hangs holds no goroutine that uses the database beyond the
// stop. An adapter that keeps to the contract is not changed by it.
func guarded(p platform.Parts, gone context.Context) platform.Parts {
	p.Executor = guardedExecutor{p.Executor, gone}
	p.Identity = guardedIdentity{p.Identity, gone}
	if p.Notifier != nil {
		p.Notifier = guardedNotifier{p.Notifier, gone}
	}
	if p.Board != nil {
		p.Board = guardedBoard{p.Board, gone}
	}
	if p.Channels != nil {
		p.Channels = guardedChannels{p.Channels, gone}
	}
	if signIn := p.SignIn; signIn != nil {
		p.SignIn = func(callback string) (platform.SignIn, error) {
			s, err := signIn(callback)
			if err != nil {
				return nil, err
			}
			return guardedSignIn{s, gone}, nil
		}
	}
	return p
}

// answer is what a call into the adapter returned.
type answer[T any] struct {
	value    T
	err      error
	returned bool
	panicked any
}

// within calls call and returns its answer, or errAdapterGone once ctx or gone and then
// adapterGrace have passed. A panic of call goes on in the caller's goroutine.
func within[T any](ctx, gone context.Context, call func(ctx context.Context) (T, error)) (T, error) {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(gone, cancel)()
	out := make(chan answer[T], 1)
	go func() {
		var a answer[T]
		defer func() {
			if !a.returned {
				a.panicked = recover()
			}
			out <- a
		}()
		a.value, a.err = call(ctx)
		a.returned = true
	}()
	select {
	case a := <-out:
		return a.take()
	case <-ctx.Done():
	}
	grace := time.NewTimer(adapterGrace)
	defer grace.Stop()
	select {
	case a := <-out:
		return a.take()
	case <-grace.C:
		var none T
		return none, errAdapterGone
	}
}

func (a answer[T]) take() (T, error) {
	switch {
	case a.panicked != nil:
		panic(a.panicked)
	case !a.returned:
		return a.value, errNoReturn
	}
	return a.value, a.err
}

// withinErr is within for a call that returns only an error.
func withinErr(ctx, gone context.Context, call func(ctx context.Context) error) error {
	_, err := within(ctx, gone, func(ctx context.Context) (struct{}, error) { return struct{}{}, call(ctx) })
	return err
}

type guardedExecutor struct {
	e    platform.Executor
	gone context.Context
}

// Execute counts a missing answer as unknown: the command may have been sent.
func (g guardedExecutor) Execute(ctx context.Context, c platform.Command) platform.Result {
	r, err := within(ctx, g.gone, func(ctx context.Context) (platform.Result, error) { return g.e.Execute(ctx, c), nil })
	if err != nil {
		return platform.Result{Outcome: platform.OutcomeUnknown, Detail: err.Error()}
	}
	return r
}

type guardedIdentity struct {
	i    platform.Identity
	gone context.Context
}

func (g guardedIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	return within(ctx, g.gone, g.i.Persons)
}

func (g guardedIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	return within(ctx, g.gone, g.i.HouseholdPersons)
}

type guardedNotifier struct {
	n    platform.Notifier
	gone context.Context
}

func (g guardedNotifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	return withinErr(ctx, g.gone, func(ctx context.Context) error { return g.n.Send(ctx, ch, m) })
}

func (g guardedNotifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return withinErr(ctx, g.gone, func(ctx context.Context) error { return g.n.Clear(ctx, ch, key) })
}

type guardedBoard struct {
	b    platform.Board
	gone context.Context
}

func (g guardedBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	return withinErr(ctx, g.gone, func(ctx context.Context) error { return g.b.Ring(ctx, key, m) })
}

func (g guardedBoard) Clear(ctx context.Context, key string) error {
	return withinErr(ctx, g.gone, func(ctx context.Context) error { return g.b.Clear(ctx, key) })
}

func (g guardedBoard) Leftovers(ctx context.Context) ([]string, error) {
	return within(ctx, g.gone, g.b.Leftovers)
}

type guardedChannels struct {
	platform.ChannelDirectory
	gone context.Context
}

func (g guardedChannels) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return within(ctx, g.gone, func(ctx context.Context) ([]platform.ChannelCandidate, error) {
		return g.ChannelDirectory.Channels(ctx, household)
	})
}

func (g guardedChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	return within(ctx, g.gone, func(ctx context.Context) ([]platform.ChannelStatus, error) {
		return g.ChannelDirectory.Resolve(ctx, chs)
	})
}

type guardedSignIn struct {
	platform.SignIn
	gone context.Context
}

func (g guardedSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	return within(ctx, g.gone, func(ctx context.Context) (platform.Person, error) { return g.SignIn.Complete(ctx, code) })
}

// noNotifier is the notifier of a platform without notifications: no message arrives, and
// there is none to remove.
type noNotifier struct{}

func (noNotifier) Send(context.Context, platform.Channel, platform.Message) error {
	return errNoNotifier
}
func (noNotifier) Clear(context.Context, platform.Channel, string) error { return nil }
