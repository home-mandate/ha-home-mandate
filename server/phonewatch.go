// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"maps"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// phoneLookEvery bounds how often a change of Home Assistant's phones makes the gateway
// look at the approvers' devices again (approval.Approvers.List): that binds the devices
// at their first resolution and warns of those that turned bad, without waiting for the
// next request.
const phoneLookEvery = 2 * time.Second

// phoneLookRetry is the wait before a look that failed is repeated.
const phoneLookRetry = 15 * time.Second

// phoneLookTimeout bounds one look.
const phoneLookTimeout = 30 * time.Second

// phoneWatch runs look after the phones changed (changed), at most once per period:
// changes meanwhile make one more look after it, never a storm. A look that reports false
// failed and is repeated after retry, or at the next change if that comes first.
type phoneWatch struct {
	kick         chan struct{}
	every, retry time.Duration
	look         func(ctx context.Context) bool
}

func newPhoneWatch(every time.Duration, look func(ctx context.Context) bool) *phoneWatch {
	return &phoneWatch{kick: make(chan struct{}, 1), every: every, retry: phoneLookRetry, look: look}
}

// changed tells that the phones may have changed; it never blocks (it runs on the
// client's read loop).
func (w *phoneWatch) changed() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// run looks after each change, and again after a look that failed, until ctx ends.
func (w *phoneWatch) run(ctx context.Context) {
	var again <-chan time.Time // after a look that failed; nil otherwise
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
		case <-again:
		}
		again = nil
		if !w.look(ctx) {
			again = time.After(w.retry)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(w.every):
		}
	}
}

// approverPhone names a stored device of an approver.
type approverPhone struct {
	user, adapter, kind, address string
}

// phoneFound is what a look found behind a stored device, as far as the settings show it.
type phoneFound struct {
	state         platform.ChannelState
	name, binding string
}

// phoneLooks remembers what the last look that worked found: the approvers' devices, and
// the phones offered for a choice. Only the goroutine of phoneWatch.run uses it.
type phoneLooks struct {
	last    map[approverPhone]phoneFound
	offered map[string]string
}

// differs takes over what a look found (list, and the phones offered for a choice as
// offeredPhones gives them, nil if they were not asked for: anyWaiting) and reports whether
// that is something else than the look before found: another state, name or binding of a
// device, other devices, or other phones to choose, e.g. a renamed one under its new
// service or name. The first look differs if there is a device or a phone.
func (l *phoneLooks) differs(list []approval.Approver, offered map[string]string) bool {
	found := map[approverPhone]phoneFound{}
	for _, ap := range list {
		for _, d := range ap.Devices {
			ch := d.Channel
			found[approverPhone{ap.UserID, ch.Adapter, string(ch.Kind), ch.Address}] = phoneFound{d.State, d.Name, ch.Binding}
		}
	}
	changed := !maps.Equal(found, l.last) || !maps.Equal(offered, l.offered)
	l.last, l.offered = found, offered
	return changed
}

// anyWaiting tells whether anyone may wait for a phone to choose: for a device of list that
// gets nothing until then, or in the settings, which offer the phones for a person or a
// device to add at any time, also while nobody has a device. Only while a device is unknown
// and none waits nobody does: the adapter cannot be asked, for the phones to choose neither.
func anyWaiting(list []approval.Approver) bool {
	unknown := false
	for _, ap := range list {
		for _, d := range ap.Devices {
			switch d.State {
			case platform.ChannelOK:
			case platform.ChannelUnknown:
				unknown = true
			default:
				return true
			}
		}
	}
	return !unknown
}

// offeredPhones are the phones channels offers for a choice, by binding: the address and the
// name of each, which the settings show, in one text (an address has no line break).
func offeredPhones(ctx context.Context, channels platform.ChannelDirectory) (map[string]string, error) {
	candidates, err := channels.Channels(ctx, nil)
	if err != nil {
		return nil, err
	}
	offered := map[string]string{}
	for _, c := range candidates {
		if c.State == platform.ChannelOK {
			offered[c.Channel.Binding] = c.Channel.Address + "\n" + c.Name
		}
	}
	return offered, nil
}
