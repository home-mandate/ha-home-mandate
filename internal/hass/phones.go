// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"fmt"
	"regexp"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// PhoneSource is what Phones reads of Home Assistant; *Client has it.
type PhoneSource interface {
	GetConfig(ctx context.Context) (HAConfig, error)
	NotifyServices(ctx context.Context) ([]string, error)
	ListEntities(ctx context.Context) ([]EntityEntry, error)
	ListDevices(ctx context.Context) ([]Device, error)
}

// Phones are the devices with Home Assistant's Companion App as push channels of this
// adapter (platform.ChannelDirectory): phones, tablets, the app on a Mac (phonebook.go).
type Phones struct {
	src  PhoneSource
	book *phoneBook
}

var _ platform.ChannelDirectory = Phones{}

// NewPhones returns the phones src reports, its device registry read as phoneBook keeps
// it.
func NewPhones(src PhoneSource) Phones {
	if src == nil {
		return Phones{}
	}
	return Phones{src: src, book: newPhoneBook(readPhones(src))}
}

// Phones returns the phones of c, with the view of the device registry its messages use.
func (c *Client) Phones() Phones { return Phones{src: c, book: c.phones} }

// Channels lists every notify service of the Companion App (get_services) as a push
// channel, in the order of the services. A service of exactly one phone (phonebook.go) is
// bound to it and named as Home Assistant shows the phone: the name the user gave it,
// else the registered one. Its owner is the last person of household whose devices (their
// device trackers, Identity.HouseholdPersons) include an entity of the phone; critical
// requests are suggested only for iOS (decision S11). A service that several phones may
// have is ambiguous, one that no phone has has no device, and one that only a phone of
// another service with the same letters and digits may have is unsupported: those have the
// service as name and nothing of any phone. The states are not read again: the household came from them; the
// registry is read again when Home Assistant offers other services than the view in hand
// was read with.
func (p Phones) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	services, err := p.src.NotifyServices(ctx)
	if err != nil {
		return nil, err
	}
	var entities []EntityEntry
	if len(household) > 0 { // only the owners need them, and the list is long
		if entities, err = p.src.ListEntities(ctx); err != nil {
			return nil, err
		}
	}
	if p.book.outdated(services) {
		p.book.invalidate()
	}
	view, err := p.book.current(ctx)
	if err != nil {
		return nil, err
	}
	owner := owners(household, entities)
	out := []platform.ChannelCandidate{}
	for _, service := range services {
		st := view.candidateStatus(pushChannel(service))
		c := platform.ChannelCandidate{Channel: st.Channel, Name: service, State: st.State}
		switch st.State {
		case platform.ChannelOK:
			d := view.byID[st.Channel.Binding]
			c.Name, c.SuggestCritical, c.Owner = phoneName(d), isIOS(d), owner[d.ID]
			if c.Name == "" {
				c.Name = service
			}
		case platform.ChannelMissing: // switched off: as if it had none
			c.State = platform.ChannelNoDevice
		}
		out = append(out, c)
	}
	return out, nil
}

// Resolve tells for each channel what is behind it now (phoneView.status): one of another
// adapter is unknown. It fails if the device registry cannot be read.
func (p Phones) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	view, err := p.book.current(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		out[i] = view.status(ch)
	}
	return out, nil
}

// owners maps the ID of a device to the subject of the last person of household tracking
// it.
func owners(household []platform.HouseholdPerson, entities []EntityEntry) map[string]string {
	deviceOfEntity := map[string]string{}
	for _, e := range entities {
		deviceOfEntity[e.EntityID] = e.DeviceID
	}
	owner := map[string]string{} // device ID => user ID
	for _, p := range household {
		for _, id := range p.Devices {
			if deviceOfEntity[id] != "" {
				owner[deviceOfEntity[id]] = p.Subject
			}
		}
	}
	return owner
}

// CheckChannel admits a push channel of this adapter whose address is a notify service of
// the Companion App (ValidNotifyService), the only ones Home-Mandate sends to.
func (Phones) CheckChannel(ch platform.Channel) error {
	return CheckChannel(ch)
}

// CheckChannel is Phones.CheckChannel: platform.CheckChannel, this adapter and kind push,
// an address ValidNotifyService admits, and a binding of the form of a registry ID or
// none. Errors wrap platform.ErrInvalidChannel; the one for the address is shown to the
// person who typed it (approver add), also for an empty one.
func CheckChannel(ch platform.Channel) error {
	switch {
	case ch.Adapter != AdapterName:
		return fmt.Errorf("%w: adapter", platform.ErrInvalidChannel)
	case ch.Kind != platform.ChannelPush:
		return fmt.Errorf("%w: kind", platform.ErrInvalidChannel)
	case !ValidNotifyService(ch.Address):
		return fmt.Errorf("%w: not a notify service of the Companion App like mobile_app_pixel_9", platform.ErrInvalidChannel)
	case ch.Binding != "" && !deviceIDPattern.MatchString(ch.Binding):
		return fmt.Errorf("%w: binding: an ID of the device registry", platform.ErrInvalidChannel)
	}
	return platform.CheckChannel(ch)
}

// deviceIDPattern admits the IDs of Home Assistant's device registry (32 hex digits so
// far) and other opaque IDs of that form; a binding is only ever compared with them.
var deviceIDPattern = regexp.MustCompile(`^[A-Za-z0-9_-]{1,64}$`)

// pushChannel is the channel of the notify service of a device.
func pushChannel(service string) platform.Channel {
	return platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush, Address: service}
}

// isIOS tells an iPhone or iPad: their app asks for unlocking before a notification
// button counts. The Mac app, Android and anything unknown do not.
func isIOS(d Device) bool {
	return d.Manufacturer == "Apple" && (strings.HasPrefix(d.Model, "iPhone") || strings.HasPrefix(d.Model, "iPad"))
}
