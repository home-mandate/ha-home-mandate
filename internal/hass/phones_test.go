// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// phoneHousehold is what Home Assistant reports of the phones of a household: Markus with
// an iPhone and a Mac, Anna with a Pixel, a guest, Home-Mandate's own user tracking the
// Pixel too, a kitchen iPad nobody tracks and a notify service whose device is gone.
type phoneHousehold struct {
	states   []State
	services []string
	entities []EntityEntry
	devices  []Device
	err      map[string]error
	calls    []string
}

func (h *phoneHousehold) call(name string) error {
	h.calls = append(h.calls, name)
	return h.err[name]
}

func (h *phoneHousehold) GetStates(context.Context) ([]State, error) {
	return h.states, h.call("states")
}

func (h *phoneHousehold) NotifyServices(context.Context) ([]string, error) {
	return h.services, h.call("services")
}

func (h *phoneHousehold) ListEntities(context.Context) ([]EntityEntry, error) {
	return h.entities, h.call("entities")
}

func (h *phoneHousehold) ListDevices(context.Context) ([]Device, error) {
	return h.devices, h.call("devices")
}

func newPhoneHousehold() *phoneHousehold {
	return &phoneHousehold{
		states: []State{
			{EntityID: "person.markus", Attributes: map[string]any{"user_id": "markus", "device_trackers": []any{"device_tracker.iphone_markus", "device_tracker.mac"}}},
			{EntityID: "person.anna", Attributes: map[string]any{"user_id": "anna", "device_trackers": []any{"device_tracker.pixel"}}},
			{EntityID: "person.gast", Attributes: map[string]any{"user_id": "gast"}},
			{EntityID: "person.hm", Attributes: map[string]any{"user_id": "hm", "device_trackers": []any{"device_tracker.pixel", "device_tracker.gone", 7}}},
			{EntityID: "person.nobody", Attributes: map[string]any{"device_trackers": []any{"device_tracker.mac"}}},
			{EntityID: "device_tracker.pixel", Attributes: map[string]any{"user_id": "anna"}}, // no person
		},
		services: []string{"mobile_app_iphone_von_markus", "mobile_app_kuchen_ipad", "mobile_app_macbook_pro", "mobile_app_old_phone", "mobile_app_pixel_9"},
		entities: []EntityEntry{
			{EntityID: "device_tracker.iphone_markus", DeviceID: "dev-iphone"},
			{EntityID: "device_tracker.mac", DeviceID: "dev-mac"},
			{EntityID: "device_tracker.pixel", DeviceID: "dev-pixel"},
			{EntityID: "device_tracker.gone"},
		},
		devices: []Device{
			{ID: "dev-iphone", Name: "iPhone von Markus", Manufacturer: "Apple", Model: "iPhone16,1"},
			{ID: "dev-mac", Name: "MacBook Pro", NameByUser: "Arbeits-Mac <b>", Manufacturer: "Apple", Model: "MacBookPro18,1"},
			{ID: "dev-pixel", Name: "Pixel 9", Manufacturer: "Google", Model: "Pixel 9"},
			{ID: "dev-ipad", Name: "Küchen-iPad", Manufacturer: "Apple", Model: "iPad13,1"},
			{ID: "dev-unnamed", NameByUser: "Unnamed"},
		},
	}
}

// people are the persons of h that count for the core, as the core hands them to
// Channels: not Home-Mandate's own.
func people(h *phoneHousehold) []platform.HouseholdPerson {
	var out []platform.HouseholdPerson
	household, _ := householdOf(h.states)
	for _, p := range household {
		if p.Subject != "hm" {
			out = append(out, p)
		}
	}
	return out
}

func phoneOf(service string) platform.Channel {
	return platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush, Address: service}
}

func TestPhonesChannels(t *testing.T) {
	h := newPhoneHousehold()
	got, err := NewPhones(h).Channels(context.Background(), people(h))
	if err != nil {
		t.Fatal(err)
	}
	want := []platform.ChannelCandidate{
		{Channel: phoneOf("mobile_app_iphone_von_markus"), Name: "iPhone von Markus", SuggestCritical: true, Owner: "markus"},
		{Channel: phoneOf("mobile_app_kuchen_ipad"), Name: "Küchen-iPad", SuggestCritical: true},
		{Channel: phoneOf("mobile_app_macbook_pro"), Name: "Arbeits-Mac <b>", Owner: "markus"},
		{Channel: phoneOf("mobile_app_old_phone"), Name: "mobile_app_old_phone"},
		{Channel: phoneOf("mobile_app_pixel_9"), Name: "Pixel 9", Owner: "anna"},
	}
	if !slices.Equal(got, want) {
		t.Errorf("channels\n%+v\nwant\n%+v", got, want)
	}
	for _, c := range got {
		if err := platform.CheckCandidate(c); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	// Home Assistant is asked as before, but for the states, which the core's household
	// came from (Identity.HouseholdPersons): notify services, entity and device registry.
	if want := []string{"services", "entities", "devices"}; !slices.Equal(h.calls, want) {
		t.Errorf("calls %q, want %q", h.calls, want)
	}
	// A later person tracking the same device owns it.
	h.states[2].Attributes["device_trackers"] = []any{"device_tracker.mac"}
	got, _ = NewPhones(h).Channels(context.Background(), people(h))
	if got[2].Owner != "gast" {
		t.Errorf("mac of the later person = %+v", got[2])
	}
	// Nobody counts: no owners.
	got, _ = NewPhones(h).Channels(context.Background(), nil)
	if slices.ContainsFunc(got, func(c platform.ChannelCandidate) bool { return c.Owner != "" }) {
		t.Errorf("owners without people: %+v", got)
	}
}

func TestPhonesChannelsFail(t *testing.T) {
	for _, call := range []string{"services", "entities", "devices"} {
		h := newPhoneHousehold()
		h.err = map[string]error{call: ErrDisconnected}
		if got, err := NewPhones(h).Channels(context.Background(), people(h)); !errors.Is(err, ErrDisconnected) || got != nil {
			t.Errorf("%s fails: %+v, %v", call, got, err)
		}
	}
}

func TestCheckPhoneChannel(t *testing.T) {
	for _, tc := range []struct {
		ch    platform.Channel
		valid bool
	}{
		{phoneOf("mobile_app_pixel_9"), true},
		{phoneOf("mobile_app_" + strings.Repeat("a", 53)), true},
		{phoneOf("mobile_app_" + strings.Repeat("a", 54)), false},
		{phoneOf("mobile_app_"), false},
		{phoneOf("telegram"), false},
		{phoneOf("mobile_app_Pixel"), false},
		{platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "mobile_app_pixel_9"}, false},
		{platform.Channel{Adapter: AdapterName, Kind: "mail", Address: "mobile_app_pixel_9"}, false},
		{platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush}, false},
	} {
		err := NewPhones(nil).CheckChannel(tc.ch)
		if (err == nil) != tc.valid || err != nil && !errors.Is(err, platform.ErrInvalidChannel) {
			t.Errorf("CheckChannel(%+v) = %v, want valid %v", tc.ch, err, tc.valid)
		}
		// An address of the contract's form that is no notify service of the app says so.
		if err != nil && platform.CheckChannel(tc.ch) == nil && tc.ch.Adapter == AdapterName && tc.ch.Kind == platform.ChannelPush &&
			!strings.Contains(err.Error(), "mobile_app_") {
			t.Errorf("CheckChannel(%+v) = %v, does not name mobile_app_", tc.ch, err)
		}
	}
}

func TestSlugify(t *testing.T) {
	for in, want := range map[string]string{
		"iPhone von Markus": "iphone_von_markus", "Küchen-iPad": "kuchen_ipad", "  Pixel 9  ": "pixel_9", "Straße 1": "strasse_1",
		"___": "", "Ä--Ö": "a_o", "az AZ 09": "az_az_09",
	} {
		if got := slugify(in); got != want {
			t.Errorf("slugify(%q) = %q, want %q", in, got, want)
		}
	}
	for _, tc := range []struct {
		d    Device
		want bool
	}{
		{Device{Manufacturer: "Apple", Model: "iPhone15,2"}, true}, {Device{Manufacturer: "Apple", Model: "iPad13,1"}, true},
		{Device{Manufacturer: "Apple", Model: "Mac14,2"}, false}, {Device{Manufacturer: "Google", Model: "iPhone"}, false},
		{Device{}, false},
	} {
		if got := isIOS(tc.d); got != tc.want {
			t.Errorf("isIOS(%+v) = %v", tc.d, got)
		}
	}
}
