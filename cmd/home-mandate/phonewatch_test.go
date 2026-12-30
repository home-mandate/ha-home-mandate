// SPDX-License-Identifier: AGPL-3.0-or-later

package main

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
	w := newPhoneWatch(50*time.Millisecond, func(context.Context) { looks.Add(1) })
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
		{"a changed phone offered", list(device("mobile_app_pixel", platform.ChannelChanged, "Anna", "dev-4"), mac), true},
		{"a device gone", list(mac), true},
		{"another approver", []approval.Approver{{UserID: "bob", Devices: []approval.Device{mac}}}, true},
		{"nobody", nil, true},
	} {
		if got := looks.differs(step.list, map[string]bool{"dev-4": true}); got != step.want {
			t.Errorf("%d, %s: %v, want %v", i, step.name, got, step.want)
		}
	}
}

// A changed phone whose new service is offered later can be chosen again only then: that
// differs, though the device shows the same. For any other device it says nothing.
func TestPhoneLooksDifferOnceAChangedPhoneIsOffered(t *testing.T) {
	list := func(state platform.ChannelState) []approval.Approver {
		ch := phoneChannel("mobile_app_pixel")
		ch.Binding = "dev-1"
		return []approval.Approver{{UserID: "anna", Devices: []approval.Device{{Channel: ch, State: state, Name: "Pixel"}}}}
	}
	offered := map[string]bool{"dev-1": true}
	for state, want := range map[platform.ChannelState]bool{platform.ChannelChanged: true, platform.ChannelAmbiguous: false} {
		var looks phoneLooks
		looks.differs(list(state), nil)
		if got := looks.differs(list(state), offered); got != want {
			t.Errorf("%s, offered now: %v, want %v", state, got, want)
		}
		if looks.differs(list(state), offered) {
			t.Errorf("%s: the same look differs", state)
		}
	}
}
