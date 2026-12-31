// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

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
	state    string // of get_config; "" counts as started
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

func (h *phoneHousehold) GetConfig(context.Context) (HAConfig, error) {
	return HAConfig{State: h.state}, h.call("config")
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
			app(Device{ID: "dev-iphone", Name: "iPhone von Markus", Manufacturer: "Apple", Model: "iPhone16,1"}),
			app(Device{ID: "dev-mac", Name: "MacBook Pro", NameByUser: "Arbeits-Mac <b>", Manufacturer: "Apple", Model: "MacBookPro18,1"}),
			app(Device{ID: "dev-pixel", Name: "Pixel 9", Manufacturer: "Google", Model: "Pixel 9"}),
			app(Device{ID: "dev-ipad", Name: "Küchen-iPad", Manufacturer: "Apple", Model: "iPad13,1"}),
			{ID: "dev-unnamed", NameByUser: "Unnamed"},
			// Another integration's device with the name of a phone is no phone.
			{ID: "dev-tv", Name: "Pixel 9", Identifiers: Identifiers{{"cast", "tv-1"}}},
		},
	}
}

// app makes d a device of the Companion App, as its registration does: an identifier of
// mobile_app with the app's own ID of the device.
func app(d Device) Device {
	d.Identifiers = Identifiers{{"mobile_app", "app-" + d.ID}}
	return d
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

// bound is the channel of service bound to the device with the registry ID id.
func bound(service, id string) platform.Channel {
	ch := phoneOf(service)
	ch.Binding = id
	return ch
}

func TestPhonesChannels(t *testing.T) {
	h := newPhoneHousehold()
	got, err := NewPhones(h).Channels(context.Background(), people(h))
	if err != nil {
		t.Fatal(err)
	}
	want := []platform.ChannelCandidate{
		{Channel: bound("mobile_app_iphone_von_markus", "dev-iphone"), Name: "iPhone von Markus", SuggestCritical: true, Owner: "markus", State: platform.ChannelOK},
		{Channel: bound("mobile_app_kuchen_ipad", "dev-ipad"), Name: "Küchen-iPad", SuggestCritical: true, State: platform.ChannelOK},
		{Channel: bound("mobile_app_macbook_pro", "dev-mac"), Name: "Arbeits-Mac <b>", Owner: "markus", State: platform.ChannelOK},
		{Channel: phoneOf("mobile_app_old_phone"), Name: "mobile_app_old_phone", State: platform.ChannelNoDevice},
		{Channel: bound("mobile_app_pixel_9", "dev-pixel"), Name: "Pixel 9", Owner: "anna", State: platform.ChannelOK},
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
	// came from (Identity.HouseholdPersons): notify services, entity and device registry,
	// whose view keeps the services it was read with.
	if want := []string{"services", "entities", "config", "devices", "services"}; !slices.Equal(h.calls, want) {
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
	for _, call := range []string{"services", "entities", "config", "devices"} {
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
		{bound("mobile_app_pixel_9", "0f1e2d3c4b5a69788796a5b4c3d2e1f0"), true},
		{bound("mobile_app_pixel_9", strings.Repeat("a", 64)), true},
		{bound("mobile_app_pixel_9", strings.Repeat("a", 65)), false},
		{bound("mobile_app_pixel_9", "dev.1"), false},
		{platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "mobile_app_pixel_9"}, false},
		{platform.Channel{Adapter: AdapterName, Kind: "mail", Address: "mobile_app_pixel_9"}, false},
		{platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush}, false},
	} {
		err := NewPhones(nil).CheckChannel(tc.ch)
		if (err == nil) != tc.valid || err != nil && !errors.Is(err, platform.ErrInvalidChannel) {
			t.Errorf("CheckChannel(%+v) = %v, want valid %v", tc.ch, err, tc.valid)
		}
		// An address that is no notify service of the app says so, an empty one too.
		if err != nil && tc.ch.Adapter == AdapterName && tc.ch.Kind == platform.ChannelPush && tc.ch.Binding == "" &&
			!strings.HasSuffix(err.Error(), ": not a notify service of the Companion App like mobile_app_pixel_9") {
			t.Errorf("CheckChannel(%+v) = %v, does not say what is needed", tc.ch, err)
		}
	}
}

func TestIsIOS(t *testing.T) {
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

// Candidates are the notify services of the Companion App and the phones behind them: a
// service that several phones derive is ambiguous, without a binding, an owner, a
// suggestion or a name of one of them; one that only a phone of the same letters and
// digits may have is unsupported; one that no phone derives has no device.
func TestPhonesChannelsAmbiguous(t *testing.T) {
	h := newPhoneHousehold()
	h.services = append(h.services, "mobile_app_zhangsan", "mobile_app_zweit")
	h.devices = append(h.devices,
		app(Device{ID: "dev-pixel-2", Name: "Pixel-9", Manufacturer: "Apple", Model: "iPhone16,1"}), // the same service as dev-pixel
		app(Device{ID: "dev-cjk", Name: "Zhang-San\ufffd"}),
		app(Device{ID: "dev-zweit", Name: "Zweit", DisabledBy: "user"}),
	)
	got, err := NewPhones(h).Channels(context.Background(), people(h))
	if err != nil {
		t.Fatal(err)
	}
	byService := map[string]platform.ChannelCandidate{}
	for _, c := range got {
		byService[c.Channel.Address] = c
		if err := platform.CheckCandidate(c); err != nil {
			t.Errorf("%+v: %v", c, err)
		}
	}
	for service, want := range map[string]platform.ChannelCandidate{
		"mobile_app_pixel_9":  {Channel: phoneOf("mobile_app_pixel_9"), Name: "mobile_app_pixel_9", State: platform.ChannelAmbiguous},
		"mobile_app_zhangsan": {Channel: phoneOf("mobile_app_zhangsan"), Name: "mobile_app_zhangsan", State: platform.ChannelUnsupported},
		"mobile_app_zweit":    {Channel: phoneOf("mobile_app_zweit"), Name: "mobile_app_zweit", State: platform.ChannelNoDevice},
	} {
		if byService[service] != want {
			t.Errorf("%s = %+v, want %+v", service, byService[service], want)
		}
	}
	// The phone whose service is not offered is in the way of no other.
	if c := byService["mobile_app_iphone_von_markus"]; c.State != platform.ChannelOK {
		t.Errorf("iPhone = %+v", c)
	}
}

// Resolve tells for each stored channel what is behind it now, and Push sends only to a
// channel in state ok, at the address of its device now.
func TestPhonesResolve(t *testing.T) {
	h := newPhoneHousehold()
	h.services = append(h.services, "mobile_app_twin", "mobile_app_off", "mobile_app_neues_handy")
	h.devices = append(h.devices,
		app(Device{ID: "dev-twin-1", Name: "Twin"}), app(Device{ID: "dev-twin-2", Name: "twin"}),
		app(Device{ID: "dev-off", Name: "Off", DisabledBy: "user"}),
		app(Device{ID: "dev-cjk", Name: "Zhang-San\ufffd"}),
		app(Device{ID: "dev-renamed", Name: "Neues Handy", NameByUser: "Annas Handy"}),
		app(Device{ID: "dev-long", Name: strings.Repeat("a", 60)}), app(Device{ID: "dev-emoji", Name: "\U0001F4F1"}),
	)
	for _, tc := range []struct {
		name string
		ch   platform.Channel
		want platform.ChannelStatus
	}{
		{"bound", bound("mobile_app_pixel_9", "dev-pixel"), platform.ChannelStatus{Channel: bound("mobile_app_pixel_9", "dev-pixel"), State: platform.ChannelOK, Name: "Pixel 9"}},
		{"renamed in the app", bound("mobile_app_altes_handy", "dev-renamed"),
			platform.ChannelStatus{Channel: bound("mobile_app_neues_handy", "dev-renamed"), State: platform.ChannelChanged, Name: "Annas Handy"}},
		{"renamed to a service Home-Mandate does not send to", bound("mobile_app_altes_handy", "dev-long"),
			platform.ChannelStatus{Channel: bound("mobile_app_altes_handy", "dev-long"), State: platform.ChannelChanged, Name: strings.Repeat("a", 60)}},
		{"renamed to a name without letters or digits", bound("mobile_app_altes_handy", "dev-emoji"),
			platform.ChannelStatus{Channel: bound("mobile_app_altes_handy", "dev-emoji"), State: platform.ChannelChanged, Name: "\U0001F4F1"}},
		{"removed", bound("mobile_app_pixel_9", "dev-gone"), platform.ChannelStatus{Channel: bound("mobile_app_pixel_9", "dev-gone"), State: platform.ChannelMissing}},
		{"no phone any more", bound("mobile_app_pixel_9", "dev-tv"), platform.ChannelStatus{Channel: bound("mobile_app_pixel_9", "dev-tv"), State: platform.ChannelMissing}},
		{"disabled", bound("mobile_app_off", "dev-off"), platform.ChannelStatus{Channel: bound("mobile_app_off", "dev-off"), State: platform.ChannelMissing, Name: "Off"}},
		{"a twin registered", bound("mobile_app_twin", "dev-twin-1"), platform.ChannelStatus{Channel: bound("mobile_app_twin", "dev-twin-1"), State: platform.ChannelAmbiguous, Name: "Twin", BlockedBy: "dev-twin-2"}},
		{"a service not offered", bound("mobile_app_zhang_san", "dev-cjk"), platform.ChannelStatus{Channel: bound("mobile_app_zhang_san", "dev-cjk"), State: platform.ChannelUnsupported, Name: "Zhang-San\ufffd"}},
		{"unbound, one phone", phoneOf("mobile_app_pixel_9"), platform.ChannelStatus{Channel: bound("mobile_app_pixel_9", "dev-pixel"), State: platform.ChannelOK, Name: "Pixel 9"}},
		{"unbound, no phone", phoneOf("mobile_app_old_phone"), platform.ChannelStatus{Channel: phoneOf("mobile_app_old_phone"), State: platform.ChannelNoDevice}},
		{"unbound, twins", phoneOf("mobile_app_twin"), platform.ChannelStatus{Channel: phoneOf("mobile_app_twin"), State: platform.ChannelAmbiguous, BlockedBy: "dev-twin-1"}},
		{"unbound, maybe a service not offered", phoneOf("mobile_app_zhangsan"), platform.ChannelStatus{Channel: phoneOf("mobile_app_zhangsan"), State: platform.ChannelUnsupported}},
		{"unbound, disabled", phoneOf("mobile_app_off"), platform.ChannelStatus{Channel: phoneOf("mobile_app_off"), State: platform.ChannelMissing, Name: "Off"}},
		{"another adapter's", platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "x"},
			platform.ChannelStatus{Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "x"}, State: platform.ChannelUnknown}},
	} {
		got, err := NewPhones(h).Resolve(context.Background(), []platform.Channel{tc.ch})
		if err != nil || len(got) != 1 || got[0] != tc.want {
			t.Errorf("%s: Resolve = %+v, %v; want %+v", tc.name, got, err, tc.want)
		}
	}
	h.err = map[string]error{"devices": ErrDisconnected}
	if got, err := NewPhones(h).Resolve(context.Background(), []platform.Channel{phoneOf("mobile_app_pixel_9")}); !errors.Is(err, ErrDisconnected) || got != nil {
		t.Errorf("registry fails: %+v, %v", got, err)
	}
}

// Identifiers of another form than pairs of strings are left out: an odd integration must
// not fail the device registry.
func TestDeviceIdentifiers(t *testing.T) {
	var devices []Device
	data := `[{"id":"a","identifiers":[["mobile_app","x"],["hue",7],["zha"],"y",["mobile_app","z","w"]]},{"id":"b","identifiers":null},{"id":"c","identifiers":{"a":1}},{"id":"d"}]`
	if err := json.Unmarshal([]byte(data), &devices); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(devices[0].Identifiers, Identifiers{{"mobile_app", "x"}}) || devices[1].Identifiers != nil || devices[2].Identifiers != nil || devices[3].Identifiers != nil {
		t.Errorf("identifiers %+v", devices)
	}
	if !isPhone(devices[0]) || isPhone(devices[1]) {
		t.Error("isPhone")
	}
}

// The view of the registry is kept for phoneBookTTL and dropped when the registry changes
// or the connection does; a read that fails keeps nothing.
func TestPhoneBook(t *testing.T) {
	h := newPhoneHousehold()
	now := time.Unix(1000, 0)
	b := newPhoneBook(readPhones(h))
	b.now = func() time.Time { return now }
	reads := func() int { return strings.Count(strings.Join(h.calls, " "), "devices") }
	for range 2 {
		if _, err := b.current(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	if reads() != 1 {
		t.Fatalf("reads %d, want 1", reads())
	}
	b.invalidate()
	_, _ = b.current(context.Background())
	now = now.Add(phoneBookTTL)
	_, _ = b.current(context.Background())
	if reads() != 3 {
		t.Fatalf("reads %d, want 3", reads())
	}
	h.err = map[string]error{"devices": ErrDisconnected}
	now = now.Add(phoneBookTTL)
	if _, err := b.current(context.Background()); !errors.Is(err, ErrDisconnected) {
		t.Fatalf("failed read: %v", err)
	}
	if _, err := b.current(context.Background()); !errors.Is(err, ErrDisconnected) || reads() != 5 {
		t.Fatalf("a failed read kept: %v, reads %d", err, reads())
	}
}

func FuzzPhoneView(f *testing.F) {
	f.Add([]byte(`[{"id":"a","name":"Pixel 9","identifiers":[["mobile_app","x"]]},{"id":"b","name":"pixel-9","identifiers":[["mobile_app","y"]]}]`), "mobile_app_pixel_9", "mobile_app_pixel_9", "a")
	f.Add([]byte(`[{"id":"a","name":"Zhang \ufffd","identifiers":[["mobile_app","x"]]}]`), "mobile_app_zhang_san", "mobile_app_zhang_san", "")
	f.Add([]byte(`[{"id":"a","name":"Pixel 1\u2019,0","identifiers":[["mobile_app","x"]]},{"id":"b","name":"Pixel 10","identifiers":[["mobile_app","y"]]}]`), "mobile_app_pixel_10", "mobile_app_pixel_10", "b")
	f.Fuzz(func(t *testing.T, registry []byte, services, service, binding string) {
		var devices []Device
		if json.Unmarshal(registry, &devices) != nil {
			return
		}
		ch := platform.Channel{Adapter: AdapterName, Kind: platform.ChannelPush, Address: service, Binding: binding}
		if CheckChannel(ch) != nil {
			return
		}
		registered := strings.Split(services, ",")
		v := newPhoneView(phoneReading{devices: devices, services: registered})
		st := v.status(ch)
		if !st.State.Valid() || st.State == platform.ChannelNeedsChoice || st.State != platform.ChannelChanged && st.State != platform.ChannelOK && !platform.SameDevice(st.Channel, ch) {
			t.Fatalf("status %+v of %+v", st, ch)
		}
		if err := CheckChannel(st.Channel); err != nil {
			t.Fatalf("status %+v of %+v: %v", st, ch, err)
		}
		if st.State == platform.ChannelChanged && (binding == "" || st.Channel.Binding != binding) {
			t.Fatalf("changed without its binding: %+v of %+v", st, ch)
		}
		checkTight(t, v, devices, registered, ch, st)
		if st.State != platform.ChannelOK {
			return
		}
		// A channel in state ok keeps its address, reaches exactly one enabled phone, the
		// one it is bound to, whose name derives the address as registered, and no other
		// phone may be behind it.
		if err := CheckChannel(st.Channel); err != nil || st.Channel.Address != service {
			t.Fatalf("ok channel %+v of %+v: %v", st.Channel, ch, err)
		}
		if binding != "" && st.Channel.Binding != binding {
			t.Fatalf("binding moved: %+v of %+v", st, ch)
		}
		n := 0
		for _, d := range devices {
			if !isPhone(d) {
				continue
			}
			s := serviceOfName(d.Name)
			if s == service || !slices.Contains(registered, s) && alnum(s) == alnum(service) {
				n++
				if d.ID != st.Channel.Binding || d.DisabledBy != "" || !slices.Contains(registered, s) {
					t.Fatalf("%+v behind %+v", d, st)
				}
			}
		}
		if n != 1 {
			t.Fatalf("%d phones behind %+v", n, st)
		}
	})
}

// checkTight: a bound phone that is there once, switched on and has its service offered
// is ok unless another phone derives the service, or the same letters and digits without
// having its own offered; while Home Assistant starts it is never told to be unsupported.
func checkTight(t *testing.T, v *phoneView, devices []Device, registered []string, ch platform.Channel, st platform.ChannelStatus) {
	t.Helper()
	mine, others := 0, 0
	for _, d := range devices {
		s := serviceOfName(d.Name)
		switch {
		case !isPhone(d):
		case d.ID == ch.Binding:
			mine++
			if s != ch.Address || d.DisabledBy != "" || !slices.Contains(registered, s) {
				return
			}
		case s == ch.Address, !slices.Contains(registered, s) && alnum(s) == alnum(ch.Address):
			others++
		}
	}
	if ch.Binding != "" && mine == 1 && others == 0 && st.State != platform.ChannelOK {
		t.Fatalf("%+v of %+v though no other phone may have its service", st, ch)
	}
	starting := *v
	starting.starting = true
	now := starting.status(ch)
	if now.State == platform.ChannelOK && st.State != platform.ChannelOK || ch.Binding == "" && now.State != platform.ChannelUnknown {
		t.Fatalf("starting %+v, started %+v", now, st)
	}
}
