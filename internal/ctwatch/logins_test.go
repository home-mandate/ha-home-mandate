// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// S6-F4: anna's devices are on Home Assistant's adapter and on a second one, and the
// confirmation goes out over both; an answer of the second adapter with anna's user ID is
// no login of the sign-in source and ends it unconfirmed.
func TestAcknowledgementOverASecondAdapterWithTheSameUserIsRefused(t *testing.T) {
	h := newHarness(t)
	h.ha.alsoAdapter = "other"
	a := &h.appr.list[0]
	a.Devices = append(a.Devices, approval.Device{Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "anna@example"}, Critical: true})
	_, _ = ackFor(t, h)
	pushes := h.ha.takePushes()
	if len(pushes) < 2 {
		t.Fatalf("delivered %+v, want both of anna's devices", pushes)
	}
	h.w.Answered(platform.Answer{Adapter: "other", User: "anna", Choice: action(t, pushes[0], actionYes)})
	waitFor(t, func() bool { return strings.Contains(h.logs.String(), "not acknowledged") })
	if acks, _ := h.store.Acks(context.Background()); len(acks) != 0 {
		t.Fatal("acknowledged by an answer of the second adapter")
	}
	if !strings.Contains(h.logs.String(), "adapter=other reason=unknown_login") {
		t.Errorf("not logged as an answer from no login:\n%s", h.logs.String())
	}
}

// The same confirmation is acknowledged by anna's answer from the sign-in source.
func TestAcknowledgementOverTheSignInSourceCounts(t *testing.T) {
	h := newHarness(t)
	h.ha.alsoAdapter = "other"
	a := &h.appr.list[0]
	a.Devices = append(a.Devices, approval.Device{Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "anna@example"}, Critical: true})
	_, _ = ackFor(t, h)
	pushes := h.ha.takePushes()
	if len(pushes) == 0 {
		t.Fatal("nothing delivered")
	}
	h.w.Answered(pressed("anna", action(t, pushes[0], actionYes)))
	waitFor(t, func() bool { acks, _ := h.store.Acks(context.Background()); return len(acks) == 1 })
}

// S6-F4: an approver whose ID is no login of the sign-in source cannot confirm with it.
func TestAcknowledgementFromAnUnknownLoginIsRefused(t *testing.T) {
	h := newHarness(t)
	h.appr.logins = people.Logins{{Source: approval.LegacyAdapter, Subject: "ben"}: "ben"}
	_, _ = ackFor(t, h)
	pushes := h.ha.takePushes()
	if len(pushes) == 0 {
		t.Fatal("nothing delivered")
	}
	h.w.Answered(pressed("anna", action(t, pushes[0], actionYes)))
	waitFor(t, func() bool { return strings.Contains(h.logs.String(), "not acknowledged") })
	if acks, _ := h.store.Acks(context.Background()); len(acks) != 0 {
		t.Fatal("acknowledged by an answer from no login")
	}
	if !strings.Contains(h.logs.String(), "reason=unknown_login") {
		t.Errorf("not logged as an answer from no login:\n%s", h.logs.String())
	}
}

// Without the logins of the approvers nothing is asked.
func TestAcknowledgementWithoutLogins(t *testing.T) {
	h := newHarness(t)
	h.appr.loginsErr = errors.New("database closed")
	p := foreign("a", t0, t0.Add(90*24*time.Hour))
	h.spotter.add(p)
	h.round()
	h.ha.takePushes()
	if _, err := h.w.RequestAck(context.Background(), p.Digest, "anna"); err == nil || !strings.Contains(err.Error(), "database closed") {
		t.Errorf("RequestAck = %v", err)
	}
	if pushes := h.ha.takePushes(); len(pushes) != 0 {
		t.Errorf("asked without logins: %+v", pushes)
	}
}
