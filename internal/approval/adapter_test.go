// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"log/slog"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// adapterEnv is the service with the approvers u1 and u2 of newService, sending through
// the contract's fake adapter, and the request the approvers got.
type adapterEnv struct {
	svc      *Service
	push     *fake.Notifier
	pending  Pending
	delivery fake.Delivery // u1's
	logs     *safeBuffer
}

func newAdapterEnv(t *testing.T) adapterEnv {
	t.Helper()
	push := &fake.Notifier{Adapter: LegacyAdapter}
	svc, _ := newService(t, time.Minute, push)
	svc.cfg.ResendDelay, svc.cfg.Clearer = time.Millisecond, push
	logs := &safeBuffer{}
	svc.cfg.Logger = slog.New(slog.NewTextHandler(logs, nil))
	p, err := svc.Start(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	sent, err := push.WaitSent(ctx, 2)
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range sent {
		if d.Channel != phone("mobile_app_markus") && d.Channel != phone("mobile_app_anna") {
			t.Fatalf("sent to %+v", d.Channel)
		}
	}
	return adapterEnv{svc: svc, push: push, pending: p, delivery: sent[0], logs: logs}
}

// A request goes out as the contract's message: approve and deny as choices, the
// request's tag as key, kept on a tap.
func TestRequestIsAMessageOfTheContract(t *testing.T) {
	e := newAdapterEnv(t)
	m := e.delivery.Message
	if err := platform.CheckMessage(m); err != nil || len(m.Choices) != 2 || !strings.HasPrefix(m.Choices[0].ID, approvePrefix) ||
		!strings.HasPrefix(m.Choices[1].ID, denyPrefix) || !m.Choices[1].Destructive || !strings.HasPrefix(m.Key, tagPrefix) || !m.Sticky {
		t.Fatalf("message %+v: %v", m, err)
	}
	e.push.Press(fake.InboxJSON(t, e.svc), u1, e.delivery, 0)
	if res := result(t, e.pending); res.Outcome != OutcomeApproved || res.By != u1 || res.Via != ViaPush {
		t.Errorf("result = %+v", res)
	}
	waitCleared(t, e.push, 2)
	for _, c := range e.push.Cleared() {
		if c.Key != m.Key {
			t.Errorf("cleared %+v", c)
		}
	}
}

// S5-F4: an approver's exact choice from an adapter the request did not go out over
// counts as an answer of anyone else: invalid_response, and the approvers are warned.
func TestAnswerFromAnotherAdapterIsInvalid(t *testing.T) {
	e := newAdapterEnv(t)
	e.svc.Answered(platform.Answer{Adapter: "open hab\nlevel=ERROR", User: u1, Choice: e.delivery.Message.Choices[0].ID})
	if res := result(t, e.pending); res.Outcome != OutcomeInvalidResponse || res.By != "account:"+u1 {
		t.Errorf("result = %+v", res)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "reason=adapter_not_used") || !strings.Contains(logs, "adapter=unknown") ||
		strings.Contains(logs, "open hab") {
		t.Errorf("adapter not logged safely:\n%s", logs)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	sent, err := e.push.WaitSent(ctx, 4)
	if err != nil {
		t.Fatal(err)
	}
	for _, w := range sent[2:] {
		if len(w.Message.Choices) != 0 || !strings.Contains(w.Message.Body, u1) {
			t.Errorf("warning %+v", w)
		}
	}
}

// S5-F4: a dismissal from another adapter, or from nobody, does not send the request
// again; one from the adapter it went out over does, once.
func TestDismissalFromAnotherAdapterIsIgnored(t *testing.T) {
	e := newAdapterEnv(t)
	key := e.delivery.Message.Key
	e.svc.Dismissed(platform.Dismissal{Adapter: "openhab", User: u1, Key: key})
	e.svc.Dismissed(platform.Dismissal{Adapter: LegacyAdapter, Key: key})
	time.Sleep(testwait.Never) // the resend waits 1 ms; nothing must come
	if n := len(e.push.Sent()); n != 2 {
		t.Fatalf("%d messages after dismissals that are not ours, want 2", n)
	}
	e.push.Dismiss(fake.InboxJSON(t, e.svc), u1, e.delivery)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	sent, err := e.push.WaitSent(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	if !reflect.DeepEqual(sent[2], e.delivery) {
		t.Errorf("sent again %+v, want %+v", sent[2], e.delivery)
	}
}

// The neutral bell gets the contract's message: no choices, nothing of the request.
func TestBellIsAMessageOfTheContract(t *testing.T) {
	board := &fake.Board{}
	push := &fake.Notifier{Adapter: LegacyAdapter}
	svc, approvers := newService(t, time.Minute, push)
	if err := approvers.Put(context.Background(), Approver{UserID: u1, Devices: phones("mobile_app_markus"), UI: true, Language: "de"}, changer); err != nil {
		t.Fatal(err)
	}
	svc.cfg.Bell, svc.cfg.BellEnabled = board, func() bool { return true }
	svc.cfg.IsAdmin = func(context.Context, string) (bool, error) { return true, nil }
	svc.cfg.Language = func() i18n.Lang { return i18n.EN }
	p, err := svc.Start(context.Background(), request())
	if err != nil {
		t.Fatal(err)
	}
	rung := board.Rung()
	if len(rung) != 1 || !strings.HasPrefix(rung[0].Key, bellPrefix) || len(rung[0].Message.Choices) != 0 || strings.Contains(rung[0].Message.Body, "Front door") {
		t.Fatalf("rung %+v", rung)
	}
	svc.CancelAll()
	_ = result(t, p)
	waitFor(t, func() bool { return len(board.Removed()) == 1 })
	if board.Removed()[0] != rung[0].Key {
		t.Errorf("removed %v", board.Removed())
	}
}

func waitCleared(t *testing.T, push *fake.Notifier, n int) {
	t.Helper()
	waitFor(t, func() bool { return len(push.Cleared()) >= n })
}
