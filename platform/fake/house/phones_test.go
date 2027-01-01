// SPDX-License-Identifier: AGPL-3.0-or-later

package house_test

import (
	"context"
	"errors"
	"slices"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// phoneOf is the channel of the phone of subject as the house offers it.
func phoneOf(t *testing.T, subject string) platform.Channel {
	t.Helper()
	_, _, parts := running(t, house.Options{})
	list, err := parts.Channels.Channels(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range list {
		if c.Channel.Address == house.PhoneOf(subject) {
			return c.Channel
		}
	}
	t.Fatalf("%s has no phone", subject)
	return platform.Channel{}
}

func question(key, yes string) platform.Message {
	return platform.Message{Key: key, Title: "Open?", Body: "The door", Choices: []platform.Choice{{ID: yes, Label: "Yes"}, {ID: yes + "_no", Label: "No"}}}
}

func TestPeopleAndTheirPhones(t *testing.T) {
	_, _, parts := running(t, house.Options{})
	persons, err := parts.Identity.Persons(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	admins := map[string]bool{}
	for _, p := range persons {
		if err := platform.CheckPerson(p); err != nil {
			t.Errorf("%+v: %v", p, err)
		}
		admins[p.Subject] = p.Admin
	}
	if !admins[house.Approver] || !admins[house.Other] || admins[house.Plain] || !admins[house.Service] {
		t.Errorf("administrators %v", admins)
	}
	household, err := parts.Identity.HouseholdPersons(t.Context())
	if err != nil || len(household) != 3 {
		t.Fatalf("household %+v, %v", household, err)
	}
	offered, err := parts.Channels.Channels(t.Context(), household)
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range offered {
		if err := platform.CheckCandidate(c); err != nil || house.PhoneOf(c.Owner) != c.Channel.Address {
			t.Errorf("%+v: %v", c, err)
		}
	}
	if house.PhoneOf(house.Service) != "" {
		t.Error("the gateway has a phone")
	}
}

func TestMessagesAndAnswers(t *testing.T) {
	h, c, parts := running(t, house.Options{})
	ch := phoneOf(t, house.Approver)
	send := func(m platform.Message) {
		t.Helper()
		if err := parts.Notifier.Send(t.Context(), ch, m); err != nil {
			t.Fatal(err)
		}
	}
	send(question("k1", "yes_1"))
	send(question("k1", "yes_2")) // replaces the first
	send(question("k2", "yes_3"))
	shown := func() []bool {
		var out []bool
		for _, n := range h.Notifications() {
			out = append(out, n.Shown)
		}
		return out
	}
	if got := shown(); !slices.Equal(got, []bool{false, true, true}) {
		t.Errorf("shown %v", got)
	}
	// Anyone may press, also something old: who counts is for the core to tell.
	if err := errors.Join(h.Press(house.Approver, "yes_2"), h.Press(house.Plain, "yes_1")); err != nil {
		t.Fatal(err)
	}
	if err := h.Dismiss(house.Approver, "k2"); err != nil {
		t.Fatal(err)
	}
	if got := shown(); !slices.Equal(got, []bool{false, false, false}) {
		t.Errorf("shown after the answers %v", got)
	}
	c.mu.Lock()
	wantAnswers := []platform.Answer{{Adapter: "house", User: house.Approver, Choice: "yes_2"}, {Adapter: "house", User: house.Plain, Choice: "yes_1"}}
	if !slices.Equal(c.answers, wantAnswers) || !slices.Equal(c.dismissed, []platform.Dismissal{{Adapter: "house", User: house.Approver, Key: "k2"}}) {
		t.Errorf("answers %+v, dismissed %+v", c.answers, c.dismissed)
	}
	c.mu.Unlock()
	send(question("k3", "yes_4"))
	if err := parts.Notifier.Clear(t.Context(), ch, "k3"); err != nil {
		t.Fatal(err)
	}
	if got := shown(); got[3] {
		t.Error("a removed message is still shown")
	}

	for name, tc := range map[string]struct{ got, want error }{
		"press of nobody":          {h.Press("nobody", "yes_1"), house.ErrUnknownPerson},
		"press of the gateway":     {h.Press(house.Service, "yes_1"), house.ErrUnknownPerson},
		"press of no choice":       {h.Press(house.Approver, "yes_9"), house.ErrUnknownChoice},
		"dismissal of nobody":      {h.Dismiss("nobody", "k1"), house.ErrUnknownPerson},
		"dismissal of what is not": {h.Dismiss(house.Approver, "k1"), house.ErrNotShown},
	} {
		if !errors.Is(tc.got, tc.want) {
			t.Errorf("%s: %v", name, tc.got)
		}
	}
	// An answer as it is, also to a message this house never had: the phone kept it from the
	// time before the gateway started again.
	c.mu.Lock()
	c.answers = nil
	c.mu.Unlock()
	if err := errors.Join(h.Answer(house.Approver, "yes_9"), h.Answer("nobody", "yes_2")); err != nil {
		t.Fatal(err)
	}
	c.mu.Lock()
	if want := []platform.Answer{{Adapter: "house", User: house.Approver, Choice: "yes_9"}, {Adapter: "house", User: "nobody", Choice: "yes_2"}}; !slices.Equal(c.answers, want) {
		t.Errorf("answers %+v, want %+v", c.answers, want)
	}
	c.mu.Unlock()
	send(question("k4", "yes_5"))
	if err := h.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if err := h.Press(house.Approver, "yes_5"); !errors.Is(err, house.ErrAway) {
		t.Errorf("press while away: %v", err)
	}
	if err := h.Answer(house.Approver, "yes_5"); !errors.Is(err, house.ErrAway) {
		t.Errorf("answer while away: %v", err)
	}
	if err := h.Dismiss(house.Approver, "k4"); !errors.Is(err, house.ErrAway) {
		t.Errorf("dismissal while away: %v", err)
	}
}

func TestMessagesThatAreRefused(t *testing.T) {
	h, _, parts := running(t, house.Options{})
	ch := phoneOf(t, house.Approver)
	with := func(edit func(*platform.Channel)) platform.Channel { c := ch; edit(&c); return c }
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		ch   platform.Channel
		m    platform.Message
		want error
	}{
		"no text":         {t.Context(), ch, platform.Message{}, platform.ErrInvalidMessage},
		"no channel":      {t.Context(), platform.Channel{}, question("k", "y"), platform.ErrInvalidChannel},
		"another adapter": {t.Context(), with(func(c *platform.Channel) { c.Adapter = "other" }), question("k", "y"), platform.ErrInvalidChannel},
		"no binding":      {t.Context(), with(func(c *platform.Channel) { c.Binding = "" }), question("k", "y"), platform.ErrUnreachableChannel},
		"another phone":   {t.Context(), with(func(c *platform.Channel) { c.Binding = "x" }), question("k", "y"), platform.ErrUnreachableChannel},
		"no such phone":   {t.Context(), with(func(c *platform.Channel) { c.Address = "phone_x" }), question("k", "y"), platform.ErrUnreachableChannel},
		"too late":        {gone, ch, question("k", "y"), context.Canceled},
	} {
		if err := parts.Notifier.Send(tc.ctx, tc.ch, tc.m); !errors.Is(err, tc.want) {
			t.Errorf("%s: %v, want %v", name, err, tc.want)
		}
	}
	if err := parts.Notifier.Clear(t.Context(), ch, ""); !errors.Is(err, platform.ErrInvalidMessage) {
		t.Errorf("removal without a key: %v", err)
	}
	if n := len(h.Notifications()); n != 0 {
		t.Errorf("%d messages arrived", n)
	}
}

func TestChannelsAreResolvedByAddressAndBinding(t *testing.T) {
	_, _, parts := running(t, house.Options{})
	ch := phoneOf(t, house.Other)
	with := func(address, binding string) platform.Channel {
		c := ch
		c.Address, c.Binding = address, binding
		return c
	}
	for name, tc := range map[string]struct {
		ask, now platform.Channel
		want     platform.ChannelState
	}{
		"bound":                     {ch, ch, platform.ChannelOK},
		"not bound":                 {with(ch.Address, ""), ch, platform.ChannelOK},
		"not bound, no such phone":  {with("phone_x", ""), with("phone_x", ""), platform.ChannelNoDevice},
		"the phone is gone":         {with("phone_x", "x"), with("phone_x", "x"), platform.ChannelMissing},
		"another phone took over":   {with(ch.Address, "x"), with(ch.Address, "x"), platform.ChannelMissing},
		"the phone has a new name":  {with("phone_x", ch.Binding), ch, platform.ChannelChanged},
		"two phones swapped theirs": {with(house.PhoneOf(house.Plain), ch.Binding), ch, platform.ChannelChanged},
	} {
		got, err := parts.Channels.Resolve(t.Context(), []platform.Channel{tc.ask})
		if err != nil || len(got) != 1 || got[0].State != tc.want || got[0].Channel != tc.now {
			t.Errorf("%s: %+v, %v, want %s at %+v", name, got, err, tc.want, tc.now)
		}
	}
	foreign := ch
	foreign.Adapter = "other"
	if _, err := parts.Channels.Resolve(t.Context(), []platform.Channel{foreign}); !errors.Is(err, platform.ErrInvalidChannel) {
		t.Errorf("foreign channel: %v", err)
	}
	if err := errors.Join(parts.Channels.CheckChannel(ch), house.CheckChannel(ch)); err != nil {
		t.Error(err)
	}
}

func TestTheBoard(t *testing.T) {
	h, _, parts := running(t, house.Options{})
	hint := platform.Message{Title: "A request waits", Body: "Open Home-Mandate"}
	if err := parts.Board.Ring(t.Context(), "b1", hint); err != nil {
		t.Fatal(err)
	}
	if got := h.Board(); len(got) != 1 || got["b1"].Title != hint.Title {
		t.Errorf("board %+v", got)
	}
	if left, err := parts.Board.Leftovers(t.Context()); err != nil || !slices.Equal(left, []string{"b1"}) {
		t.Errorf("leftovers %v, %v", left, err)
	}
	for name, err := range map[string]error{"no text": parts.Board.Ring(t.Context(), "b", platform.Message{}), "no key": parts.Board.Ring(t.Context(), "", hint),
		"choices": parts.Board.Ring(t.Context(), "b", question("", "y"))} {
		if !errors.Is(err, platform.ErrInvalidMessage) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := parts.Board.Clear(t.Context(), "b1"); err != nil || len(h.Board()) != 0 {
		t.Errorf("after clearing: %v, %v", h.Board(), err)
	}
}
