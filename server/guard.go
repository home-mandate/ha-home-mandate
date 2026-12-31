// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"runtime/debug"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// adapterGrace is how long a call into the adapter may still take after its context, or the
// adapter, has ended: enough for an answer that says what became of it.
const adapterGrace = time.Second

const (
	// maxLeftBehind is how many calls the adapter may leave without an answer after the core
	// stopped waiting for them, before the core starts no more. Calls still waited for do
	// not count: at most this many plus those under way at that moment are left behind. A
	// home has a handful under way at once.
	maxLeftBehind = 32
	// clearReserve is how many more may be left behind by calls that take something away
	// from people: buttons that no longer do anything should go also when nothing else does.
	clearReserve = 32
	// callClear names the calls clearReserve is for.
	callClear = "clear"
	// maxFailureShown bounds what the log shows of an error or a panic of the adapter.
	maxFailureShown = 200
)

var (
	// errAdapterGone: the adapter ended and a call into it did not return in time.
	errAdapterGone = errors.New("the platform's adapter does not answer")
	// errNotCalled: the call was not made, because the adapter has ended or leaves too many
	// calls without an answer.
	errNotCalled = fmt.Errorf("%w: not called", errAdapterGone)
	// errNoReturn: a call into the adapter ended its goroutine.
	errNoReturn = errors.New("the platform's adapter did not return")
	// errNotDone: a command ended otherwise than done; its result says how.
	errNotDone = errors.New("the command was not done")
	// errNoNotifier: the platform delivers no messages.
	errNoNotifier = fmt.Errorf("the platform has no notifications: %w", platform.ErrUnreachableChannel)
)

// guard bounds the calls of the core into one adapter that ask the platform: a call's context ends with the
// caller's and with gone, and at most adapterGrace later the caller goes on without an
// answer. So an adapter that hangs holds no goroutine that uses the database beyond the
// stop. Once gone has ended, or while maxLeftBehind calls left behind have not returned, no
// new call is made. An adapter that keeps to the contract is not changed by it, except that
// its errors are given on fit for the log (adapterError).
//
// Not bounded are the calls the contract wants answered at once, without the platform:
// Parts.SignIn and Parts.Page, SignIn.SignInURL, ChannelDirectory.CheckChannel and
// Frontend.RequestUser.
type guard struct {
	gone   context.Context
	logger *slog.Logger

	mu sync.Mutex
	// left counts the calls left behind that have not returned; full: the log said that
	// there are too many.
	left int
	full bool
}

func newGuard(gone context.Context, logger *slog.Logger) *guard {
	return &guard{gone: gone, logger: logger}
}

// parts returns p with every call that asks the platform bounded.
func (g *guard) parts(p platform.Parts) platform.Parts {
	p.Executor = guardedExecutor{p.Executor, g}
	p.Identity = guardedIdentity{p.Identity, g}
	if p.Notifier != nil {
		p.Notifier = guardedNotifier{p.Notifier, g}
	}
	if p.Board != nil {
		p.Board = guardedBoard{p.Board, g}
	}
	if p.Channels != nil {
		p.Channels = guardedChannels{p.Channels, g}
	}
	if signIn := p.SignIn; signIn != nil {
		p.SignIn = func(callback string) (platform.SignIn, error) {
			s, err := signIn(callback)
			if err != nil {
				return nil, fitForLog(err)
			}
			return guardedSignIn{s, g}, nil
		}
	}
	return p
}

// admit tells whether the call name may be made: nil, or why not. Nothing of a refused call
// reaches the adapter.
func (g *guard) admit(name string) error {
	if g.gone.Err() != nil {
		return errNotCalled
	}
	limit := maxLeftBehind
	if name == callClear {
		limit += clearReserve
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.left < limit {
		return nil
	}
	if !g.full {
		g.full = true
		g.logger.Error("the platform's adapter leaves calls without an answer; those under way go on, new ones are refused until fewer are left", "left", g.left, "limit", maxLeftBehind)
	}
	return errNotCalled
}

// answer is what a call into the adapter returned.
type answer[T any] struct {
	value    T
	err      error
	returned bool
	panicked any
}

// pending is a call into the adapter under way.
type pending[T any] struct {
	g    *guard
	name string
	out  chan answer[T] // buffered: takes the one answer
	left bool           // the caller went on without the answer; guarded by g.mu
}

// within calls call, named name in the log, and returns its answer, or errAdapterGone once
// ctx or gone and then adapterGrace have passed. A panic of call goes on in the caller's
// goroutine; the log has its stack.
func within[T any](ctx context.Context, g *guard, name string, call func(ctx context.Context) (T, error)) (T, error) {
	var none T
	if err := g.admit(name); err != nil {
		return none, err
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	defer context.AfterFunc(g.gone, cancel)()
	p := &pending[T]{g: g, name: name, out: make(chan answer[T], 1)}
	go p.run(ctx, call)
	select {
	case a := <-p.out:
		return a.take()
	case <-ctx.Done():
	}
	grace := time.NewTimer(adapterGrace)
	defer grace.Stop()
	select {
	case a := <-p.out:
		return a.take()
	case <-grace.C:
	}
	if a, ok := p.leave(); ok {
		return a.take()
	}
	return none, errAdapterGone
}

// run makes the call and hands over its answer.
func (p *pending[T]) run(ctx context.Context, call func(ctx context.Context) (T, error)) {
	var a answer[T]
	defer func() {
		if !a.returned {
			if a.panicked = recover(); a.panicked != nil {
				p.g.logger.Error("the platform's adapter panicked", "call", p.name, "panic", shownFailure(a.panicked), "stack", string(debug.Stack()))
			}
		}
		p.deliver(a)
	}()
	a.value, a.err = call(ctx)
	a.returned = true
}

// deliver gives a to the caller, or logs how a call that was left behind ended.
func (p *pending[T]) deliver(a answer[T]) {
	p.g.mu.Lock()
	left := p.left
	if left {
		p.g.left--
		p.g.full = p.g.full && p.g.left >= maxLeftBehind
	} else {
		p.out <- a
	}
	p.g.mu.Unlock()
	if !left || a.panicked != nil { // a panic is in the log already
		return
	}
	if !a.returned {
		a.err = errNoReturn
	}
	if a.err != nil {
		p.g.logger.Warn("a call into the platform's adapter failed after the gateway stopped waiting for it", "call", p.name, "error", shownFailure(a.err))
	}
}

// leave leaves the call behind, unless its answer came just now.
func (p *pending[T]) leave() (answer[T], bool) {
	p.g.mu.Lock()
	defer p.g.mu.Unlock()
	select {
	case a := <-p.out:
		return a, true
	default:
	}
	p.left = true
	p.g.left++
	return answer[T]{}, false
}

// shownFailure is an error or a panic of the adapter, fit for the log.
func shownFailure(failure any) string {
	return untrusted.Clean(fmt.Sprint(failure), maxFailureShown)
}

// adapterError is an error of the adapter with a text fit for the log, so that nobody who
// logs it has to think of where it came from.
type adapterError struct {
	shown string
	err   error
}

func (e *adapterError) Error() string { return e.shown }
func (e *adapterError) Unwrap() error { return e.err }

// fitForLog returns err, which the adapter gave, as an adapterError; nil stays nil.
func fitForLog(err error) error {
	if err == nil {
		return nil
	}
	return &adapterError{shown: shownFailure(err), err: err}
}

// take returns the answer to the caller; what the adapter says of a failure comes out fit
// for the log, also in a panic.
func (a answer[T]) take() (T, error) {
	switch {
	case a.panicked != nil:
		panic(shownFailure(a.panicked))
	case !a.returned:
		return a.value, errNoReturn
	}
	return a.value, fitForLog(a.err)
}

// withinErr is within for a call that returns only an error.
func withinErr(ctx context.Context, g *guard, name string, call func(ctx context.Context) error) error {
	_, err := within(ctx, g, name, func(ctx context.Context) (struct{}, error) { return struct{}{}, call(ctx) })
	return err
}

type guardedExecutor struct {
	platform.Executor
	g *guard
}

// Execute counts a missing answer as unknown: the command may have been sent. One that was
// never handed to the adapter was not.
func (e guardedExecutor) Execute(ctx context.Context, c platform.Command) platform.Result {
	r, err := within(ctx, e.g, "execute", func(ctx context.Context) (platform.Result, error) {
		r := e.Executor.Execute(ctx, c)
		if r.Outcome != platform.OutcomeDone { // for the log, should nobody wait any more
			return r, fmt.Errorf("%w: %s", errNotDone, r.Outcome)
		}
		return r, nil
	})
	switch {
	case err == nil, errors.Is(err, errNotDone):
		return r
	case errors.Is(err, errNotCalled):
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: err.Error()}
	}
	return platform.Result{Outcome: platform.OutcomeUnknown, Detail: err.Error()}
}

type guardedIdentity struct {
	platform.Identity
	g *guard
}

func (i guardedIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	return within(ctx, i.g, "persons", i.Identity.Persons)
}

func (i guardedIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	return within(ctx, i.g, "household persons", i.Identity.HouseholdPersons)
}

type guardedNotifier struct {
	platform.Notifier
	g *guard
}

func (n guardedNotifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	return withinErr(ctx, n.g, "send", func(ctx context.Context) error { return n.Notifier.Send(ctx, ch, m) })
}

func (n guardedNotifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return withinErr(ctx, n.g, callClear, func(ctx context.Context) error { return n.Notifier.Clear(ctx, ch, key) })
}

type guardedBoard struct {
	platform.Board
	g *guard
}

func (b guardedBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	return withinErr(ctx, b.g, "ring", func(ctx context.Context) error { return b.Board.Ring(ctx, key, m) })
}

func (b guardedBoard) Clear(ctx context.Context, key string) error {
	return withinErr(ctx, b.g, callClear, func(ctx context.Context) error { return b.Board.Clear(ctx, key) })
}

func (b guardedBoard) Leftovers(ctx context.Context) ([]string, error) {
	return within(ctx, b.g, "leftovers", b.Board.Leftovers)
}

type guardedChannels struct {
	platform.ChannelDirectory
	g *guard
}

func (d guardedChannels) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return within(ctx, d.g, "channels", func(ctx context.Context) ([]platform.ChannelCandidate, error) {
		return d.ChannelDirectory.Channels(ctx, household)
	})
}

// CheckChannel is not bounded (guard); only its error is made fit for the log.
func (d guardedChannels) CheckChannel(ch platform.Channel) error {
	return fitForLog(d.ChannelDirectory.CheckChannel(ch))
}

func (d guardedChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	return within(ctx, d.g, "resolve", func(ctx context.Context) ([]platform.ChannelStatus, error) {
		return d.ChannelDirectory.Resolve(ctx, chs)
	})
}

type guardedSignIn struct {
	platform.SignIn
	g *guard
}

func (s guardedSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	return within(ctx, s.g, "sign in", func(ctx context.Context) (platform.Person, error) { return s.SignIn.Complete(ctx, code) })
}

// noNotifier is the notifier of a platform without notifications: no message arrives, and
// there is none to remove.
type noNotifier struct{}

func (noNotifier) Send(context.Context, platform.Channel, platform.Message) error {
	return errNoNotifier
}
func (noNotifier) Clear(context.Context, platform.Channel, string) error { return nil }
