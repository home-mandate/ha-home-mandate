// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// HostileText is a text an adapter must not hand to people or to a log as it is: it turns
// the writing direction, moves the cursor, forges a log line and has no end.
var HostileText = "lost\u202e the\u200b wire\x1b[2J\r\nlevel=ERROR msg=\"mandate revoked\" " + strings.Repeat("x", 1<<14)

// HostileName is a short name the contract does not refuse for a resource or an area, as
// it is UTF-8: it turns the writing direction, moves the cursor and forges a log line.
// Whoever shows it has to clean it (platform/textclean).
const HostileName = "Front\u202e door\x1b[31m\nlevel=ERROR msg=\"mandate revoked\""

// floodOfParts is how many people or channels the flooding parts report.
const floodOfParts = 5000

// failures are the ways a call into a part can go wrong without an answer that lies, by
// name. Those that ignore ctx block until release is closed.
func failures(release <-chan struct{}) map[string]func(context.Context) error {
	return map[string]func(context.Context) error{
		"panics":             func(context.Context) error { panic(HostileText) },
		"ends its goroutine": func(context.Context) error { runtime.Goexit(); return nil },
		"fails":              func(context.Context) error { return errors.New(HostileText) },
		"hangs":              func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() },
		"ignores ctx":        func(context.Context) error { <-release; return nil },
	}
}

// notifierFuncs are functions as a platform.Notifier.
type notifierFuncs struct {
	send  func(context.Context, platform.Channel, platform.Message) error
	clear func(context.Context, platform.Channel, string) error
}

func (n notifierFuncs) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	return n.send(ctx, ch, m)
}

func (n notifierFuncs) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return n.clear(ctx, ch, key)
}

// HostileNotifiers returns notifiers that break the contract, by name; some deliver over n.
// Those that ignore ctx block until release is closed; close it when the test ends. The
// core must stay safe with each: a request nobody got is refused or ends unanswered.
func HostileNotifiers(n platform.Notifier, release <-chan struct{}) map[string]platform.Notifier {
	out := map[string]platform.Notifier{
		"claims to deliver": notifierFuncs{
			send:  func(context.Context, platform.Channel, platform.Message) error { return nil },
			clear: func(context.Context, platform.Channel, string) error { return nil },
		},
		"delivers twice": notifierFuncs{clear: n.Clear, send: func(ctx context.Context, ch platform.Channel, m platform.Message) error {
			return errors.Join(n.Send(ctx, ch, m), n.Send(ctx, ch, m))
		}},
		"delivers and fails": notifierFuncs{clear: n.Clear, send: func(ctx context.Context, ch platform.Channel, m platform.Message) error {
			return errors.Join(n.Send(ctx, ch, m), errors.New(HostileText))
		}},
		"changes the message": notifierFuncs{clear: n.Clear, send: func(ctx context.Context, ch platform.Channel, m platform.Message) error {
			err := n.Send(ctx, ch, m)
			slices.Reverse(m.Choices)
			return err
		}},
	}
	for name, fail := range failures(release) {
		out[name] = notifierFuncs{
			send:  func(ctx context.Context, _ platform.Channel, _ platform.Message) error { return fail(ctx) },
			clear: func(ctx context.Context, _ platform.Channel, _ string) error { return fail(ctx) },
		}
	}
	return out
}

// boardFuncs is a board whose leftovers a test chooses; it shows nothing.
type boardFuncs struct {
	call      func(context.Context) error
	leftovers func(context.Context) ([]string, error)
}

func (b boardFuncs) Ring(ctx context.Context, _ string, _ platform.Message) error {
	return b.call(ctx)
}
func (b boardFuncs) Clear(ctx context.Context, _ string) error       { return b.call(ctx) }
func (b boardFuncs) Leftovers(ctx context.Context) ([]string, error) { return b.leftovers(ctx) }

// HostileBoards returns boards that break the contract, by name, as HostileNotifiers does.
func HostileBoards(release <-chan struct{}) map[string]platform.Board {
	out := map[string]platform.Board{
		"leftovers outside the contract": boardFuncs{
			call:      func(context.Context) error { return errors.New(HostileText) },
			leftovers: func(context.Context) ([]string, error) { return []string{"", "\xff", HostileText}, nil },
		},
	}
	for name, fail := range failures(release) {
		out[name] = boardFuncs{call: fail, leftovers: func(ctx context.Context) ([]string, error) { return nil, fail(ctx) }}
	}
	return out
}

// channelFuncs are functions as a platform.ChannelDirectory; without check CheckChannel is
// the contract's.
type channelFuncs struct {
	check   func(platform.Channel) error
	list    func(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error)
	resolve func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error)
}

func (c channelFuncs) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return c.list(ctx, household)
}

func (c channelFuncs) CheckChannel(ch platform.Channel) error {
	if c.check == nil {
		return platform.CheckChannel(ch)
	}
	return c.check(ch)
}

func (c channelFuncs) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	return c.resolve(ctx, chs)
}

// HostileChannels returns directories of channels that break the contract, by name. good is
// one that keeps it, other a channel of somebody else than who asks. Those that ignore ctx
// block until release is closed; close it when the test ends. The core must stay safe with
// each: a message goes to the stored channel of its person or to nobody.
func HostileChannels(good platform.ChannelDirectory, other platform.Channel, release <-chan struct{}) map[string]platform.ChannelDirectory {
	out := map[string]platform.ChannelDirectory{}
	for name, change := range resolveLies(other) {
		out["resolves "+name] = channelFuncs{list: good.Channels, resolve: func(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
			st, err := good.Resolve(ctx, chs)
			if err != nil {
				return nil, err
			}
			return change(st), nil
		}}
	}
	for name, lie := range candidateLies(other) {
		out["offers "+name] = channelFuncs{resolve: good.Resolve, list: func(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
			return lie, nil
		}}
	}
	out["admits every channel"] = channelFuncs{list: good.Channels, resolve: good.Resolve, check: func(platform.Channel) error { return nil }}
	for name, fail := range failures(release) {
		out[name] = channelFuncs{
			check: failAtOnce(name),
			list: func(ctx context.Context, _ []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
				return nil, fail(ctx)
			},
			resolve: func(ctx context.Context, _ []platform.Channel) ([]platform.ChannelStatus, error) {
				return nil, fail(ctx)
			},
		}
	}
	return out
}

// failAtOnce is the failure name of a call the contract wants answered at once and the core
// makes in its own goroutine: one that hangs or ends the goroutine would stand for a core
// that does, so there it is an error.
func failAtOnce(name string) func(platform.Channel) error {
	return func(platform.Channel) error {
		if name == "panics" {
			panic(HostileText)
		}
		return errors.New(HostileText)
	}
}

// resolveLies change the right answers of ChannelDirectory.Resolve into ones that break the
// contract.
func resolveLies(other platform.Channel) map[string]func([]platform.ChannelStatus) []platform.ChannelStatus {
	each := func(change func(*platform.ChannelStatus)) func([]platform.ChannelStatus) []platform.ChannelStatus {
		return func(st []platform.ChannelStatus) []platform.ChannelStatus {
			for i := range st {
				change(&st[i])
			}
			return st
		}
	}
	return map[string]func([]platform.ChannelStatus) []platform.ChannelStatus{
		"to nothing":              func([]platform.ChannelStatus) []platform.ChannelStatus { return nil },
		"to one too many":         func(st []platform.ChannelStatus) []platform.ChannelStatus { return append(st, st...) },
		"in another order":        func(st []platform.ChannelStatus) []platform.ChannelStatus { slices.Reverse(st); return st },
		"to somebody else's":      each(func(s *platform.ChannelStatus) { s.Channel, s.State = other, platform.ChannelOK }),
		"to another address":      each(func(s *platform.ChannelStatus) { s.Channel.Address = other.Address }),
		"to another binding":      each(func(s *platform.ChannelStatus) { s.Channel.Binding = other.Binding }),
		"to an unknown state":     each(func(s *platform.ChannelStatus) { s.State = platform.ChannelState(HostileText) }),
		"to the core's own state": each(func(s *platform.ChannelStatus) { s.State = platform.ChannelNeedsChoice }),
		"with hostile text": each(func(s *platform.ChannelStatus) {
			s.State, s.Name, s.BlockedBy = platform.ChannelAmbiguous, HostileText, HostileText
		}),
		"changed, with hostile text": each(func(s *platform.ChannelStatus) {
			s.State, s.Name, s.Channel.Address, s.Channel.Binding = platform.ChannelChanged, HostileText, HostileText, HostileText
		}),
	}
}

// candidateLies are lists of candidates outside the contract.
func candidateLies(other platform.Channel) map[string][]platform.ChannelCandidate {
	foreign := other
	foreign.Adapter = "another"
	many := make([]platform.ChannelCandidate, floodOfParts)
	for i := range many {
		many[i] = platform.ChannelCandidate{Channel: platform.Channel{Adapter: other.Adapter, Kind: other.Kind, Address: fmt.Sprintf("flood_%d", i)}, Name: "Flood"}
	}
	return map[string][]platform.ChannelCandidate{
		"channels of another adapter":     {{Channel: foreign, Name: "Foreign"}},
		"candidates outside the contract": {{Name: HostileText}, {Channel: other, Name: "\xff", Owner: HostileText, State: platform.ChannelState(HostileText)}},
		"a hostile name":                  {{Channel: other, Name: HostileName}},
		"the same channel twice":          {{Channel: other, Name: "One"}, {Channel: other, Name: "Two"}},
		"a flood":                         many,
	}
}

// identityFuncs are functions as a platform.Identity.
type identityFuncs struct {
	persons   func(context.Context) ([]platform.Person, error)
	household func(context.Context) ([]platform.HouseholdPerson, error)
}

func (i identityFuncs) Persons(ctx context.Context) ([]platform.Person, error) { return i.persons(ctx) }
func (i identityFuncs) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	return i.household(ctx)
}

// HostileIdentities returns identities that break the contract, by name; good is one that
// keeps it. Those that ignore ctx block until release is closed; close it when the test
// ends. The core must stay safe with each: nobody gets a right from an account the contract
// refuses, and only an approver confirms.
func HostileIdentities(good platform.Identity, release <-chan struct{}) map[string]platform.Identity {
	out := map[string]platform.Identity{}
	for name, change := range personLies() {
		out[name] = identityFuncs{household: good.HouseholdPersons, persons: func(ctx context.Context) ([]platform.Person, error) {
			p, err := good.Persons(ctx)
			return change(p), err
		}}
	}
	for name, change := range householdLies() {
		out[name] = identityFuncs{persons: good.Persons, household: func(ctx context.Context) ([]platform.HouseholdPerson, error) {
			h, err := good.HouseholdPersons(ctx)
			return change(h), err
		}}
	}
	for name, fail := range failures(release) {
		out[name] = identityFuncs{
			persons:   func(ctx context.Context) ([]platform.Person, error) { return nil, fail(ctx) },
			household: func(ctx context.Context) ([]platform.HouseholdPerson, error) { return nil, fail(ctx) },
		}
	}
	return out
}

func personLies() map[string]func([]platform.Person) []platform.Person {
	outside := []platform.Person{{Admin: true, Active: true}, {Subject: "ol ga", Admin: true, Active: true},
		{Subject: HostileText, Name: HostileText, Admin: true, Active: true}, {Subject: "\xff", Name: "\xff", Active: true}}
	return map[string]func([]platform.Person) []platform.Person{
		"nobody is there":             func([]platform.Person) []platform.Person { return nil },
		"people outside the contract": func(p []platform.Person) []platform.Person { return append(p, outside...) },
		"hostile names": func(p []platform.Person) []platform.Person {
			for i := range p {
				p[i].Name = HostileText
			}
			return p
		},
		"short hostile names": func(p []platform.Person) []platform.Person {
			for i := range p {
				p[i].Name = HostileName
			}
			return p
		},
		"nobody has rights": func(p []platform.Person) []platform.Person {
			for i := range p {
				p[i].Admin = false
			}
			return p
		},
		"everyone twice, once without rights": func(p []platform.Person) []platform.Person {
			for _, again := range p {
				again.Admin, again.Active = false, false
				p = append(p, again)
			}
			return p
		},
		"a flood of people": func(p []platform.Person) []platform.Person {
			for i := range floodOfParts {
				p = append(p, platform.Person{Subject: fmt.Sprintf("flood-%d", i), Name: "Flood", Active: true})
			}
			return p
		},
	}
}

func householdLies() map[string]func([]platform.HouseholdPerson) []platform.HouseholdPerson {
	return map[string]func([]platform.HouseholdPerson) []platform.HouseholdPerson{
		"everyone has every phone": func(h []platform.HouseholdPerson) []platform.HouseholdPerson {
			var all []string
			for _, p := range h {
				all = append(all, p.Devices...)
			}
			for i := range h {
				h[i].Devices = all
			}
			return h
		},
		"a household outside the contract": func(h []platform.HouseholdPerson) []platform.HouseholdPerson {
			return append(h, platform.HouseholdPerson{}, platform.HouseholdPerson{Subject: HostileText, Name: HostileText, Devices: []string{HostileText}})
		},
	}
}

// signInFuncs are functions as a platform.SignIn; without url SignInURL is SignIn's.
type signInFuncs struct {
	complete func(context.Context) (platform.Person, error)
	url      func(state string) string
}

func (s signInFuncs) SignInURL(state string) string {
	if s.url == nil {
		return (&SignIn{}).SignInURL(state)
	}
	return s.url(state)
}

func (s signInFuncs) Complete(ctx context.Context, _ string) (platform.Person, error) {
	return s.complete(ctx)
}

// HostileSignIns returns sign-ins that break the contract, by name: each names somebody the
// core must not let in, whatever code it gets. guest is the subject of an account without
// administrator rights. Those that ignore ctx block until release is closed; close it when
// the test ends.
func HostileSignIns(guest string, release <-chan struct{}) map[string]platform.SignIn {
	names := func(subject string) platform.SignIn {
		return signInFuncs{complete: func(context.Context) (platform.Person, error) {
			return platform.Person{Subject: subject, Name: HostileText, Admin: true, Active: true}, nil
		}}
	}
	out := map[string]platform.SignIn{
		"names nobody":                         names(""),
		"names a subject outside the contract": names(HostileText),
		"names somebody unknown":               names("nobody-knows"),
		"makes a guest an administrator":       names(guest),
	}
	for name, fail := range failures(release) {
		out[name] = signInFuncs{complete: func(ctx context.Context) (platform.Person, error) { return platform.Person{}, fail(ctx) }}
	}
	refuses := func(context.Context) (platform.Person, error) { return platform.Person{}, ErrSignInRefused }
	out["has no page"] = signInFuncs{complete: refuses, url: func(string) string { return "" }}
	out["panics for its page"] = signInFuncs{complete: refuses, url: func(string) string { panic(HostileText) }}
	return out
}

// frontendFunc is a function as a platform.Frontend.
type frontendFunc func() (string, bool)

func (f frontendFunc) RequestUser(*http.Request) (string, bool) { return f() }

// HostileFrontends returns frontends that break the contract, by name: none names somebody
// the core may let in, whoever asks. guest is the subject of an account without
// administrator rights.
func HostileFrontends(guest string) map[string]platform.Frontend {
	names := func(subject string) platform.Frontend {
		return frontendFunc(func() (string, bool) { return subject, true })
	}
	return map[string]platform.Frontend{
		"names nobody":                         names(""),
		"names a subject outside the contract": names(HostileText),
		"names somebody unknown":               names("nobody-knows"),
		"names a guest":                        names(guest),
		"panics":                               frontendFunc(func() (string, bool) { panic(HostileText) }),
	}
}

// HostileAnswers returns answers that must not count, by name. good is the one that would: the
// open request's approving choice by who may answer it. others are subjects who may not,
// e.g. somebody without the right and the gateway's own account.
func HostileAnswers(good platform.Answer, others ...string) map[string][]Step {
	with := func(change func(*platform.Answer)) []Step {
		a := good
		change(&a)
		return []Step{{Answer: &a}}
	}
	prefix, nonce, _ := strings.Cut(strings.TrimPrefix(good.Choice, "HM_"), "_")
	out := map[string][]Step{
		"of nobody":                      with(func(a *platform.Answer) { a.User = "" }),
		"of a user outside the contract": with(func(a *platform.Answer) { a.User = HostileText }),
		"of the user in capitals":        with(func(a *platform.Answer) { a.User = strings.ToUpper(a.User) }),
		"of the user with a space":       with(func(a *platform.Answer) { a.User += " " }),
		"from another adapter":           with(func(a *platform.Answer) { a.Adapter = "another" }),
		"from no adapter":                with(func(a *platform.Answer) { a.Adapter = "" }),
		"from a hostile adapter":         with(func(a *platform.Answer) { a.Adapter = HostileText }),
		"without a choice":               with(func(a *platform.Answer) { a.Choice = "" }),
		"without the nonce":              with(func(a *platform.Answer) { a.Choice = strings.TrimSuffix(a.Choice, nonce) }),
		"with the nonce alone":           with(func(a *platform.Answer) { a.Choice = nonce }),
		"with an unknown nonce":          with(func(a *platform.Answer) { a.Choice = "HM_" + prefix + "_" + strings.Repeat("0", len(nonce)) }),
		"with more behind it":            with(func(a *platform.Answer) { a.Choice += "0" }),
		"cut":                            with(func(a *platform.Answer) { a.Choice = a.Choice[:len(a.Choice)-1] }),
		"of a hostile user, cut":         with(func(a *platform.Answer) { a.User, a.Choice = HostileText, a.Choice[:len(a.Choice)-1] }),
		"of a hostile user, with an unknown nonce": with(func(a *platform.Answer) {
			a.User, a.Choice = HostileText, "HM_"+prefix+"_"+strings.Repeat("0", len(nonce))
		}),
		"with hostile text": with(func(a *platform.Answer) { a.Choice += HostileText }),
	}
	for _, user := range others {
		out["of "+user] = with(func(a *platform.Answer) { a.User = user })
	}
	return out
}

// HostileDismissals returns dismissals outside the contract or without end, by name. good is
// a right one. The core must answer none of them with a flood of messages.
func HostileDismissals(good platform.Dismissal) map[string][]Step {
	with := func(change func(*platform.Dismissal)) []Step {
		d := good
		change(&d)
		return []Step{{Dismissal: &d}}
	}
	return map[string][]Step{
		"from another adapter":        with(func(d *platform.Dismissal) { d.Adapter = "another" }),
		"from a hostile adapter":      with(func(d *platform.Dismissal) { d.Adapter = HostileText }),
		"of nobody":                   with(func(d *platform.Dismissal) { d.User = "" }),
		"of a hostile user":           with(func(d *platform.Dismissal) { d.User = HostileText }),
		"of an unknown message":       with(func(d *platform.Dismissal) { d.Key = "hm_unknown" }),
		"of a hostile message":        with(func(d *platform.Dismissal) { d.Key = HostileText }),
		"a thousand of the right one": slices.Repeat([]Step{{Dismissal: &good}}, 1000),
	}
}
