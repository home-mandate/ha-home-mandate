// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// phone is a phone people get messages on.
type phone struct{ address, binding, name, owner string }

// phones are the phones of the house, one for each person.
func phones() []phone {
	return []phone{
		{address: "phone_approver", binding: "house-phone-1", name: "Phone of the approver", owner: Approver},
		{address: "phone_other", binding: "house-phone-2", name: "Phone of the other", owner: Other},
		{address: "phone_plain", binding: "house-phone-3", name: "Phone of the user", owner: Plain},
	}
}

// PhoneOf is the address of the phone of the person subject, empty if they have none.
func PhoneOf(subject string) string {
	for _, p := range phones() {
		if p.owner == subject {
			return p.address
		}
	}
	return ""
}

func (p phone) channel() platform.Channel {
	return platform.Channel{Adapter: Name, Kind: platform.ChannelPush, Address: p.address, Binding: p.binding}
}

// phoneAt is the phone at the address of ch.
func phoneAt(ch platform.Channel) (phone, bool) {
	list := phones()
	i := slices.IndexFunc(list, func(p phone) bool { return platform.SameDevice(p.channel(), ch) })
	if i < 0 {
		return phone{}, false
	}
	return list[i], true
}

// Notification is a message a phone got.
type Notification struct {
	Phone   string           `json:"phone"` // its address
	Message platform.Message `json:"message"`
	// Shown is false once it was removed, answered, dismissed or replaced by another with the
	// same key.
	Shown bool `json:"shown"`
}

// notifications are all messages the phones got, in order.
type notifications []Notification

// hide marks the messages with key on the phone address as gone.
func (n notifications) hide(address, key string) {
	for i := range n {
		if n[i].Phone == address && key != "" && n[i].Message.Key == key {
			n[i].Shown = false
		}
	}
}

// Notifications are copies of all messages the phones got, in order.
func (h *House) Notifications() []Notification {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := slices.Clone([]Notification(h.phone))
	for i := range out {
		out[i].Message.Choices = slices.Clone(out[i].Message.Choices)
	}
	return out
}

// The errors of an answer.
var (
	ErrUnknownPerson = errors.New("house: unknown person")
	ErrUnknownChoice = errors.New("house: no phone ever showed this choice")
	ErrNotShown      = errors.New("house: the phone does not show it")
)

// Press reports that subject made the choice with the ID choice, on whatever phone: who may
// answer is for the core to tell. A choice that was offered once can be made again later,
// as on a phone that missed its removal.
func (h *House) Press(subject, choice string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := person(subject); !ok {
		return fmt.Errorf("%w: %q", ErrUnknownPerson, subject)
	}
	i := slices.IndexFunc(h.phone, func(n Notification) bool {
		return slices.ContainsFunc(n.Message.Choices, func(c platform.Choice) bool { return c.ID == choice })
	})
	if i < 0 {
		return ErrUnknownChoice
	}
	if h.away() {
		return ErrAway // the answer is lost
	}
	h.phone.hide(PhoneOf(subject), h.phone[i].Message.Key)
	h.host.Answered(platform.Answer{Adapter: Name, User: subject, Choice: choice})
	h.changed()
	return nil
}

// Answer reports an answer as it is, without a look at the phones or the people: also one to
// a message this house never had, as from a phone that kept it while the gateway started
// again.
func (h *House) Answer(subject, choice string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.away() {
		return ErrAway
	}
	h.host.Answered(platform.Answer{Adapter: Name, User: subject, Choice: choice})
	h.changed()
	return nil
}

// Dismiss reports that subject removed the message with key from their phone without an
// answer.
func (h *House) Dismiss(subject, key string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if _, ok := person(subject); !ok {
		return fmt.Errorf("%w: %q", ErrUnknownPerson, subject)
	}
	if !slices.ContainsFunc(h.phone, func(n Notification) bool { return n.Shown && n.Phone == PhoneOf(subject) && n.Message.Key == key }) {
		return ErrNotShown
	}
	if h.away() {
		return ErrAway
	}
	h.phone.hide(PhoneOf(subject), key)
	h.host.Dismissed(platform.Dismissal{Adapter: Name, User: subject, Key: key})
	h.changed()
	return nil
}

// notifier delivers messages to the phones (platform.Notifier).
type notifier struct{ h *House }

// deliver lets edit change the messages on the phone of ch, whose address it gets: the
// channel must be one of the house, bound to the phone that has its address.
func (n notifier) deliver(ctx context.Context, ch platform.Channel, edit func(address string)) error {
	if err := checkChannel(ch); err != nil {
		return err
	}
	n.h.mu.Lock()
	defer n.h.mu.Unlock()
	if err := n.h.reached(ctx); err != nil {
		return fmt.Errorf("%w: %w", platform.ErrUncheckedChannel, err)
	}
	if p, ok := phoneAt(ch); !ok || ch.Binding != p.binding {
		return platform.ErrUnreachableChannel
	}
	edit(ch.Address)
	n.h.changed()
	return nil
}

func (n notifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if err := platform.CheckMessage(m); err != nil {
		return err
	}
	m.Choices = slices.Clone(m.Choices)
	return n.deliver(ctx, ch, func(address string) {
		n.h.phone.hide(address, m.Key)
		n.h.phone = append(n.h.phone, Notification{Phone: address, Message: m, Shown: true})
	})
}

func (n notifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return n.deliver(ctx, ch, func(address string) { n.h.phone.hide(address, key) })
}

// checkKey refuses a key no message can have, and none.
func checkKey(key string) error {
	if key == "" {
		return fmt.Errorf("%w: key", platform.ErrInvalidMessage)
	}
	return platform.CheckMessage(platform.Message{Key: key, Body: "a body, for the check"})
}

// checkChannel is the check without asking the house: a push channel of this adapter.
func checkChannel(ch platform.Channel) error {
	if err := platform.CheckChannel(ch); err != nil {
		return err
	}
	if ch.Adapter != Name || ch.Kind != platform.ChannelPush {
		return fmt.Errorf("%w: not a phone of the house", platform.ErrInvalidChannel)
	}
	return nil
}

// CheckChannel is the check of a stored channel, for the program's command line.
func CheckChannel(ch platform.Channel) error { return checkChannel(ch) }

// channels are the phones as channels (platform.ChannelDirectory).
type channels struct{ h *House }

func (c channels) CheckChannel(ch platform.Channel) error { return checkChannel(ch) }

func (c channels) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	if err := c.h.reachable(ctx); err != nil {
		return nil, err
	}
	var out []platform.ChannelCandidate
	for _, p := range phones() {
		candidate := platform.ChannelCandidate{Channel: p.channel(), Name: p.name, State: platform.ChannelOK}
		for _, member := range household {
			if slices.Contains(member.Devices, p.binding) {
				candidate.Owner = member.Subject
			}
		}
		out = append(out, candidate)
	}
	return out, nil
}

func (c channels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	if err := c.h.reachable(ctx); err != nil {
		return nil, err
	}
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		if err := checkChannel(ch); err != nil {
			return nil, err
		}
		out[i] = status(ch)
	}
	return out, nil
}

// status is what is behind ch now: a bound channel stands for its phone, whatever the
// address; one without a binding for the phone at the address.
func status(ch platform.Channel) platform.ChannelStatus {
	if ch.Binding == "" {
		if p, ok := phoneAt(ch); ok {
			return platform.ChannelStatus{Channel: p.channel(), State: platform.ChannelOK, Name: p.name}
		}
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelNoDevice}
	}
	list := phones()
	i := slices.IndexFunc(list, func(p phone) bool { return p.binding == ch.Binding })
	switch {
	case i < 0:
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelMissing}
	case !platform.SameDevice(list[i].channel(), ch):
		return platform.ChannelStatus{Channel: list[i].channel(), State: platform.ChannelChanged, Name: list[i].name}
	}
	return platform.ChannelStatus{Channel: list[i].channel(), State: platform.ChannelOK, Name: list[i].name}
}

// board are the hints shown in the house itself, by key.
type board map[string]platform.Message

// hints is the board (platform.Board).
type hints struct{ h *House }

func (b hints) Ring(ctx context.Context, key string, m platform.Message) error {
	if err := platform.CheckMessage(m); err != nil {
		return err
	}
	if len(m.Choices) > 0 {
		return fmt.Errorf("%w: a hint has no choices", platform.ErrInvalidMessage)
	}
	if err := checkKey(key); err != nil {
		return err
	}
	return b.change(ctx, func(next board) { next[key] = m })
}

func (b hints) Clear(ctx context.Context, key string) error {
	if err := checkKey(key); err != nil {
		return err
	}
	return b.change(ctx, func(next board) { delete(next, key) })
}

func (b hints) change(ctx context.Context, edit func(board)) error {
	b.h.mu.Lock()
	defer b.h.mu.Unlock()
	if err := b.h.reached(ctx); err != nil {
		return err
	}
	if b.h.board == nil {
		b.h.board = board{}
	}
	edit(b.h.board)
	b.h.changed()
	return nil
}

func (b hints) Leftovers(ctx context.Context) ([]string, error) {
	if err := b.h.reachable(ctx); err != nil {
		return nil, err
	}
	return slices.Sorted(maps.Keys(b.h.Board())), nil
}

// Board is a copy of the hints shown now, by key.
func (h *House) Board() map[string]platform.Message {
	h.mu.Lock()
	defer h.mu.Unlock()
	return maps.Clone(h.board)
}
