// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"runtime"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// hangs is every part of an adapter that answers only when release is closed, whatever
// its context says.
type hangs struct{ release <-chan struct{} }

func (h hangs) Execute(context.Context, platform.Command) platform.Result {
	<-h.release
	return platform.Result{Outcome: platform.OutcomeDone}
}
func (h hangs) Persons(context.Context) ([]platform.Person, error) { <-h.release; return nil, nil }
func (h hangs) HouseholdPersons(context.Context) ([]platform.HouseholdPerson, error) {
	<-h.release
	return nil, nil
}
func (h hangs) Send(context.Context, platform.Channel, platform.Message) error {
	<-h.release
	return nil
}
func (h hangs) Clear(context.Context, platform.Channel, string) error { <-h.release; return nil }
func (h hangs) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	<-h.release
	return nil, nil
}
func (h hangs) CheckChannel(platform.Channel) error { return nil }
func (h hangs) Resolve(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
	<-h.release
	return nil, nil
}
func (h hangs) SignInURL(string) string { return "" }
func (h hangs) Complete(context.Context, string) (platform.Person, error) {
	<-h.release
	return platform.Person{}, nil
}

type hangingBoard struct{ hangs }

func (h hangingBoard) Ring(context.Context, string, platform.Message) error { <-h.release; return nil }
func (h hangingBoard) Clear(context.Context, string) error                  { <-h.release; return nil }
func (h hangingBoard) Leftovers(context.Context) ([]string, error)          { <-h.release; return nil, nil }

func hangingParts(release <-chan struct{}) platform.Parts {
	h := hangs{release}
	return platform.Parts{Executor: h, Identity: h, Notifier: h, Board: hangingBoard{h}, Channels: h,
		SignIn: func(string) (platform.SignIn, error) { return h, nil }}
}

// everyCall are the calls of the core into the parts, by name.
func everyCall(t *testing.T, p platform.Parts) map[string]func(context.Context) error {
	t.Helper()
	signIn, err := p.SignIn("/callback")
	if err != nil {
		t.Fatal(err)
	}
	ch := platform.Channel{}
	return map[string]func(context.Context) error{
		"execute": func(ctx context.Context) error {
			if r := p.Executor.Execute(ctx, platform.Command{}); r.Outcome != platform.OutcomeDone {
				return errors.New(string(r.Outcome) + ": " + r.Detail)
			}
			return nil
		},
		"persons":   func(ctx context.Context) error { _, err := p.Identity.Persons(ctx); return err },
		"household": func(ctx context.Context) error { _, err := p.Identity.HouseholdPersons(ctx); return err },
		"send":      func(ctx context.Context) error { return p.Notifier.Send(ctx, ch, platform.Message{}) },
		"clear":     func(ctx context.Context) error { return p.Notifier.Clear(ctx, ch, "k") },
		"ring":      func(ctx context.Context) error { return p.Board.Ring(ctx, "k", platform.Message{}) },
		"unring":    func(ctx context.Context) error { return p.Board.Clear(ctx, "k") },
		"leftovers": func(ctx context.Context) error { _, err := p.Board.Leftovers(ctx); return err },
		"channels":  func(ctx context.Context) error { _, err := p.Channels.Channels(ctx, nil); return err },
		"resolve":   func(ctx context.Context) error { _, err := p.Channels.Resolve(ctx, nil); return err },
		"sign in":   func(ctx context.Context) error { _, err := signIn.Complete(ctx, "c"); return err },
	}
}

// No call into an adapter that does not answer lasts longer than adapterGrace after its
// context, or the adapter, has ended.
func TestNoCallOutlastsAnAdapterThatHangs(t *testing.T) {
	for _, end := range []string{"the call", "the adapter"} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			gone, stop := context.WithCancel(context.Background())
			defer stop()
			for name, call := range everyCall(t, guarded(hangingParts(release), gone)) {
				ctx, cancel := context.WithCancel(context.Background())
				if end == "the adapter" {
					stop()
				} else {
					time.AfterFunc(time.Minute, cancel)
				}
				start := time.Now()
				err := call(ctx)
				took := time.Since(start)
				want := adapterGrace
				if end == "the call" {
					want += time.Minute
				}
				if err == nil || took != want {
					t.Errorf("%s, end of %s: %v after %v, want an error after %v", name, end, err, took, want)
				}
				cancel()
			}
			close(release)
		})
	}
}

// An execution without an answer may have reached the platform: its outcome is unknown.
func TestAnExecutionWithoutAnAnswerIsUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		gone, stop := context.WithCancel(context.Background())
		p := guarded(hangingParts(release), gone)
		stop()
		if r := p.Executor.Execute(context.Background(), platform.Command{}); r.Outcome != platform.OutcomeUnknown {
			t.Errorf("result %+v", r)
		}
	})
}

// An adapter that keeps to the contract is not changed: its answers come through, also
// the one it gives because the call ended.
func TestAnswersOfTheAdapterComeThrough(t *testing.T) {
	released := make(chan struct{})
	close(released)
	for name, call := range everyCall(t, guarded(hangingParts(released), context.Background())) {
		if err := call(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		own := errors.New("ended")
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := within(ctx, context.Background(), func(ctx context.Context) (int, error) {
			<-ctx.Done()
			time.Sleep(adapterGrace / 2)
			return 0, own
		})
		if !errors.Is(err, own) {
			t.Errorf("error %v, want the adapter's own", err)
		}
	})
}

// A panic of the adapter reaches whoever called it, as without the guard, and a call that
// ended its goroutine is an error.
func TestAPanicOfTheAdapterReachesTheCaller(t *testing.T) {
	func() {
		defer func() {
			if got := recover(); got != "boom" {
				t.Errorf("recovered %v", got)
			}
		}()
		_ = withinErr(t.Context(), context.Background(), func(context.Context) error { panic("boom") })
	}()
	if err := withinErr(t.Context(), context.Background(), func(context.Context) error { runtime.Goexit(); return nil }); !errors.Is(err, errNoReturn) {
		t.Errorf("error %v", err)
	}
}

// Parts the platform does not have stay absent; a sign-in that cannot be made stays an
// error.
func TestAbsentPartsStayAbsent(t *testing.T) {
	p := guarded(platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil)}, context.Background())
	if p.Notifier != nil || p.Board != nil || p.Channels != nil || p.SignIn != nil || p.Frontend != nil || p.Page != nil {
		t.Errorf("parts %+v", p)
	}
	broken := errors.New("no")
	p = guarded(platform.Parts{SignIn: func(string) (platform.SignIn, error) { return nil, broken }}, context.Background())
	if s, err := p.SignIn("/c"); s != nil || !errors.Is(err, broken) {
		t.Errorf("sign-in %v, %v", s, err)
	}
	if err := (noNotifier{}).Send(t.Context(), platform.Channel{}, platform.Message{}); !errors.Is(err, platform.ErrUnreachableChannel) {
		t.Errorf("send without notifications: %v", err)
	}
	if err := (noNotifier{}).Clear(t.Context(), platform.Channel{}, "k"); err != nil {
		t.Errorf("clear without notifications: %v", err)
	}
}
