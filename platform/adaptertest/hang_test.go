// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// waiting is what a call does before it goes on; an error ends the call.
type waiting func(context.Context) error

// hangingCall is a call of an adapter that may hang, and the checks that make it.
type hangingCall struct {
	what    string
	checks  []string
	context bool // the call takes one
	hang    func(b *bad, w waiting)
}

type hangingIdentity struct {
	platform.Identity
	persons, household waiting
}

func (h hangingIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	if err := h.persons(ctx); err != nil {
		return nil, err
	}
	return h.Identity.Persons(ctx)
}

func (h hangingIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	if err := h.household(ctx); err != nil {
		return nil, err
	}
	return h.Identity.HouseholdPersons(ctx)
}

type hangingNotifier struct {
	platform.Notifier
	send, clear waiting
}

func (h hangingNotifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if err := h.send(ctx); err != nil {
		return err
	}
	return h.Notifier.Send(ctx, ch, m)
}

func (h hangingNotifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	if err := h.clear(ctx); err != nil {
		return err
	}
	return h.Notifier.Clear(ctx, ch, key)
}

type hangingBoard struct {
	platform.Board
	ring, clear, leftovers waiting
}

func (h hangingBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	if err := h.ring(ctx); err != nil {
		return err
	}
	return h.Board.Ring(ctx, key, m)
}

func (h hangingBoard) Clear(ctx context.Context, key string) error {
	if err := h.clear(ctx); err != nil {
		return err
	}
	return h.Board.Clear(ctx, key)
}

func (h hangingBoard) Leftovers(ctx context.Context) ([]string, error) {
	if err := h.leftovers(ctx); err != nil {
		return nil, err
	}
	return h.Board.Leftovers(ctx)
}

type hangingChannels struct {
	platform.ChannelDirectory
	list, resolve, check waiting
}

func (h hangingChannels) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	if err := h.list(ctx); err != nil {
		return nil, err
	}
	return h.ChannelDirectory.Channels(ctx, household)
}

func (h hangingChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	if err := h.resolve(ctx); err != nil {
		return nil, err
	}
	return h.ChannelDirectory.Resolve(ctx, chs)
}

func (h hangingChannels) CheckChannel(ch platform.Channel) error {
	if err := h.check(context.Background()); err != nil {
		return err
	}
	return h.ChannelDirectory.CheckChannel(ch)
}

type hangingSignIn struct {
	platform.SignIn
	address, complete waiting
}

func (h hangingSignIn) SignInURL(state string) string {
	_ = h.address(context.Background())
	return h.SignIn.SignInURL(state)
}

func (h hangingSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	if err := h.complete(ctx); err != nil {
		return platform.Person{}, err
	}
	return h.SignIn.Complete(ctx, code)
}

type hangingFrontend struct {
	platform.Frontend
	w waiting
}

func (h hangingFrontend) RequestUser(r *http.Request) (string, bool) {
	_ = h.w(context.Background())
	return h.Frontend.RequestUser(r)
}

func goesOn(context.Context) error { return nil }

// hangingCalls are all calls of the contract but Execute, which has checks of its own.
func hangingCalls() []hangingCall {
	// with is a hanging call of a part.
	with := func(what string, context bool, change func(p *platform.Parts, w waiting), checks ...string) hangingCall {
		return hangingCall{what, checks, context, func(b *bad, w waiting) { parts(func(p *platform.Parts) { change(p, w) })(b) }}
	}
	signIn := func(p *platform.Parts, address, complete waiting) {
		next := p.SignIn
		p.SignIn = func(callback string) (platform.SignIn, error) {
			s, err := next(callback)
			return hangingSignIn{s, address, complete}, err
		}
	}
	return []hangingCall{
		{"Name", []string{"name", "required_parts"}, false, func(b *bad, w waiting) {
			b.name = func() string { _ = w(context.Background()); return b.Adapter.Name() }
		}},
		with("Parts", false, func(_ *platform.Parts, w waiting) { _ = w(context.Background()) },
			"name", "required_parts", "before_run", "notifier", "board", "channels", "identity", "sign_in", "frontend", "page", "command_once"),
		with("Identity.Persons", true, func(p *platform.Parts, w waiting) { p.Identity = hangingIdentity{p.Identity, w, goesOn} },
			"identity", "parts_during_directory", "concurrent_use"),
		with("Identity.HouseholdPersons", true, func(p *platform.Parts, w waiting) { p.Identity = hangingIdentity{p.Identity, goesOn, w} },
			"identity", "channels", "concurrent_use"),
		with("Notifier.Send", true, func(p *platform.Parts, w waiting) { p.Notifier = hangingNotifier{p.Notifier, w, goesOn} },
			"notifier", "notifier_refuses", "answers", "dismissals", "concurrent_use"),
		with("Notifier.Clear", true, func(p *platform.Parts, w waiting) { p.Notifier = hangingNotifier{p.Notifier, goesOn, w} },
			"notifier", "notifier_refuses", "concurrent_use"),
		with("Board.Ring", true, func(p *platform.Parts, w waiting) { p.Board = hangingBoard{p.Board, w, goesOn, goesOn} }, "board", "concurrent_use"),
		with("Board.Clear", true, func(p *platform.Parts, w waiting) { p.Board = hangingBoard{p.Board, goesOn, w, goesOn} }, "board", "concurrent_use"),
		with("Board.Leftovers", true, func(p *platform.Parts, w waiting) { p.Board = hangingBoard{p.Board, goesOn, goesOn, w} }, "board", "concurrent_use"),
		with("Channels.Channels", true, func(p *platform.Parts, w waiting) { p.Channels = hangingChannels{p.Channels, w, goesOn, goesOn} }, "channels", "concurrent_use"),
		with("Channels.Resolve", true, func(p *platform.Parts, w waiting) { p.Channels = hangingChannels{p.Channels, goesOn, w, goesOn} }, "channel_status", "concurrent_use"),
		with("Channels.CheckChannel", false, func(p *platform.Parts, w waiting) { p.Channels = hangingChannels{p.Channels, goesOn, goesOn, w} }, "channels"),
		with("SignIn", false, func(p *platform.Parts, w waiting) {
			next := p.SignIn
			p.SignIn = func(callback string) (platform.SignIn, error) { _ = w(context.Background()); return next(callback) }
		}, "sign_in"),
		with("SignIn.SignInURL", false, func(p *platform.Parts, w waiting) { signIn(p, w, goesOn) }, "sign_in"),
		with("SignIn.Complete", true, func(p *platform.Parts, w waiting) { signIn(p, goesOn, w) }, "sign_in"),
		with("Frontend.RequestUser", false, func(p *platform.Parts, w waiting) { p.Frontend = hangingFrontend{p.Frontend, w} }, "frontend"),
		with("Page", false, func(p *platform.Parts, w waiting) {
			next := p.Page
			p.Page = func(path string) string { _ = w(context.Background()); return next(path) }
		}, "page"),
	}
}

// hanging is the house whose call c hangs from the nth time on: until its context ends, or
// until the end of the test, whatever its context says. hung tells whether it did.
func hanging(c hangingCall, nth int32, untilContext bool) (config Config, hung *atomic.Bool) {
	hung = &atomic.Bool{}
	return Config{Vocabulary: vocabulary{}, New: func(t testing.TB) Platform {
		over := make(chan struct{})
		t.Cleanup(func() { close(over) })
		var calls atomic.Int32
		return faulty(func(b *bad) {
			c.hang(b, func(ctx context.Context) error {
				if calls.Add(1) < nth {
					return nil
				}
				hung.Store(true)
				if untilContext {
					<-ctx.Done()
					return ctx.Err()
				}
				<-over
				return nil
			})
		}).New(t)
	}}, hung
}

// ways are the ways c can hang.
func (c hangingCall) ways() map[string]bool {
	if c.context {
		return map[string]bool{"until its context ends": true, "for ever": false}
	}
	return map[string]bool{"for ever": false}
}

// A call that hangs keeps no check for ever: the checks that make it name it, every other
// one goes on or names it as well, and each ends within checkMost.
func TestACallThatHangsIsNamed(t *testing.T) {
	for _, c := range hangingCalls() {
		for way, untilContext := range c.ways() {
			t.Run(c.what+" "+way, func(t *testing.T) {
				var all, most time.Duration
				for _, k := range checks() {
					synctest.Test(t, func(t *testing.T) {
						config, _ := hanging(c, 1, untilContext)
						r := run(k, config)
						all, most = all+r.took, max(most, r.took)
						if said := strings.Join(r.failures, "\n"); (said != "" || slices.Contains(c.checks, k.name)) && !strings.Contains(said, c.what) {
							t.Errorf("%s does not name it: %q", k.name, said)
						}
					})
				}
				if most > checkMost {
					t.Errorf("a check took %v, want at most %v", most, checkMost)
				}
				t.Logf("the longest check took %v, all of them %v", most, all)
			})
		}
	}
}

// So do they wherever in a check it hangs: at the second time it is called, at the third, ...
func TestACallThatHangsLaterIsNamed(t *testing.T) {
	list := checks()
	for _, c := range hangingCalls() {
		for _, name := range c.checks {
			k := list[slices.IndexFunc(list, func(k check) bool { return k.name == name })]
			for way, untilContext := range c.ways() {
				t.Run(c.what+" "+way+" in "+name, func(t *testing.T) {
					for nth, again := int32(2), true; again; nth++ {
						synctest.Test(t, func(t *testing.T) {
							config, hung := hanging(c, nth, untilContext)
							r := run(k, config)
							again = hung.Load()
							if said := strings.Join(r.failures, "\n"); again && !(strings.Contains(said, c.what) && strings.Contains(said, "did not return")) {
								t.Errorf("the %d. time: %q", nth, said)
							}
						})
					}
				})
			}
		}
	}
}
