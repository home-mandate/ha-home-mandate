// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Changes of the phones make the approvers be looked at again, but a burst of changes
// makes one look at first and at most one more per period, never a storm; a change
// after a quiet period is looked at again.
func TestPhoneWatchLooksBoundedly(t *testing.T) {
	var looks atomic.Int32
	w := newPhoneWatch(50*time.Millisecond, func(context.Context) bool { looks.Add(1); return true })
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	for range 100 {
		w.changed()
	}
	time.Sleep(200 * time.Millisecond)
	if n := looks.Load(); n < 1 || n > 2 {
		t.Errorf("%d looks for a burst", n)
	}
	before := looks.Load()
	w.changed()
	deadline := time.Now().Add(2 * time.Second)
	for looks.Load() == before && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	if looks.Load() != before+1 {
		t.Errorf("a later change: %d looks, want %d", looks.Load(), before+1)
	}
	cancel()
	select {
	case <-done:
	case <-time.After(2 * time.Second):
		t.Fatal("run did not end with its context")
	}
	w.changed() // does not block once it stopped
}

// A look differs from the one before if a device shows another state, name or binding, or
// if a device came or went; the same devices, also in another order, do not.
func TestPhoneLooksDiffer(t *testing.T) {
	device := func(address string, state platform.ChannelState, name, binding string) approval.Device {
		ch := phoneChannel(address)
		ch.Binding = binding
		return approval.Device{Channel: ch, State: state, Name: name}
	}
	list := func(devices ...approval.Device) []approval.Approver {
		return []approval.Approver{{UserID: "anna", Devices: devices}, {UserID: "bob", UI: true}}
	}
	pixel, mac := device("mobile_app_pixel", platform.ChannelOK, "Pixel", "dev-1"), device("mobile_app_mac", platform.ChannelOK, "Mac", "dev-2")
	var looks phoneLooks
	if looks.differs(nil, nil) || looks.differs(list(), nil) {
		t.Error("no device differs from none")
	}
	for i, step := range []struct {
		name string
		list []approval.Approver
		want bool
	}{
		{"the first devices", list(pixel, mac), true},
		{"the same", list(pixel, mac), false},
		{"another order", list(mac, pixel), false},
		{"another state", list(device("mobile_app_pixel", platform.ChannelChanged, "Pixel", "dev-1"), mac), true},
		{"another name", list(device("mobile_app_pixel", platform.ChannelChanged, "Anna", "dev-1"), mac), true},
		{"another binding", list(device("mobile_app_pixel", platform.ChannelChanged, "Anna", "dev-3"), mac), true},
		{"the same again", list(device("mobile_app_pixel", platform.ChannelChanged, "Anna", "dev-3"), mac), false},
		{"a device gone", list(mac), true},
		{"another approver", []approval.Approver{{UserID: "bob", Devices: []approval.Device{mac}}}, true},
		{"nobody", nil, true},
	} {
		if got := looks.differs(step.list, nil); got != step.want {
			t.Errorf("%d, %s: %v, want %v", i, step.name, got, step.want)
		}
	}
}

// While a device waits for a phone, the phones that can be chosen count too: one more, one
// less or one under another service differs.
func TestPhoneLooksDifferWithThePhonesOffered(t *testing.T) {
	list := []approval.Approver{{UserID: "anna", Devices: []approval.Device{{Channel: phoneChannel("mobile_app_pixel"), State: platform.ChannelMissing}}}}
	var looks phoneLooks
	for i, step := range []struct {
		offered map[string]string
		want    bool
	}{
		{nil, true},
		{map[string]string{"dev-1": "mobile_app_neu"}, true},
		{map[string]string{"dev-1": "mobile_app_neu"}, false},
		{map[string]string{"dev-1": "mobile_app_neuer"}, true},
		{map[string]string{"dev-1": "mobile_app_neuer", "dev-2": "mobile_app_mac"}, true},
		{map[string]string{}, true},
		{nil, false},
	} {
		if got := looks.differs(list, step.offered); got != step.want {
			t.Errorf("%d: %v, want %v", i, got, step.want)
		}
	}
}

// The phones to choose are looked at while a device waits for one and while the adapter can
// be asked, also if nobody has a device: the settings offer them at any time.
func TestDevicesThatWaitForAPhone(t *testing.T) {
	for state, want := range map[platform.ChannelState]bool{platform.ChannelOK: true, platform.ChannelUnknown: false, platform.ChannelChanged: true,
		platform.ChannelMissing: true, platform.ChannelNeedsChoice: true, platform.ChannelAmbiguous: true, platform.ChannelUnsupported: true} {
		list := []approval.Approver{{UserID: "anna", Devices: []approval.Device{{State: platform.ChannelOK}, {State: state}}}}
		if got := anyWaiting(list); got != want {
			t.Errorf("%s: %v", state, got)
		}
	}
	unknown, missing := approval.Device{State: platform.ChannelUnknown}, approval.Device{State: platform.ChannelMissing}
	if !anyWaiting(nil) || !anyWaiting([]approval.Approver{{UserID: "bob", UI: true}}) {
		t.Error("nobody has a device: the phones to choose are not looked at")
	}
	if !anyWaiting([]approval.Approver{{UserID: "anna", Devices: []approval.Device{unknown, missing}}}) {
		t.Error("a device waits beside one that is unknown")
	}
}

// A look that failed is repeated after a while without another change, one at a time, until
// one succeeds; changes meanwhile add none, and the end of the context stops it.
func TestPhoneWatchLooksAgainAfterAFailure(t *testing.T) {
	var looks atomic.Int32
	var works atomic.Bool
	w := newPhoneWatch(time.Millisecond, func(context.Context) bool { looks.Add(1); return works.Load() })
	if w.retry != phoneLookRetry {
		t.Errorf("retry %s", w.retry)
	}
	w.retry = 50 * time.Millisecond
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { w.run(ctx); close(done) }()
	begin := time.Now()
	for range 3 {
		w.changed()
		time.Sleep(5 * time.Millisecond)
	}
	kicked := looks.Load()
	waitUntil(t, func() bool { return looks.Load() >= kicked+3 })
	if d := time.Since(begin); d < 3*w.retry {
		t.Errorf("three repeats within %s", d)
	}
	works.Store(true)
	before := looks.Load()
	waitUntil(t, func() bool { return looks.Load() > before })
	settled := looks.Load()
	time.Sleep(4 * w.retry)
	if n := looks.Load(); n != settled {
		t.Errorf("%d looks after one that worked", n-settled)
	}
	works.Store(false)
	w.changed()
	waitUntil(t, func() bool { return looks.Load() > settled })
	cancel()
	<-done
	stopped := looks.Load()
	time.Sleep(3 * w.retry)
	if looks.Load() != stopped {
		t.Error("looked after the end")
	}
}
