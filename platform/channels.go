// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"fmt"
	"unicode/utf8"
)

// ChannelCandidate is a channel an adapter offers for a person's settings: a device the
// adapter can deliver messages to, with what the settings show of it.
type ChannelCandidate struct {
	Channel Channel `json:"channel"`
	// Name is the device's name as the platform shows it to people; untrusted text.
	Name string `json:"name"`
	// SuggestCritical tells whether the device asks for unlocking before a choice counts
	// (an iPhone or iPad), so that the settings propose it for critical requests.
	SuggestCritical bool `json:"suggest_critical"`
	// Owner is the platform's ID of the user whose device it is, empty if the platform
	// does not say. Only meaningful within the channel's adapter.
	Owner string `json:"owner"`
}

// ChannelDirectory is how an adapter tells the core about the channels it can deliver to.
// Channels lists the candidates, in the adapter's order; household are the people the core
// counts, as Identity.HouseholdPersons reported them and in that order, and an adapter
// names only one of them as Owner: the last whose devices include the channel's device.
// Channels needs no second read of the people, so that one list of candidates reads them
// once. CheckChannel narrows platform.CheckChannel for the adapter: nil if it can deliver
// to ch (its own adapter and kind, an address of its form). The core checks every channel
// it stores with it. Both may be called from any goroutine.
type ChannelDirectory interface {
	Channels(ctx context.Context, household []HouseholdPerson) ([]ChannelCandidate, error)
	CheckChannel(ch Channel) error
}

// CheckCandidate returns nil if c has the shape of the contract, else ErrInvalidChannel
// wrapped with the field: a channel CheckChannel admits, a name of valid UTF-8 of 1 to
// MaxNameBytes bytes, and an owner of printable ASCII without space within MaxIDLength
// or none.
func CheckCandidate(c ChannelCandidate) error {
	if err := CheckChannel(c.Channel); err != nil {
		return err
	}
	field := ""
	switch {
	case c.Name == "" || len(c.Name) > MaxNameBytes || !utf8.ValidString(c.Name):
		field = "name"
	case c.Owner != "" && !identifier(c.Owner, MaxIDLength):
		field = "owner"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidChannel, field)
}
