// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// oldSlugFinish is the derivation with a known mistake (a generated quote between a digit
// and a comma kept the comma): the safety net must hold without the port being right.
func oldDerive(name string) (string, bool) {
	s, ok := serviceOfName(name)
	if ok && strings.Contains(name, "1\u2019,0") {
		return strings.Replace(s, "10", "1_0", 1), true
	}
	return s, ok
}

// A phone whose service, as Home-Mandate derives it, is not among Home Assistant's notify
// services may have been derived wrongly: it makes the services with the same letters and
// digits ambiguous, and none other. So a phone named to take another's service keeps the
// other from being reached even where the derivation is wrong.
func TestPhoneNotAmongTheServicesBlocksItsLookAlikes(t *testing.T) {
	devices := []Device{
		app(Device{ID: "dev-victim", Name: "Pixel 10"}),
		app(Device{ID: "dev-other", Name: "Pixel 1\u2019,0"}), // Home Assistant: mobile_app_pixel_10
		app(Device{ID: "dev-nopush", Name: "Tablet"}),         // no push: no service, legitimately
		app(Device{ID: "dev-ipad", Name: "Küchen-iPad"}),
	}
	services := []string{"mobile_app_pixel_10", "mobile_app_kuchen_ipad", "mobile_app_tablet_2"}
	for name, derive := range map[string]func(string) (string, bool){"port": serviceOfName, "port with the old mistake": oldDerive} {
		v := newPhoneViewWith(derive, devices, services)
		if st := v.status(bound("mobile_app_pixel_10", "dev-victim")); st.State == platform.ChannelOK {
			t.Errorf("%s: the victim's phone is ok: %+v", name, st)
		}
		if st := v.status(phoneOf("mobile_app_pixel_10")); st.State == platform.ChannelOK {
			t.Errorf("%s: unbound: %+v", name, st)
		}
		// A phone without push blocks only its own look-alikes, none here.
		if st := v.status(bound("mobile_app_kuchen_ipad", "dev-ipad")); st.State != platform.ChannelOK {
			t.Errorf("%s: iPad %+v", name, st)
		}
		if st := v.status(bound("mobile_app_tablet", "dev-nopush")); st.State != platform.ChannelUnsupported {
			t.Errorf("%s: a phone without its service: %+v", name, st)
		}
	}
	v := newPhoneViewWith(oldDerive, devices, services)
	if st := v.status(bound("mobile_app_pixel_10", "dev-victim")); st.State != platform.ChannelAmbiguous || st.BlockedBy != "dev-other" {
		t.Errorf("blocked by %+v", st)
	}
}

// A name without letters or digits of its own that cannot be derived blocks nobody: its
// phone is unsupported itself, the others stay ok.
func TestUnderivableNameBlocksNobody(t *testing.T) {
	v := newPhoneView([]Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"}), app(Device{ID: "dev-x", Name: "\ufffd"}),
		app(Device{ID: "dev-amp", Name: "&\ufffd;"})}, []string{"mobile_app_pixel_9"})
	if st := v.status(bound("mobile_app_pixel_9", "dev-pixel")); st.State != platform.ChannelOK {
		t.Errorf("pixel %+v", st)
	}
	if st := v.status(bound("mobile_app_x", "dev-x")); st.State != platform.ChannelUnsupported {
		t.Errorf("underivable %+v", st)
	}
}

// Push sends only to a bound channel in state ok: an unbound one, one whose phone now has
// another service and an ambiguous one get nothing; the warning names the device that
// blocks by its registry ID, never by its name.
func TestPushNeedsABoundPhoneOfItsService(t *testing.T) {
	var logs lockedBuffer
	f := newFakeHA(t)
	f.handle("call_service", func(fakeMsg) (any, *CommandError) { return map[string]any{}, nil })
	withRegistry(f, app(Device{ID: "dev-new", Name: "Neu"}), app(Device{ID: "dev-t1", Name: "Twin"}), app(Device{ID: "dev-t3", Name: "twin"}))
	cfg := testConfig(f.url())
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	c, _ := startClient(t, cfg)
	waitReady(t, c)
	ctx := context.Background()
	m := platform.Message{Title: "t", Body: "b"}
	for name, ch := range map[string]platform.Channel{
		"unbound":   phoneOf("mobile_app_pixel_9"),
		"changed":   bound("mobile_app_alt", "dev-new"),
		"ambiguous": bound("mobile_app_twin", "dev-t1"),
	} {
		if err := c.Push().Send(ctx, ch, m); !errors.Is(err, platform.ErrUnreachableChannel) {
			t.Errorf("%s: %v", name, err)
		}
	}
	if err := c.Push().Send(ctx, bound("mobile_app_pixel_9", "dev-pixel"), m); err != nil {
		t.Fatal(err)
	}
	out := logs.String()
	if !strings.Contains(out, "blocked_by=dev-t3") || strings.Contains(out, "Twin") || !strings.Contains(out, "reason=unbound") ||
		!strings.Contains(out, "reason=changed") {
		t.Errorf("log:\n%s", out)
	}
}

// One read of the registry serves callers that ask at the same time; a change seen during
// a read makes it read once more rather than use what it read; every change is told.
func TestPhoneBookReadsOnceAndAgainAfterAChange(t *testing.T) {
	var reads atomic.Int32
	release := make(chan struct{})
	b := newPhoneBook(func(context.Context) ([]Device, []string, error) {
		if reads.Add(1) == 1 {
			<-release
		}
		return nil, nil, nil
	})
	var told atomic.Int32
	b.onChange = func() { told.Add(1) }
	var wg sync.WaitGroup
	for range 4 {
		wg.Go(func() {
			if _, err := b.current(context.Background()); err != nil {
				t.Error(err)
			}
		})
	}
	time.Sleep(50 * time.Millisecond)
	b.invalidate() // during the first read
	close(release)
	wg.Wait()
	if n := reads.Load(); n != 2 {
		t.Errorf("reads %d, want 2", n)
	}
	if told.Load() != 1 {
		t.Errorf("told %d", told.Load())
	}
	if _, err := b.current(context.Background()); err != nil || reads.Load() != 2 {
		t.Errorf("the second read is not kept: %v, %d", err, reads.Load())
	}
}

// The candidates read the notify services anew: a view of the registry with other
// services is read again, so that a phone set up a moment ago is offered.
func TestChannelsReadTheRegistryAgainForNewServices(t *testing.T) {
	h := newPhoneHousehold()
	p := NewPhones(h)
	if _, err := p.Channels(context.Background(), people(h)); err != nil {
		t.Fatal(err)
	}
	h.devices = append(h.devices, app(Device{ID: "dev-neu", Name: "Neu"}))
	h.services = append(h.services, "mobile_app_neu")
	got, err := p.Channels(context.Background(), people(h))
	if err != nil {
		t.Fatal(err)
	}
	for _, c := range got {
		if c.Channel.Address == "mobile_app_neu" && (c.State != platform.ChannelOK || c.Channel.Binding != "dev-neu") {
			t.Errorf("new phone %+v", c)
		}
	}
}

// OnPhonesChanged is told when the subscriptions are back after connecting and on every
// change of the device registry, so that the core can look at its approvers again.
func TestOnPhonesChangedIsToldAfterConnectAndOnChanges(t *testing.T) {
	f := newFakeHA(t)
	withRegistry(f)
	var told atomic.Int32
	cfg := testConfig(f.url())
	cfg.OnPhonesChanged = func() { told.Add(1) }
	c, _ := startClient(t, cfg)
	if _, err := c.SubscribeEvents(context.Background(), "device_registry_updated", Required, func(Event) {}); err != nil {
		t.Fatal(err)
	}
	waitReady(t, c)
	eventually(t, "told after connecting", func() bool { return told.Load() >= 1 })
	before := told.Load()
	f.pushEvent("device_registry_updated", map[string]any{"data": map[string]any{"action": "update", "device_id": "dev-pixel"}})
	eventually(t, "told of the change", func() bool { return told.Load() > before })
}
