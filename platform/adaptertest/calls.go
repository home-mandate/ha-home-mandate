// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"fmt"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The calls of the checks into the adapter. None of them may keep a check for ever: an
// adapter that hangs is named with the call it hangs in.

// left is limit, or less if the check has less time left.
func (e *env) left(limit time.Duration) time.Duration { return min(limit, time.Until(e.end)) }

// answer runs fn with a context that ends after limit, and waits for it a little longer.
// late says what is wrong if fn did not return before its context ended.
func answer(limit time.Duration, fn func(context.Context) error) (late string, err error) {
	ctx, cancel := context.WithTimeout(context.Background(), limit)
	defer cancel()
	returned := make(chan error, 1)
	go func() { returned <- fn(ctx) }()
	hard := time.NewTimer(limit + prompt)
	defer hard.Stop()
	select {
	case err := <-returned:
		if ctx.Err() != nil {
			return fmt.Sprintf("did not return within %v, only when its context ended: %v", limit, err), err
		}
		return "", err
	case <-hard.C:
		return fmt.Sprintf("did not return within %v, %v after its context ended", limit+prompt, prompt), context.DeadlineExceeded
	}
}

// call makes the call what of the adapter and returns its error. One that does not return in
// time ends the check, also if it returns an error the check expects. What fn sets may be
// read only after call returned.
func (e *env) call(what string, fn func(context.Context) error) error {
	e.Helper()
	late, err := answer(e.left(callTime), fn)
	if late != "" {
		e.Fatalf("%s %s", what, late)
	}
	return err
}

// ask makes the call what of the adapter, which takes no context, and returns its answer.
func ask[T any](e *env, what string, fn func() T) T {
	e.Helper()
	var got T
	_ = e.call(what, func(context.Context) error { got = fn(); return nil })
	return got
}

// get makes the call what of the adapter and returns its answer.
func get[T any](e *env, what string, fn func(context.Context) (T, error)) (T, error) {
	e.Helper()
	var got T
	err := e.call(what, func(ctx context.Context) (err error) { got, err = fn(ctx); return err })
	return got, err
}

// name and offers are Name and Parts of the adapter.
func (e *env) name() string           { e.Helper(); return ask(e, "Name", e.Adapter.Name) }
func (e *env) offers() platform.Parts { e.Helper(); return ask(e, "Parts", e.Adapter.Parts) }

func (e *env) sendTo(ch platform.Channel, m platform.Message) error {
	e.Helper()
	return e.call("Notifier.Send", func(ctx context.Context) error { return e.parts.Notifier.Send(ctx, ch, m) })
}

func (e *env) clear(ch platform.Channel, key string) error {
	e.Helper()
	return e.call("Notifier.Clear", func(ctx context.Context) error { return e.parts.Notifier.Clear(ctx, ch, key) })
}

func (e *env) ring(key string, m platform.Message) error {
	e.Helper()
	return e.call("Board.Ring", func(ctx context.Context) error { return e.parts.Board.Ring(ctx, key, m) })
}

func (e *env) checkChannel(ch platform.Channel) error {
	e.Helper()
	return e.call("Channels.CheckChannel", func(context.Context) error { return e.parts.Channels.CheckChannel(ch) })
}

func (e *env) resolve(asked []platform.Channel) ([]platform.ChannelStatus, error) {
	e.Helper()
	return get(e, "Channels.Resolve", func(ctx context.Context) ([]platform.ChannelStatus, error) {
		return e.parts.Channels.Resolve(ctx, asked)
	})
}

func (e *env) candidates(household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	e.Helper()
	return get(e, "Channels.Channels", func(ctx context.Context) ([]platform.ChannelCandidate, error) {
		return e.parts.Channels.Channels(ctx, household)
	})
}

func (e *env) household() ([]platform.HouseholdPerson, error) {
	e.Helper()
	return get(e, "Identity.HouseholdPersons", e.parts.Identity.HouseholdPersons)
}

func (e *env) signIn(callback string) (platform.SignIn, error) {
	e.Helper()
	return get(e, "SignIn", func(context.Context) (platform.SignIn, error) { return e.parts.SignIn(callback) })
}

func (e *env) signInURL(s platform.SignIn, state string) string {
	e.Helper()
	return ask(e, "SignIn.SignInURL", func() string { return s.SignInURL(state) })
}

func (e *env) complete(s platform.SignIn, code string) (platform.Person, error) {
	e.Helper()
	return get(e, "SignIn.Complete", func(ctx context.Context) (platform.Person, error) { return s.Complete(ctx, code) })
}

// user is the user a request naming subjects is of, if the frontend f finds one.
func (e *env) user(f platform.Frontend, subjects ...string) (subject string, ok bool) {
	e.Helper()
	r := e.Request(subjects...)
	_ = e.call("Frontend.RequestUser", func(context.Context) error { subject, ok = f.RequestUser(r); return nil })
	return subject, ok
}
