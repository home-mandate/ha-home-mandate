// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"cmp"
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// testAdapter is the adapter of the tests' people and phones: the name that data stored
// without one belongs to, so that the tests also cover the databases of today.
const testAdapter = approval.LegacyAdapter

// errPlatform is the failure of a platform that does not answer.
var errPlatform = errors.New("platform unreachable")

// phone is the push channel of the device behind address.
func phone(address string) platform.Channel {
	return platform.Channel{Adapter: testAdapter, Kind: platform.ChannelPush, Address: address}
}

// boundPhone is the phone of address bound to the device id.
func boundPhone(address, id string) platform.Channel {
	ch := phone(address)
	ch.Binding = id
	return ch
}

// testPhone is a device of the test platform: the platform reaches it under its address,
// which changes when its owner renames it.
type testPhone struct {
	id, name, address string
	// ref is what a person of the household names it by (HouseholdPerson.Devices).
	ref             string
	suggestCritical bool
}

// testHome is a scriptable platform: its people (platform.Identity), its phones
// (platform.ChannelDirectory) and the notifier that reaches them.
type testHome struct {
	mu         sync.Mutex
	persons    []platform.Person
	personsErr error
	household  []platform.HouseholdPerson
	phones     []testPhone
	addresses  []string // the channels the platform offers, also of no phone
	starting   bool     // the platform cannot tell yet which phones it has
	err        error    // for everything but Persons
	notified   []string
	notifyErr  map[string]error

	personsCalls, householdCalls int
}

var (
	_ platform.Identity         = (*testHome)(nil)
	_ platform.ChannelDirectory = (*testHome)(nil)
)

func (f *testHome) Persons(context.Context) ([]platform.Person, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.personsCalls++
	return slices.Clone(f.persons), f.personsErr
}

func (f *testHome) HouseholdPersons(context.Context) ([]platform.HouseholdPerson, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.householdCalls++
	return slices.Clone(f.household), f.err
}

// Channels offers every address: one of exactly one phone is bound to it, one of several is
// ambiguous, and one of none has no device.
func (f *testHome) Channels(_ context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := []platform.ChannelCandidate{}
	for _, address := range f.addresses {
		c := platform.ChannelCandidate{Channel: phone(address), Name: address, State: platform.ChannelNoDevice}
		switch at := f.at(address); {
		case len(at) == 1:
			p := at[0]
			c.Channel, c.State = boundPhone(address, p.id), platform.ChannelOK
			c.Name, c.SuggestCritical, c.Owner = cmp.Or(p.name, address), p.suggestCritical, ownerOf(p, household)
		case len(at) > 1:
			c.State = platform.ChannelAmbiguous
		}
		out = append(out, c)
	}
	return out, nil
}

// ownerOf is the last person of household that names p, as the contract says
// (platform.ChannelDirectory). That the Home Assistant adapter does so is proven in
// internal/hass (TestPhonesChannels).
func ownerOf(p testPhone, household []platform.HouseholdPerson) string {
	owner := ""
	for _, h := range household {
		if p.ref != "" && slices.Contains(h.Devices, p.ref) {
			owner = h.Subject
		}
	}
	return owner
}

// at are the phones with address.
func (f *testHome) at(address string) []testPhone {
	var out []testPhone
	for _, p := range f.phones {
		if p.address == address {
			out = append(out, p)
		}
	}
	return out
}

func (f *testHome) CheckChannel(ch platform.Channel) error {
	if err := platform.CheckChannel(ch); err != nil {
		return err
	}
	if ch.Adapter != testAdapter {
		return platform.ErrInvalidChannel
	}
	return nil
}

// Resolve tells what is behind each channel now, as platform.ChannelStatus says.
func (f *testHome) Resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return nil, f.err
	}
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		out[i] = f.resolve(ch)
		if f.starting {
			out[i].State, out[i].Channel, out[i].BlockedBy = platform.ChannelUnknown, ch, ""
			if ch.Binding == "" {
				out[i].Name = ""
			}
		}
	}
	return out, nil
}

func (f *testHome) resolve(ch platform.Channel) platform.ChannelStatus {
	at := f.at(ch.Address)
	if ch.Binding == "" {
		switch len(at) {
		case 0:
			return platform.ChannelStatus{Channel: ch, State: platform.ChannelNoDevice}
		case 1:
			return platform.ChannelStatus{Channel: boundPhone(ch.Address, at[0].id), State: platform.ChannelOK, Name: at[0].name}
		}
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelAmbiguous, BlockedBy: at[0].id}
	}
	i := f.index(ch.Binding)
	if i < 0 {
		return platform.ChannelStatus{Channel: ch, State: platform.ChannelMissing}
	}
	p := f.phones[i]
	st := platform.ChannelStatus{Channel: ch, State: platform.ChannelOK, Name: p.name}
	if p.address != ch.Address {
		st.State = platform.ChannelChanged
		if slices.Contains(f.addresses, p.address) {
			st.Channel.Address = p.address
		}
		return st
	}
	if j := slices.IndexFunc(at, func(o testPhone) bool { return o.id != p.id }); j >= 0 {
		st.State, st.BlockedBy = platform.ChannelAmbiguous, at[j].id
	}
	return st
}

func (f *testHome) index(id string) int {
	return slices.IndexFunc(f.phones, func(p testPhone) bool { return p.id == id })
}

// Send records a message to one of the platform's push channels.
func (f *testHome) Send(_ context.Context, ch platform.Channel, n platform.Message) error {
	if err := errors.Join(f.CheckChannel(ch), platform.CheckMessage(n)); err != nil {
		return err // every adapter refuses it
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if ch.Kind != platform.ChannelPush {
		return errors.New("not a push channel")
	}
	if err := f.notifyErr[ch.Address]; err != nil {
		return err
	}
	f.notified = append(f.notified, ch.Address+"|"+n.Title+"|"+n.Body+"|"+strings.Repeat("A", len(n.Choices)))
	return nil
}

func (f *testHome) set(fn func(*testHome)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

func (f *testHome) sent() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.notified)
}

// addPhone gives the platform another phone under address.
func (f *testHome) addPhone(id, name, address string) {
	f.phones = append(f.phones, testPhone{id: id, name: name, address: address})
}

// replacePhone removes the phone old and adds a new one, id, with its name and address.
func (f *testHome) replacePhone(old, id string) {
	p := f.phones[f.index(old)]
	f.removePhone(old)
	p.id, p.ref = id, ""
	f.phones = append(f.phones, p)
}

func (f *testHome) removePhone(id string) {
	f.phones = slices.DeleteFunc(f.phones, func(p testPhone) bool { return p.id == id })
}

// renamePhone gives the phone id another name and with it another address.
func (f *testHome) renamePhone(id, name, address string) {
	i := f.index(id)
	f.phones[i].name, f.phones[i].address = name, address
}

func newTestHome() *testHome {
	return &testHome{
		persons: []platform.Person{
			{Subject: adminID, Name: "Markus", Admin: true, Active: true},
			{Subject: annaID, Name: "Anna", Admin: true, Active: true},
			{Subject: guestID, Name: "Gast", Active: true},
			{Subject: serviceID, Name: "Home-Mandate", Admin: true, Active: true},
			{Subject: "system000000000000000000000000000", Name: "System", Admin: true, Active: true, System: true},
		},
		household: []platform.HouseholdPerson{
			{Subject: adminID, Name: "Markus M.", Devices: []string{"iphone_markus", "mac"}},
			{Subject: annaID, Devices: []string{"pixel"}},
			{Subject: guestID, Name: "Gast"},
			{Subject: serviceID, Name: "HM"},
		},
		phones: []testPhone{
			{id: "dev-iphone", name: "iPhone von Markus", address: "mobile_app_iphone_von_markus", ref: "iphone_markus", suggestCritical: true},
			{id: "dev-mac", name: "Arbeits-Mac <b>", address: "mobile_app_macbook_pro", ref: "mac"},
			{id: "dev-pixel", name: "Pixel 9", address: "mobile_app_pixel_9", ref: "pixel"},
			{id: "dev-ipad", name: "Küchen-iPad", address: "mobile_app_kuchen_ipad", suggestCritical: true},
		},
		addresses: []string{"mobile_app_iphone_von_markus", "mobile_app_kuchen_ipad", "mobile_app_macbook_pro", "mobile_app_old_phone", "mobile_app_pixel_9"},
	}
}

// freshPhones gives the server and the approvers a fresh view of the phones, as after a
// change an adapter tells of.
func (h *harness) freshPhones() {
	h.approvers.SetResolver(testAdapter, h.channels.Resolve, slog.New(slog.NewTextHandler(h.logs, nil)))
}

// failResolve makes the approvers' view of the phones fail, as when the platform cannot be
// asked: nothing they show is stored.
func (h *harness) failResolve() {
	h.approvers.SetResolver(testAdapter, func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
		return nil, errPlatform
	}, nil)
}
