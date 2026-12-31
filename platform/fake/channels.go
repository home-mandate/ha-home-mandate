// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"fmt"
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Channels lists the channels of Devices for tests: each is a device with its own binding,
// and a stored channel is resolved by its address. It does not change after the first call.
type Channels struct {
	Devices []platform.ChannelCandidate
}

var _ platform.ChannelDirectory = Channels{}

// Channels returns a copy of the devices.
func (c Channels) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return slices.Clone(c.Devices), nil
}

// CheckChannel admits every channel of the contract.
func (c Channels) CheckChannel(ch platform.Channel) error { return platform.CheckChannel(ch) }

// Resolve finds each channel's device by its address: ok with the device's binding, missing
// if the channel is bound to another, no_device without one.
func (c Channels) Resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		if err := platform.CheckChannel(ch); err != nil {
			return nil, fmt.Errorf("fake: channel %d: %w", i, err)
		}
		out[i] = c.resolve(ch)
	}
	return out, nil
}

func (c Channels) resolve(ch platform.Channel) platform.ChannelStatus {
	for _, d := range c.Devices {
		if !platform.SameDevice(d.Channel, ch) {
			continue
		}
		if ch.Binding != "" && ch.Binding != d.Channel.Binding {
			return platform.ChannelStatus{Channel: ch, State: platform.ChannelMissing}
		}
		return platform.ChannelStatus{Channel: d.Channel, State: platform.ChannelOK, Name: d.Name}
	}
	return platform.ChannelStatus{Channel: ch, State: platform.ChannelNoDevice}
}
