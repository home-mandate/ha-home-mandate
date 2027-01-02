// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// What an adapter can answer wrongly beside the faults of broken_test.go. One lie can fail
// more than one check, so here only the check is run that must see it, and what it says.

var errBroken = errors.New("broken")

// lyingChannels changes what a good channel directory answers.
type lyingChannels struct {
	platform.ChannelDirectory
	list  func([]platform.ChannelCandidate) ([]platform.ChannelCandidate, error)
	check func(platform.Channel) error
	state func(asked int, st []platform.ChannelStatus) ([]platform.ChannelStatus, error)
}

func (l lyingChannels) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	list, err := l.ChannelDirectory.Channels(ctx, household)
	if l.list != nil && err == nil && household != nil {
		return l.list(list)
	}
	return list, err
}

func (l lyingChannels) CheckChannel(ch platform.Channel) error {
	if l.check != nil {
		return l.check(ch)
	}
	return l.ChannelDirectory.CheckChannel(ch)
}

func (l lyingChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	st, err := l.ChannelDirectory.Resolve(ctx, chs)
	if l.state != nil && err == nil {
		return l.state(len(chs), st)
	}
	return st, err
}

// lyingBoard is a board that answers each call with what is set.
type lyingBoard struct {
	platform.Board
	ring, clear, leftovers func(error) error
}

func lied(lie func(error) error, err error) error {
	if lie != nil {
		return lie(err)
	}
	return err
}

func (l lyingBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	return lied(l.ring, l.Board.Ring(ctx, key, m))
}
func (l lyingBoard) Clear(ctx context.Context, key string) error {
	return lied(l.clear, l.Board.Clear(ctx, key))
}
func (l lyingBoard) Leftovers(ctx context.Context) ([]string, error) {
	keys, err := l.Board.Leftovers(ctx)
	return keys, lied(l.leftovers, err)
}

// lyingClear is a notifier whose Clear answers with what is set.
type lyingClear struct {
	platform.Notifier
	clear func(error) error
}

func (l lyingClear) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return l.clear(l.Notifier.Clear(ctx, ch, key))
}

// lyingHousehold changes the household a good identity names.
type lyingHousehold struct {
	platform.Identity
	change func([]platform.HouseholdPerson) ([]platform.HouseholdPerson, error)
}

func (l lyingHousehold) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	list, err := l.Identity.HouseholdPersons(ctx)
	if err != nil {
		return nil, err
	}
	return l.change(list)
}

// lyingSignIn changes the address and the person of a good sign-in.
type lyingSignIn struct {
	platform.SignIn
	address  func(string) string
	complete func(platform.Person, error) (platform.Person, error)
}

func (l lyingSignIn) SignInURL(state string) string {
	if l.address != nil {
		state = l.address(state)
	}
	return l.SignIn.SignInURL(state)
}

func (l lyingSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	p, err := l.SignIn.Complete(ctx, code)
	if l.complete != nil {
		return l.complete(p, err)
	}
	return p, err
}

// nobody is a frontend that knows no user.
type nobody struct{}

func (nobody) RequestUser(*http.Request) (string, bool) { return "", false }

func parts(change func(*platform.Parts)) func(*bad) {
	return func(b *bad) { b.parts = func(p platform.Parts) platform.Parts { change(&p); return p } }
}

func fails(error) error    { return errBroken }
func succeeds(error) error { return nil }

func channelLies() []fault {
	list := func(f func([]platform.ChannelCandidate) ([]platform.ChannelCandidate, error)) func(*bad) {
		return parts(func(p *platform.Parts) { p.Channels = lyingChannels{ChannelDirectory: p.Channels, list: f} })
	}
	check := func(f func(platform.Channel) error) func(*bad) {
		return parts(func(p *platform.Parts) { p.Channels = lyingChannels{ChannelDirectory: p.Channels, check: f} })
	}
	state := func(f func(int, []platform.ChannelStatus) ([]platform.ChannelStatus, error)) func(*bad) {
		return parts(func(p *platform.Parts) { p.Channels = lyingChannels{ChannelDirectory: p.Channels, state: f} })
	}
	return []fault{
		{"no list", "channels", "Channels: broken", list(func([]platform.ChannelCandidate) ([]platform.ChannelCandidate, error) { return nil, errBroken })},
		{"an empty list", "channels", "Channels lacks", list(func([]platform.ChannelCandidate) ([]platform.ChannelCandidate, error) { return nil, nil })},
		{"a device twice", "channels", "twice", list(func(l []platform.ChannelCandidate) ([]platform.ChannelCandidate, error) { return append(l, l...), nil })},
		{"a candidate without a name", "channels", "invalid", list(func(l []platform.ChannelCandidate) ([]platform.ChannelCandidate, error) {
			return append(l, platform.ChannelCandidate{}), nil
		})},
		{"an owner of another house", "channels", "is not in the household", list(func(l []platform.ChannelCandidate) ([]platform.ChannelCandidate, error) {
			l[0].Owner = "stranger"
			return l, nil
		})},
		{"every channel taken", "channels", "CheckChannel takes", check(func(platform.Channel) error { return nil })},
		{"no channel taken", "channels", "CheckChannel refuses the adapter's own", check(func(platform.Channel) error { return errBroken })},
		{"no statuses", "channel_status", "Resolve of 4 channels: 0", state(func(int, []platform.ChannelStatus) ([]platform.ChannelStatus, error) { return nil, nil })},
		{"an unknown state", "channel_status", "is none of an adapter", state(func(_ int, st []platform.ChannelStatus) ([]platform.ChannelStatus, error) {
			for i := range st {
				st[i].State = "lost"
			}
			return st, nil
		})},
		{"another adapter's channel", "channel_status", "channel 0: ", state(func(_ int, st []platform.ChannelStatus) ([]platform.ChannelStatus, error) {
			for i := range st {
				st[i].Channel.Adapter = "villa"
			}
			return st, nil
		})},
		{"a status for no channel", "channel_status", "Resolve of no channel", state(func(asked int, st []platform.ChannelStatus) ([]platform.ChannelStatus, error) {
			if asked == 0 {
				return nil, errBroken
			}
			return st, nil
		})},
	}
}

func messageLies() []fault {
	board := func(l lyingBoard) func(*bad) {
		return parts(func(p *platform.Parts) { l.Board = p.Board; p.Board = l })
	}
	clear := func(f func(error) error) func(*bad) {
		return parts(func(p *platform.Parts) { p.Notifier = lyingClear{p.Notifier, f} })
	}
	return []fault{
		{"nothing sent", "notifier", "Send: broken", func(b *bad) {
			b.sends(func(context.Context, platform.Channel, platform.Message, send) error { return errBroken })
		}},
		{"another title", "notifier", "the device shows", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				m.Title = "News"
				return next(ctx, ch, m)
			})
		}},
		{"every message taken", "notifier_refuses", "Send takes a channel", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				_ = next(ctx, ch, m)
				return nil
			})
		}},
		{"no removal", "notifier", "after Clear: broken", clear(fails)},
		{"every removal", "notifier_refuses", "Clear takes the key", clear(succeeds)},
		{"no hint", "board", "Ring: broken", board(lyingBoard{ring: fails})},
		{"every hint", "board", "Ring takes", board(lyingBoard{ring: succeeds})},
		{"a hint that cannot be removed", "board", "Clear: broken", board(lyingBoard{clear: fails})},
		{"no leftovers", "board", "want both hints", board(lyingBoard{leftovers: fails})},
	}
}

func peopleLies() []fault {
	persons := func(f func([]platform.Person) ([]platform.Person, error)) func(*bad) {
		return func(b *bad) {
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				list, err := next(ctx)
				if err != nil {
					return nil, err
				}
				return f(list)
			})
		}
	}
	household := func(f func([]platform.HouseholdPerson) ([]platform.HouseholdPerson, error)) func(*bad) {
		return parts(func(p *platform.Parts) { p.Identity = lyingHousehold{p.Identity, f} })
	}
	return []fault{
		{"no people", "identity", "Persons: broken", persons(func([]platform.Person) ([]platform.Person, error) { return nil, errBroken })},
		{"a person twice", "identity", "twice", persons(func(l []platform.Person) ([]platform.Person, error) { return append(l, l[0]), nil })},
		{"nobody is an administrator", "identity", "no administrator", persons(func(l []platform.Person) ([]platform.Person, error) {
			l = slices.Clone(l)
			for i := range l {
				l[i].Admin = false
			}
			return l, nil
		})},
		{"nobody in the household", "identity", "HouseholdPersons names nobody", household(func([]platform.HouseholdPerson) ([]platform.HouseholdPerson, error) { return nil, nil })},
		{"no household", "identity", "HouseholdPersons: broken", household(func([]platform.HouseholdPerson) ([]platform.HouseholdPerson, error) { return nil, errBroken })},
		{"no household for the channels", "channels", "HouseholdPersons: broken", household(func([]platform.HouseholdPerson) ([]platform.HouseholdPerson, error) { return nil, errBroken })},
		{"a member without an account", "identity", "has no account", household(func(l []platform.HouseholdPerson) ([]platform.HouseholdPerson, error) {
			return append(l, platform.HouseholdPerson{Subject: "stranger"}), nil
		})},
		{"a member of no form", "identity", "invalid", household(func(l []platform.HouseholdPerson) ([]platform.HouseholdPerson, error) {
			return append(l, platform.HouseholdPerson{Subject: "no subject"}), nil
		})},
		{"a user nobody knows", "frontend", "RequestUser = ", parts(func(p *platform.Parts) { p.Frontend = nobody{} })},
	}
}

func signInLies() []fault {
	signIn := func(l lyingSignIn) func(*bad) {
		return parts(func(p *platform.Parts) {
			next := p.SignIn
			p.SignIn = func(callback string) (platform.SignIn, error) {
				s, err := next(callback)
				l := l
				l.SignIn = s
				return l, err
			}
		})
	}
	broken := func(from string) func(*bad) {
		return parts(func(p *platform.Parts) {
			next := p.SignIn
			p.SignIn = func(callback string) (platform.SignIn, error) {
				if strings.HasSuffix(callback, from) {
					return nil, errBroken
				}
				return next(callback)
			}
		})
	}
	return []fault{
		{"no sign-in", "sign_in", "SignIn: broken", broken("first")},
		{"no second sign-in", "sign_in", "SignIn for a second callback: broken", broken("second")},
		{"one callback for all", "sign_in", "have the same address", parts(func(p *platform.Parts) {
			next := p.SignIn
			p.SignIn = func(string) (platform.SignIn, error) { return next("/adaptertest/first") }
		})},
		{"another state", "sign_in", "comes back with the state", signIn(lyingSignIn{address: func(s string) string { return s + "x" }})},
		{"nobody signs in", "sign_in", "Complete: broken", signIn(lyingSignIn{complete: func(platform.Person, error) (platform.Person, error) { return platform.Person{}, errBroken }})},
		{"somebody else signs in", "sign_in", "signed in, want", signIn(lyingSignIn{complete: func(p platform.Person, err error) (platform.Person, error) {
			if err == nil {
				p.Subject = house.Other
			}
			return p, err
		}})},
	}
}

// lyingReports changes the account an adapter reports.
type lyingReports struct{ platform.Host }

func (l lyingReports) Account(platform.Account) { l.Host.Account(platform.Account{}) }

func reportLies() []fault {
	host := func(wrap func(platform.Host) platform.Host) func(*bad) { return func(b *bad) { b.host = wrap } }
	directory := func(f func(h platform.Host, s platform.Snapshot) platform.Ack) func(*bad) {
		return host(func(h platform.Host) platform.Host {
			return &hostWith{Host: h, directory: func(s platform.Snapshot) platform.Ack { return f(h, s) }}
		})
	}
	lying := host(func(h platform.Host) platform.Host { return lyingReports{h} })
	return []fault{
		{"an account without a subject", "reports", "the account: ", lying},
		{"the household after a loss", "reconnect", "the household while not connected", afterALoss(func(h platform.Host) { h.Home(platform.Home{TimeZone: "Europe/Berlin"}) })},
		{"the account after a loss", "reconnect", "the account while not connected", afterALoss(func(h platform.Host) { h.Account(platform.Account{Subject: house.Service}) })},
		{"a run that ends at once", "reports", "Run ended before its context did: broken", func(b *bad) {
			b.run = func(context.Context, platform.Host, func(context.Context, platform.Host) error) error {
				return errBroken
			}
		}},
		{"a run that ends without an error", "command_once", "Run ended before its context did: <nil>", func(b *bad) {
			b.run = func(context.Context, platform.Host, func(context.Context, platform.Host) error) error { return nil }
		}},
		{"a command that never returns", "concurrent_use", "Execute did not return", parts(func(p *platform.Parts) {
			p.Executor = executor(func(context.Context, platform.Command) platform.Result { time.Sleep(forever); return platform.Result{} })
		})},
		{"a call that never returns", "concurrent_use", "Identity.Persons did not return", func(b *bad) {
			b.people(func(context.Context, persons) ([]platform.Person, error) { time.Sleep(forever); return nil, nil })
		}},
		{"a state of an unknown device", "reports", "of the state of", host(func(h platform.Host) platform.Host {
			return &hostWith{Host: h, states: func(u platform.StateUpdate) platform.Ack {
				u.States = append(slices.Clone(u.States), platform.State{ID: "light.unknown"})
				return h.States(u)
			}}
		})},
		{"another identity", "reports", "lacks the target", host(resources(func(r *platform.Resource) { r.Identity += "x" }))},
		{"a directory without its time", "reports", "a directory refused", directory(func(h platform.Host, s platform.Snapshot) platform.Ack {
			whole := s
			s.Started = time.Time{}
			h.Directory(s)
			return h.Directory(whole)
		})},
		{"an older directory", "revisions", "a snapshot with Rev", directory(func(h platform.Host, s platform.Snapshot) platform.Ack {
			older := s
			older.Rev--
			h.Directory(s)
			h.Directory(older)
			return h.Directory(s)
		})},
		{"an update first", "revisions", "an update without a snapshot", directory(func(h platform.Host, s platform.Snapshot) platform.Ack {
			h.Changed(platform.Update{From: 1, To: 2, Started: s.Started})
			return h.Directory(s)
		})},
		{"an update after a gap", "revisions", "an update refused", directory(func(h platform.Host, s platform.Snapshot) platform.Ack {
			ack := h.Directory(s)
			h.Changed(platform.Update{From: s.Rev + 5, To: s.Rev + 6, Started: s.Started})
			return ack
		})},
		{"fewer changes than before", "revisions", "a status with Behind", host(func(h platform.Host) platform.Host {
			return &hostWith{Host: h, status: func(s platform.Status) {
				h.Status(s)
				if s.Behind > 0 {
					fewer := s
					fewer.Behind--
					h.Status(fewer)
					h.Status(s)
				}
			}}
		})},
	}
}

// A hook an adapter may leave out skips the check that needs it, with the reason, and no
// other: what was not looked at is seen in the results of the tests.
func TestOptionalHooks(t *testing.T) {
	good := faulty(nil)
	for hook, tc := range map[string]struct {
		check, reason string
		drop          func(*Platform)
	}{
		"Dismiss": {"dismissals", "Platform.Dismiss is missing: the adapter was not checked for dismissals", func(p *Platform) { p.Dismiss = nil }},
		"Silent":  {"silent_platform", "Platform.Silent is missing: calls that wait for the platform were not checked", func(p *Platform) { p.Silent = nil }},
	} {
		for _, k := range checks() {
			synctest.Test(t, func(t *testing.T) {
				want := ""
				if k.name == tc.check {
					want = tc.reason
				} else if k.name == needsRace && !raceDetector {
					want = noRace
				}
				r := run(k, Config{Vocabulary: good.Vocabulary, New: func(t testing.TB) Platform { p := good.New(t); tc.drop(&p); return p }})
				if len(r.failures) > 0 || r.skipped != want {
					t.Errorf("without %s, %s: %q, skipped %q, want %q", hook, k.name, r.failures, r.skipped, want)
				}
			})
		}
	}
}

func TestEveryLieIsSeen(t *testing.T) {
	list := checks()
	for _, f := range slices.Concat(channelLies(), messageLies(), peopleLies(), signInLies(), reportLies()) {
		t.Run(f.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				k := list[slices.IndexFunc(list, func(k check) bool { return k.name == f.fails })]
				if said := strings.Join(run(k, faulty(f.edit)).failures, "\n"); !strings.Contains(said, f.says) {
					t.Errorf("%s does not say %q: %q", f.fails, f.says, said)
				}
			})
		})
	}
}
