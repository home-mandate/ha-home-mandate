// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// A phone is a device of the device registry with an identifier of the Companion App
// (domain mobile_app). Home Assistant gives it the notify service slugify("mobile_app_" +
// name), with the registry's name, which the app sets when it registers and whenever it
// is renamed in the app (update_registration); a name given in Home Assistant's interface
// is name_by_user and changes nothing. Two phones of the same service are no error to Home
// Assistant: the one set up last gets it, silently, and after a reload maybe the other.
// So a service is a phone only while exactly one phone may have it, and a channel is bound
// to its phone by the registry's ID of the device (platform.Channel.Binding).

// appDomain is the integration of the Companion App.
const appDomain = "mobile_app"

// phoneBookTTL bounds how long a view of the registry is used without a change seen
// (device_registry_updated, a new connection): if an event got lost, the next message
// after it reads the registry again.
const phoneBookTTL = 30 * time.Second

// isPhone tells a device of the Companion App.
func isPhone(d Device) bool {
	return slices.ContainsFunc(d.Identifiers, func(id [2]string) bool { return id[0] == appDomain })
}

// phoneView is the phones of one read of the device registry.
type phoneView struct {
	// byID are the phones by registry ID; a phone with an ID given twice is in neither.
	byID map[string]Device
	// byService are the phones whose names derive a service, disabled ones too: Home
	// Assistant may set one up again at any time.
	byService map[string][]Device
	// unsure are the phones whose names derive no service exactly (mayDerive).
	unsure []Device
}

func newPhoneView(devices []Device) *phoneView {
	v := &phoneView{byID: map[string]Device{}, byService: map[string][]Device{}}
	twice := map[string]bool{}
	for _, d := range devices {
		if !isPhone(d) {
			continue
		}
		if _, ok := v.byID[d.ID]; ok {
			twice[d.ID] = true
		}
		v.byID[d.ID] = d
		if s, ok := serviceOfName(d.Name); ok {
			v.byService[s] = append(v.byService[s], d)
		} else {
			v.unsure = append(v.unsure, d)
		}
	}
	for id := range twice {
		delete(v.byID, id)
	}
	return v
}

// behind returns the phones that derive service, and the number of phones that may have
// it as far as their names tell (unsure).
func (v *phoneView) behind(service string) (exact []Device, unsure int) {
	for _, d := range v.unsure {
		if mayDerive(d.Name, service) {
			unsure++
		}
	}
	return v.byService[service], unsure
}

// status is what is behind ch now (platform.ChannelDirectory.Resolve). A bound channel
// follows its phone to the service its name derives now, if no other phone may have it.
// An unbound one is bound to the one phone of its address, if there is exactly one.
func (v *phoneView) status(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch, State: platform.ChannelUnknown}
	if CheckChannel(ch) != nil {
		return st
	}
	if ch.Binding == "" {
		return v.unboundStatus(ch)
	}
	d, ok := v.byID[ch.Binding]
	if !ok {
		st.State = platform.ChannelMissing
		return st
	}
	st.Name = phoneName(d)
	service, derived := serviceOfName(d.Name)
	switch {
	case d.DisabledBy != "":
		st.State = platform.ChannelMissing
	case !derived || !ValidNotifyService(service):
		st.State = platform.ChannelUnsupported
	default:
		exact, unsure := v.behind(service)
		if len(exact) != 1 || unsure > 0 {
			st.State = platform.ChannelAmbiguous
			return st
		}
		st.State, st.Channel.Address = platform.ChannelOK, service
	}
	return st
}

func (v *phoneView) unboundStatus(ch platform.Channel) platform.ChannelStatus {
	st := platform.ChannelStatus{Channel: ch}
	exact, unsure := v.behind(ch.Address)
	switch {
	case len(exact)+unsure > 1 || len(exact) == 1 && v.byID[exact[0].ID].ID == "":
		st.State = platform.ChannelAmbiguous
	case len(exact) == 0 && unsure == 0:
		st.State = platform.ChannelNoDevice
	case len(exact) == 0:
		st.State = platform.ChannelUnsupported
	case exact[0].DisabledBy != "":
		st.State, st.Name = platform.ChannelMissing, phoneName(exact[0])
	default:
		st.State, st.Name, st.Channel.Binding = platform.ChannelOK, phoneName(exact[0]), exact[0].ID
	}
	return st
}

// phoneName is a device's name as Home Assistant shows it: the one given in its interface,
// else the registered one.
func phoneName(d Device) string {
	if d.NameByUser != "" {
		return d.NameByUser
	}
	return d.Name
}

// phoneBook keeps the view of the last read of the registry (phoneBookTTL); a change of
// the registry or of the connection drops it.
type phoneBook struct {
	list func(ctx context.Context) ([]Device, error)
	now  func() time.Time

	mu   sync.Mutex
	view *phoneView
	at   time.Time
	gen  uint64 // changes seen
}

func newPhoneBook(list func(ctx context.Context) ([]Device, error)) *phoneBook {
	return &phoneBook{list: list, now: time.Now}
}

// invalidate drops the view: the registry or the connection changed.
func (b *phoneBook) invalidate() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.gen++
	b.view = nil
}

// generation counts the changes seen, for tests.
func (b *phoneBook) generation() uint64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.gen
}

// current returns the view, reading the registry if it has none fresh enough. A read
// that fails is returned and keeps nothing (fail closed); a view read while a change
// came in is used once, not kept.
func (b *phoneBook) current(ctx context.Context) (*phoneView, error) {
	b.mu.Lock()
	if b.view != nil && b.now().Sub(b.at) < phoneBookTTL {
		v := b.view
		b.mu.Unlock()
		return v, nil
	}
	gen := b.gen
	b.mu.Unlock()
	devices, err := b.list(ctx)
	if err != nil {
		return nil, err
	}
	v := newPhoneView(devices)
	b.mu.Lock()
	if b.gen == gen {
		b.view, b.at = v, b.now()
	}
	b.mu.Unlock()
	return v, nil
}
