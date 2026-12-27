// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"fmt"
	"strings"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/textfold"
)

// PhoneSource is what Phones reads of Home Assistant; *Client has it.
type PhoneSource interface {
	GetStates(ctx context.Context) ([]State, error)
	NotifyServices(ctx context.Context) ([]string, error)
	ListEntities(ctx context.Context) ([]EntityEntry, error)
	ListDevices(ctx context.Context) ([]Device, error)
}

// Phones are the devices with Home Assistant's Companion App as push channels of this
// adapter (platform.ChannelDirectory): phones, tablets, the app on a Mac.
type Phones struct{ src PhoneSource }

var _ platform.ChannelDirectory = Phones{}

// NewPhones returns the phones src reports.
func NewPhones(src PhoneSource) Phones { return Phones{src: src} }

// Phones returns the phones of c.
func (c *Client) Phones() Phones { return Phones{src: c} }

// Channels lists every notify service of the Companion App (get_services) as a push
// channel, in the order of the services. A device's notify service is mobile_app_<slug of
// its registered name>; its name is the one the user gave it, else the registered one,
// and the service itself for a service without a device. Its owner is the user of the
// last person (person.*) in the order of the states whose device trackers include an
// entity of the device and whose user person admits; critical requests are suggested
// only for iOS (decision S11).
//
// The core reads the states as well, for the people themselves (internal/api people):
// two reads per list of candidates until people discovery moves into this adapter with
// the person model (#238 step 6).
func (p Phones) Channels(ctx context.Context, person func(user string) bool) ([]platform.ChannelCandidate, error) {
	states, err := p.src.GetStates(ctx)
	if err != nil {
		return nil, err
	}
	services, err := p.src.NotifyServices(ctx)
	if err != nil {
		return nil, err
	}
	entities, err := p.src.ListEntities(ctx)
	if err != nil {
		return nil, err
	}
	devices, err := p.src.ListDevices(ctx)
	if err != nil {
		return nil, err
	}
	owner := owners(states, entities, person)
	byService := map[string]Device{}
	for _, d := range devices {
		if d.Name != "" {
			byService[notifyAppPrefix+slugify(d.Name)] = d
		}
	}
	out := []platform.ChannelCandidate{}
	for _, service := range services {
		c := platform.ChannelCandidate{Channel: pushChannel(service), Name: service}
		if d, ok := byService[service]; ok {
			c.Name = d.Name
			if d.NameByUser != "" {
				c.Name = d.NameByUser
			}
			c.SuggestCritical = isIOS(d)
			c.Owner = owner[d.ID]
		}
		out = append(out, c)
	}
	return out, nil
}

// owners maps the ID of a device to the user of the last person tracking it whose user
// person admits.
func owners(states []State, entities []EntityEntry, person func(string) bool) map[string]string {
	deviceOfEntity := map[string]string{}
	for _, e := range entities {
		deviceOfEntity[e.EntityID] = e.DeviceID
	}
	owner := map[string]string{} // device ID => user ID
	for _, st := range states {
		if !strings.HasPrefix(st.EntityID, "person.") {
			continue
		}
		user, _ := st.Attributes["user_id"].(string)
		if !person(user) {
			continue
		}
		trackers, _ := st.Attributes["device_trackers"].([]any)
		for _, t := range trackers {
			if id, ok := t.(string); ok && deviceOfEntity[id] != "" {
				owner[deviceOfEntity[id]] = user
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
// and an address ValidNotifyService admits. Errors wrap platform.ErrInvalidChannel.
func CheckChannel(ch platform.Channel) error {
	if err := platform.CheckChannel(ch); err != nil {
		return err
	}
	switch {
	case ch.Adapter != AdapterName:
		return fmt.Errorf("%w: adapter", platform.ErrInvalidChannel)
	case ch.Kind != platform.ChannelPush:
		return fmt.Errorf("%w: kind", platform.ErrInvalidChannel)
	case !ValidNotifyService(ch.Address):
		return fmt.Errorf("%w: address: a notify service of the Companion App (mobile_app_…)", platform.ErrInvalidChannel)
	}
	return nil
}

// pushChannel is the channel of the notify service of a device.
func pushChannel(service string) platform.Channel {
	return platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush, Address: service}
}

// isIOS tells an iPhone or iPad: their app asks for unlocking before a notification
// button counts. The Mac app, Android and anything unknown do not.
func isIOS(d Device) bool {
	return d.Manufacturer == "Apple" && (strings.HasPrefix(d.Model, "iPhone") || strings.HasPrefix(d.Model, "iPad"))
}

// slugify is Home Assistant's slugify with "_" for the notify service of a Companion
// App: letters without accents in lower case, everything else joined into "_".
func slugify(name string) string {
	var b strings.Builder
	sep := false
	for _, r := range textfold.Fold(name) {
		if r >= 'a' && r <= 'z' || r >= '0' && r <= '9' {
			if sep && b.Len() > 0 {
				b.WriteByte('_')
			}
			sep = false
			b.WriteRune(r)
			continue
		}
		sep = true
	}
	return b.String()
}
