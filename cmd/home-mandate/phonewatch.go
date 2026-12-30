// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"maps"
	"slices"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// phoneLookEvery bounds how often a change of Home Assistant's phones makes the gateway
// look at the approvers' devices again (approval.Approvers.List): that binds the devices
// at their first resolution and warns of those that turned bad, without waiting for the
// next request.
const phoneLookEvery = 2 * time.Second

// phoneLookTimeout bounds one look.
const phoneLookTimeout = 30 * time.Second

// phoneWatch runs look after the phones changed (changed), at most once per period:
// changes meanwhile make one more look after it, never a storm.
type phoneWatch struct {
	kick  chan struct{}
	every time.Duration
	look  func(ctx context.Context)
}

func newPhoneWatch(every time.Duration, look func(ctx context.Context)) *phoneWatch {
	return &phoneWatch{kick: make(chan struct{}, 1), every: every, look: look}
}

// changed tells that the phones may have changed; it never blocks (it runs on the
// client's read loop).
func (w *phoneWatch) changed() {
	select {
	case w.kick <- struct{}{}:
	default:
	}
}

// run looks after each change until ctx ends.
func (w *phoneWatch) run(ctx context.Context) {
	for {
		select {
		case <-ctx.Done():
			return
		case <-w.kick:
		}
		w.look(ctx)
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
	// again: a changed phone can be chosen again (its new service is offered).
	again bool
}

// phoneLooks remembers what the last look found. Only the goroutine of phoneWatch.run
// uses it.
type phoneLooks struct {
	last map[approverPhone]phoneFound
}

// differs takes over what a look found (list, and the phones offered for a choice by
// their binding) and reports whether that is something else than the look before found:
// another state, name or binding of a device, a changed phone that can be chosen again now
// or no longer, or other devices. The first look differs if there is a device.
func (l *phoneLooks) differs(list []approval.Approver, offered map[string]bool) bool {
	found := map[approverPhone]phoneFound{}
	for _, ap := range list {
		for _, d := range ap.Devices {
			ch := d.Channel
			found[approverPhone{ap.UserID, ch.Adapter, string(ch.Kind), ch.Address}] = phoneFound{d.State, d.Name, ch.Binding,
				d.State == platform.ChannelChanged && offered[ch.Binding]}
		}
	}
	changed := !maps.Equal(found, l.last)
	l.last = found
	return changed
}

// anyChanged tells whether a device of list has state changed.
func anyChanged(list []approval.Approver) bool {
	return slices.ContainsFunc(list, func(ap approval.Approver) bool {
		return slices.ContainsFunc(ap.Devices, func(d approval.Device) bool { return d.State == platform.ChannelChanged })
	})
}

// offeredPhones are the bindings of the phones channels offers for a choice.
func offeredPhones(ctx context.Context, channels platform.ChannelDirectory) (map[string]bool, error) {
	candidates, err := channels.Channels(ctx, nil)
	if err != nil {
		return nil, err
	}
	offered := map[string]bool{}
	for _, c := range candidates {
		if c.State == platform.ChannelOK {
			offered[c.Channel.Binding] = true
		}
	}
	return offered, nil
}
