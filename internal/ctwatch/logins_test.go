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

// The login is mapped to its person before the approvers are asked (review of step 6b):
// with a source whose subjects are not the persons' IDs, anna's answer from her login
// confirms.
func TestAcknowledgementFromALoginOfAnotherIDCounts(t *testing.T) {
	h := newHarness(t)
	h.appr.logins = people.Logins{{Source: approval.LegacyAdapter, Subject: "anna-login"}: "anna", {Source: approval.LegacyAdapter, Subject: "ben"}: "ben"}
	_, _ = ackFor(t, h)
	pushes := h.ha.takePushes()
	if len(pushes) == 0 {
		t.Fatal("nothing delivered")
	}
	h.w.Answered(pressed("anna-login", action(t, pushes[0], actionYes)))
	waitFor(t, func() bool { acks, _ := h.store.Acks(context.Background()); return len(acks) == 1 })
	if strings.Contains(h.logs.String(), "not acknowledged") {
		t.Errorf("refused:\n%s", h.logs.String())
	}
}

// An approver with devices but no login of the sign-in source is logged when a
// confirmation is asked for.
func TestAcknowledgementRecipientWithoutALoginIsLogged(t *testing.T) {
	h := newHarness(t)
	h.appr.logins = people.Logins{{Source: approval.LegacyAdapter, Subject: "ben"}: "ben"}
	_, _ = ackFor(t, h)
	if logs := h.logs.String(); !strings.Contains(logs, "no login of the sign-in source") || !strings.Contains(logs, "user_id=anna") ||
		strings.Contains(logs, "user_id=ben") {
		t.Errorf("not logged as expected:\n%s", logs)
	}
}

// Home-Mandate's own account is neither told of an alarm nor asked nor heard, whatever ID
// its person has: here anna's login became the own account.
func TestTheOwnAccountOfAnotherIDNeverConfirms(t *testing.T) {
	h := newHarness(t)
	h.appr.list = h.appr.list[:2] // anna and ben
	h.appr.logins = people.Logins{{Source: approval.LegacyAdapter, Subject: "anna-login"}: "anna", {Source: approval.LegacyAdapter, Subject: "ben"}: "ben"}
	pending, cert := ackFor(t, h)
	press := action(t, h.ha.takePushes()[0], actionYes)
	h.w.cfg.ServiceUser = func() string { return "anna-login" }
	if err := h.w.AnswerAck(context.Background(), pending.ID, "anna", true); !errors.Is(err, ErrNotApprover) {
		t.Errorf("answer of the own account in the UI = %v", err)
	}
	h.w.Answered(pressed("anna-login", press))
	waitFor(t, func() bool { return strings.Contains(h.logs.String(), "not acknowledged") })
	if acks, _ := h.store.Acks(context.Background()); len(acks) != 0 {
		t.Fatal("acknowledged by the own account")
	}
	// Only anna may confirm, so that nobody is left to ask.
	if _, err := h.w.RequestAck(context.Background(), cert.Digest, "ben"); !errors.Is(err, ErrNoApprover) {
		t.Errorf("RequestAck = %v, want ErrNoApprover", err)
	}
	h.spotter.add(foreign("b", t0, t0.Add(90*24*time.Hour)))
	h.clock.advance(Interval)
	h.round()
	if p := h.ha.takePushes(); len(p) != 1 || p[0].service != "mobile_app_pixel" {
		t.Errorf("told of an alarm: %+v, want ben alone", p)
	}
}

// While it cannot be told who the own account is, nobody is asked, nobody confirms and
// nobody is told; the alarm is told later.
func TestAnUnclearOwnAccountIsNotTold(t *testing.T) {
	h := newHarness(t)
	pending, cert := ackFor(t, h)
	h.ha.takePushes()
	h.appr.holdsErr = errors.New("database closed")
	if err := h.w.AnswerAck(context.Background(), pending.ID, "anna", true); !errors.Is(err, ErrNotApprover) {
		t.Errorf("answer in the UI = %v", err)
	}
	h.clock.advance(time.Hour) // the confirmation has ended
	if _, err := h.w.RequestAck(context.Background(), cert.Digest, "anna"); !errors.Is(err, ErrNoApprover) {
		t.Errorf("RequestAck = %v, want ErrNoApprover", err)
	}
	h.spotter.add(foreign("b", t0, t0.Add(90*24*time.Hour)))
	h.clock.advance(Interval)
	h.round()
	if p := h.ha.takePushes(); len(p) != 0 {
		t.Errorf("told: %+v", p)
	}
	if logs := h.logs.String(); !strings.Contains(logs, "not known whether") || !strings.Contains(logs, "user_id=anna") {
		t.Errorf("not logged:\n%s", logs)
	}
	h.appr.holdsErr = nil
	h.clock.advance(Interval)
	h.round()
	if p := h.ha.takePushes(); len(p) != 2 {
		t.Errorf("told once it is known: %+v, want anna and ben", p)
	}
}
