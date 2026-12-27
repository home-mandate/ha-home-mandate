// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// DefaultAdapter is the adapter a Notifier delivers for when it names none.
const DefaultAdapter = "fake"

// ErrOtherAdapter refuses a channel of another adapter than the Notifier's.
var ErrOtherAdapter = errors.New("fake: channel of another adapter")

// Delivery is a message a Notifier delivered.
type Delivery struct {
	Channel platform.Channel
	Message platform.Message
}

// Removal is a message a Notifier removed from a device.
type Removal struct {
	Channel platform.Channel
	Key     string
}

// Notifier delivers messages for tests: it refuses a channel or a message that does not
// pass platform.CheckChannel and CheckMessage, a channel of another adapter, and what Fail
// refuses, and records the rest. Press and Dismiss then report a person's answer to a
// delivered message to an inbox, as the adapter would. It is safe for concurrent use.
type Notifier struct {
	// Adapter is the adapter it delivers for; empty means DefaultAdapter. Set it before
	// the first Send.
	Adapter string
	// Fail, if set, returns the error a delivery to or a removal from ch fails with, nil
	// to go on. Set it before the first Send.
	Fail func(ch platform.Channel) error

	mu      sync.Mutex
	sent    []Delivery
	cleared []Removal
	changed chan struct{} // closed and replaced with every record
}

var _ platform.Notifier = (*Notifier)(nil)

// Name returns the adapter the notifier delivers for.
func (n *Notifier) Name() string {
	if n.Adapter == "" {
		return DefaultAdapter
	}
	return n.Adapter
}

// Send records m for ch, or refuses it as Notifier describes.
func (n *Notifier) Send(_ context.Context, ch platform.Channel, m platform.Message) error {
	if err := n.check(ch); err != nil {
		return err
	}
	if err := platform.CheckMessage(m); err != nil {
		return err
	}
	m.Choices = slices.Clone(m.Choices)
	n.record(func() { n.sent = append(n.sent, Delivery{ch, m}) })
	return nil
}

// Clear records the removal of key from ch, or refuses it as Notifier describes.
func (n *Notifier) Clear(_ context.Context, ch platform.Channel, key string) error {
	if err := n.check(ch); err != nil {
		return err
	}
	if err := platform.CheckMessage(platform.Message{Key: key, Body: "-"}); err != nil || key == "" {
		return fmt.Errorf("%w: key", platform.ErrInvalidMessage)
	}
	n.record(func() { n.cleared = append(n.cleared, Removal{ch, key}) })
	return nil
}

func (n *Notifier) check(ch platform.Channel) error {
	if err := platform.CheckChannel(ch); err != nil {
		return err
	}
	if ch.Adapter != n.Name() {
		return ErrOtherAdapter
	}
	if n.Fail != nil {
		return n.Fail(ch)
	}
	return nil
}

func (n *Notifier) record(f func()) {
	n.mu.Lock()
	defer n.mu.Unlock()
	f()
	if n.changed != nil {
		close(n.changed)
		n.changed = nil
	}
}

// Sent returns copies of the messages delivered so far, in order.
func (n *Notifier) Sent() []Delivery {
	n.mu.Lock()
	defer n.mu.Unlock()
	out := slices.Clone(n.sent)
	for i := range out {
		out[i].Message.Choices = slices.Clone(out[i].Message.Choices)
	}
	return out
}

// Cleared returns the removals so far, in order.
func (n *Notifier) Cleared() []Removal {
	n.mu.Lock()
	defer n.mu.Unlock()
	return slices.Clone(n.cleared)
}

// WaitSent waits until at least count messages were delivered and returns them, or
// returns ctx's error once it ends.
func (n *Notifier) WaitSent(ctx context.Context, count int) ([]Delivery, error) {
	for {
		n.mu.Lock()
		if len(n.sent) >= count {
			n.mu.Unlock()
			return n.Sent(), nil
		}
		if n.changed == nil {
			n.changed = make(chan struct{})
		}
		changed := n.changed
		n.mu.Unlock()
		select {
		case <-changed:
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}
}

// Press reports to inbox that user made the choice i of d, as the adapter does.
func (n *Notifier) Press(inbox platform.Inbox, user string, d Delivery, i int) {
	inbox.Answered(platform.Answer{Adapter: n.Name(), User: user, Choice: d.Message.Choices[i].ID})
}

// Dismiss reports to inbox that user removed d from their device without answering.
func (n *Notifier) Dismiss(inbox platform.Inbox, user string, d Delivery) {
	inbox.Dismissed(platform.Dismissal{Adapter: n.Name(), User: user, Key: d.Message.Key})
}

// Ring is a hint a Board showed.
type Ring struct {
	Key     string
	Message platform.Message
}

// Board shows hints for tests: it refuses a message with choices or one that does not
// pass platform.CheckMessage, records what it showed and removed, and lists as leftovers
// the keys still shown: those in Left and those rung, unless removed since. It is safe for
// concurrent use.
type Board struct {
	// Left are the keys shown before the test, e.g. after a crash. Set it before the first
	// call.
	Left []string

	mu      sync.Mutex
	rung    []Ring
	cleared []string
	shown   map[string]bool // nil until the first call, then Left and what was rung
}

// showing returns the keys shown; b.mu is held.
func (b *Board) showing() map[string]bool {
	if b.shown == nil {
		b.shown = map[string]bool{}
		for _, k := range b.Left {
			b.shown[k] = true
		}
	}
	return b.shown
}

var _ platform.Board = (*Board)(nil)

// Ring records m under key.
func (b *Board) Ring(_ context.Context, key string, m platform.Message) error {
	if err := platform.CheckMessage(m); err != nil {
		return err
	}
	if len(m.Choices) > 0 || key == "" {
		return fmt.Errorf("%w: a hint on the board has a key and no choices", platform.ErrInvalidMessage)
	}
	b.mu.Lock()
	defer b.mu.Unlock()
	b.rung = append(b.rung, Ring{key, m})
	b.showing()[key] = true
	return nil
}

// Clear records the removal of key.
func (b *Board) Clear(_ context.Context, key string) error {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.cleared = append(b.cleared, key)
	delete(b.showing(), key)
	return nil
}

// Leftovers returns the keys still shown, sorted.
func (b *Board) Leftovers(context.Context) ([]string, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := slices.Sorted(maps.Keys(b.showing()))
	return out, nil
}

// Rung returns the hints shown so far, in order.
func (b *Board) Rung() []Ring {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.rung)
}

// Removed returns the keys removed so far, in order.
func (b *Board) Removed() []string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return slices.Clone(b.cleared)
}

// InboxJSON returns an inbox that passes every answer and dismissal to inbox through
// encoding/json, as the wire from an adapter in another process will; what does not come
// back the same is reported to tb, as with JSON.
func InboxJSON(tb testing.TB, inbox platform.Inbox) platform.Inbox {
	return jsonInbox{tb: tb, inbox: inbox}
}

type jsonInbox struct {
	tb    testing.TB
	inbox platform.Inbox
}

func (j jsonInbox) Answered(a platform.Answer)     { j.inbox.Answered(trip(j.tb, a)) }
func (j jsonInbox) Dismissed(d platform.Dismissal) { j.inbox.Dismissed(trip(j.tb, d)) }
