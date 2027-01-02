// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"maps"
	"net/http"
	"slices"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// What the faults put around the parts of a good adapter.

type (
	persons  func(context.Context) ([]platform.Person, error)
	send     func(context.Context, platform.Channel, platform.Message) error
	executor func(context.Context, platform.Command) platform.Result
)

func (e executor) Execute(ctx context.Context, c platform.Command) platform.Result { return e(ctx, c) }

// people puts f around Identity.Persons.
func (b *bad) people(f func(ctx context.Context, next persons) ([]platform.Person, error)) {
	b.parts = func(p platform.Parts) platform.Parts { p.Identity = peopleWith{p.Identity, f}; return p }
}

type peopleWith struct {
	platform.Identity
	f func(ctx context.Context, next persons) ([]platform.Person, error)
}

func (p peopleWith) Persons(ctx context.Context) ([]platform.Person, error) {
	return p.f(ctx, p.Identity.Persons)
}

// sends puts f around Notifier.Send.
func (b *bad) sends(f func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error) {
	b.parts = func(p platform.Parts) platform.Parts { p.Notifier = notifierWith{p.Notifier, f}; return p }
}

type notifierWith struct {
	platform.Notifier
	f func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error
}

func (n notifierWith) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	return n.f(ctx, ch, m, n.Notifier.Send)
}

// hostWith is a host with some of its methods replaced.
type hostWith struct {
	platform.Host
	status    func(platform.Status)
	directory func(platform.Snapshot) platform.Ack
	changed   func(platform.Update) platform.Ack
	states    func(platform.StateUpdate) platform.Ack
	home      func(platform.Home)
	answered  func(platform.Answer)
}

func (h *hostWith) Status(s platform.Status) {
	if h.status == nil {
		h.Host.Status(s)
		return
	}
	h.status(s)
}

func (h *hostWith) Directory(s platform.Snapshot) platform.Ack {
	if h.directory == nil {
		return h.Host.Directory(s)
	}
	return h.directory(s)
}

func (h *hostWith) Changed(u platform.Update) platform.Ack {
	if h.changed == nil {
		return h.Host.Changed(u)
	}
	return h.changed(u)
}

func (h *hostWith) States(u platform.StateUpdate) platform.Ack {
	if h.states == nil {
		return h.Host.States(u)
	}
	return h.states(u)
}

func (h *hostWith) Home(f platform.Home) {
	if h.home == nil {
		h.Host.Home(f)
		return
	}
	h.home(f)
}

func (h *hostWith) Answered(a platform.Answer) {
	if h.answered == nil {
		h.Host.Answered(a)
		return
	}
	h.answered(a)
}

// dismissedByNobody leaves out who removed a message.
type dismissedByNobody struct{ platform.Host }

func (n dismissedByNobody) Dismissed(d platform.Dismissal) { d.User = ""; n.Host.Dismissed(d) }

// dismissedAgain tells every dismissal twice, the second time a little later.
type dismissedAgain struct{ platform.Host }

func (a dismissedAgain) Dismissed(d platform.Dismissal) {
	a.Host.Dismissed(d)
	time.AfterFunc(never/4, func() { a.Host.Dismissed(d) })
}

// resources changes every resource of a snapshot.
func resources(edit func(*platform.Resource)) func(platform.Host) platform.Host {
	return func(h platform.Host) platform.Host {
		return &hostWith{Host: h, directory: func(s platform.Snapshot) platform.Ack {
			s.Resources = slices.Clone(s.Resources)
			for i := range s.Resources {
				edit(&s.Resources[i])
			}
			return h.Directory(s)
		}}
	}
}

// unreachable changes the states of devices out of reach in the state updates.
func unreachable(edit func(*platform.State)) func(*bad) {
	return func(b *bad) {
		b.host = func(h platform.Host) platform.Host {
			return &hostWith{Host: h, states: func(u platform.StateUpdate) platform.Ack {
				u.States = slices.Clone(u.States)
				for i := range u.States {
					if st := &u.States[i]; !st.Available {
						st.Readings = maps.Clone(st.Readings)
						edit(st)
					}
				}
				return h.States(u)
			}}
		}
	}
}

// deafBoard forgets to remove hints.
type deafBoard struct{ platform.Board }

func (d deafBoard) Clear(ctx context.Context, key string) error {
	_, err := d.Leftovers(ctx) // as reachable as before
	return err
}

// carelessBoard takes an empty key for a hint that is gone already.
type carelessBoard struct{ platform.Board }

func (b carelessBoard) Clear(ctx context.Context, key string) error {
	if key == "" {
		return nil
	}
	return b.Board.Clear(ctx, key)
}

// owned names an owner for every channel, whoever is in the household.
type owned struct{ platform.ChannelDirectory }

func (o owned) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	list, err := o.ChannelDirectory.Channels(ctx, household)
	for i := range list {
		list[i].Owner = house.Approver
	}
	return list, err
}

// shuffled answers Resolve from the last channel to the first.
type shuffled struct{ platform.ChannelDirectory }

func (s shuffled) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	list, err := s.ChannelDirectory.Resolve(ctx, chs)
	slices.Reverse(list)
	return list, err
}

// open lets everybody in whose code the platform does not know.
type open struct{ platform.SignIn }

func (o open) Complete(ctx context.Context, code string) (platform.Person, error) {
	if p, err := o.SignIn.Complete(ctx, code); err == nil {
		return p, nil
	}
	return platform.Person{Subject: house.Approver, Active: true}, nil
}

// lax takes the first user a request names.
type lax struct{}

func (lax) RequestUser(r *http.Request) (string, bool) {
	v := r.Header.Get("X-User")
	return v, platform.ValidSubject(v)
}
