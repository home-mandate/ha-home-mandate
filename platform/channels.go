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
	// State says whether the channel can be chosen: ChannelOK (or empty) for one device
	// the adapter can deliver to, its Binding set where the adapter binds; otherwise
	// ChannelAmbiguous (more than one device may be behind the address), ChannelNoDevice
	// (no device has it) or ChannelUnsupported (the adapter cannot tell which device has
	// it). Such a candidate is shown, but not stored for anyone who does not have it yet;
	// it has no binding, owner or suggestion, and the address as name, so that nothing of
	// an arbitrary device is shown.
	State ChannelState `json:"state,omitempty"`
}

// Choosable tells whether c may be stored for a person who does not have it yet.
func (c ChannelCandidate) Choosable() bool {
	return c.State == "" || c.State == ChannelOK
}

// ChannelState is what an adapter finds behind a channel now (ChannelDirectory.Resolve).
type ChannelState string

// The states of a channel.
const (
	// ChannelOK: the channel reaches its device; messages go there.
	ChannelOK ChannelState = "ok"
	// ChannelMissing: the bound device is gone or switched off on the platform.
	ChannelMissing ChannelState = "missing"
	// ChannelAmbiguous: more than one device may be behind the address now.
	ChannelAmbiguous ChannelState = "ambiguous"
	// ChannelChanged: the bound device is there, but its address is another now (e.g. a
	// phone renamed). A device whose address changes is not trusted until an
	// administrator chooses it again: nothing is sent, and the core keeps the address
	// stored. ChannelStatus.Channel has the address now, if the adapter delivers to it.
	ChannelChanged ChannelState = "changed"
	// ChannelNoDevice: the channel is not bound, and no device has the address.
	ChannelNoDevice ChannelState = "no_device"
	// ChannelUnsupported: a device is there, but the platform does not offer its address,
	// or the address is none the adapter delivers to.
	ChannelUnsupported ChannelState = "unsupported"
	// ChannelNeedsChoice: the core's own state of a channel stored without binding whose
	// first look found no single device: it is never bound on its own, an administrator
	// chooses the device again. Adapters do not report it.
	ChannelNeedsChoice ChannelState = "needs_choice"
	// ChannelUnknown: the adapter could not ask the platform, or the platform cannot tell
	// yet, e.g. while it is starting. It is no look at the channel: the core stores
	// nothing for it.
	ChannelUnknown ChannelState = "unknown"
)

// Valid tells whether s is one of the states.
func (s ChannelState) Valid() bool {
	switch s {
	case ChannelOK, ChannelMissing, ChannelAmbiguous, ChannelChanged, ChannelNoDevice, ChannelUnsupported, ChannelNeedsChoice, ChannelUnknown:
		return true
	}
	return false
}

// ChannelStatus is a stored channel as the adapter finds it now. Channel is the channel as
// the adapter delivers to it: the same adapter and kind; in state ChannelOK the stored
// address and the binding, also one the adapter took on now for a channel stored without
// (exactly one device has the address), which the core stores at most on the channel's
// first look (ChannelNeedsChoice); in state ChannelChanged the address the bound device
// has now, which the core does not store, or still the stored address if the adapter
// delivers to none the device has now. Name is the device's name as the platform shows
// it, empty if unknown; untrusted text. BlockedBy is, in state ChannelAmbiguous, the
// adapter's identity of a device that may have the address too (never its name), empty
// if the adapter does not say.
type ChannelStatus struct {
	Channel   Channel      `json:"channel"`
	State     ChannelState `json:"state"`
	Name      string       `json:"name"`
	BlockedBy string       `json:"blocked_by,omitempty"`
}

// ChannelDirectory is how an adapter tells the core about the channels it can deliver to.
// Channels lists the candidates, in the adapter's order; household are the people the core
// counts, as Identity.HouseholdPersons reported them and in that order, and an adapter
// names only one of them as Owner: the last whose devices include the channel's device.
// Channels needs no second read of the people, so that one list of candidates reads them
// once. CheckChannel narrows platform.CheckChannel for the adapter: nil if it can deliver
// to ch (its own adapter and kind, an address and a binding of its form). The text of its
// error, without that of ErrInvalidChannel at its beginning, is shown to the person who
// typed the address: it says what the adapter takes. The core checks
// every channel it stores with it. Resolve tells of each stored channel of chs, all of
// this adapter, what is behind it now (ChannelStatus), one status per channel in their
// order; an error if it cannot ask the platform. All may be called from any goroutine.
// CheckChannel answers at once from the channel alone, without asking the platform: the
// core sets it no time limit.
type ChannelDirectory interface {
	Channels(ctx context.Context, household []HouseholdPerson) ([]ChannelCandidate, error)
	CheckChannel(ch Channel) error
	Resolve(ctx context.Context, chs []Channel) ([]ChannelStatus, error)
}

// CheckCandidate returns nil if c has the shape of the contract, else ErrInvalidChannel
// wrapped with the field: a channel CheckChannel admits, a name of valid UTF-8 of 1 to
// MaxNameBytes bytes, an owner of printable ASCII without space within MaxIDLength or
// none, and a state of a candidate: one that cannot be chosen without binding, owner and
// suggestion.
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
	case c.State != "" && c.State != ChannelOK && c.State != ChannelAmbiguous && c.State != ChannelNoDevice && c.State != ChannelUnsupported:
		field = "state"
	case !c.Choosable() && (c.Owner != "" || c.SuggestCritical || c.Channel.Binding != ""):
		field = "state"
	default:
		return nil
	}
	return fmt.Errorf("%w: %s", ErrInvalidChannel, field)
}
