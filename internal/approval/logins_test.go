// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// byAdapter delivers each message with the fake adapter its channel names.
type byAdapter map[string]*fake.Notifier

func (b byAdapter) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	n, ok := b[ch.Adapter]
	if !ok {
		return fake.ErrOtherAdapter
	}
	return n.Send(ctx, ch, m)
}

// loginsEnv is a request to u1, who has a phone of Home Assistant (the sign-in source)
// and a device of a second adapter "other": the request goes out over both.
type loginsEnv struct {
	svc         *Service
	approvers   *Approvers
	hass, other *fake.Notifier
	pending     Pending
	viaHass     fake.Delivery
	viaOther    fake.Delivery
	logs        *safeBuffer
}

func newLoginsEnv(t *testing.T) loginsEnv {
	t.Helper()
	e := loginsEnv{hass: &fake.Notifier{Adapter: LegacyAdapter}, other: &fake.Notifier{Adapter: "other"}, logs: &safeBuffer{}}
	e.svc, e.approvers = newService(t, time.Minute, byAdapter{LegacyAdapter: e.hass, "other": e.other})
	e.svc.cfg.ResendDelay = time.Millisecond
	e.svc.cfg.Logger = slog.New(slog.NewTextHandler(e.logs, nil))
	e.approvers.checks = otherChecks()
	if err := e.approvers.Put(context.Background(), Approver{UserID: u1, Devices: []Device{{Channel: phone("mobile_app_markus"), Critical: true},
		{Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "markus@example"}, Critical: true}}}, changer); err != nil {
		t.Fatal(err)
	}
	e.start(t, u1)
	return e
}

// start sends a request to approver and waits until both adapters have it.
func (e *loginsEnv) start(t *testing.T, approver string) {
	t.Helper()
	req := request()
	req.Approvers = []string{approver}
	viaHass, viaOther := len(e.hass.Sent())+1, len(e.other.Sent())+1
	p, err := e.svc.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	e.pending = p
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	h, err := e.hass.WaitSent(ctx, viaHass)
	if err != nil {
		t.Fatal(err)
	}
	e.viaHass = h[len(h)-1]
	if approver != u1 {
		return
	}
	o, err := e.other.WaitSent(ctx, viaOther)
	if err != nil {
		t.Fatal(err)
	}
	e.viaOther = o[len(o)-1]
}

// S6-F4: the request went out over the second adapter too, but its answer with the
// approver's user ID counts as one of anyone else, as it is no login of the sign-in
// source: invalid_response, logged with the reason.
func TestAnswerOfASecondAdapterWithTheSameUserIsRefused(t *testing.T) {
	e := newLoginsEnv(t)
	e.other.Press(e.svc, u1, e.viaOther, 0)
	if res := result(t, e.pending); res.Outcome != OutcomeInvalidResponse || res.By != u1 {
		t.Errorf("result = %+v", res)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "reason=unknown_login") || !strings.Contains(logs, "adapter=other") {
		t.Errorf("refusal not logged with its reason:\n%s", logs)
	}
}

// The same approver's answer from the sign-in source counts, from either of its
// choices.
func TestAnswerOfTheSignInSourceCounts(t *testing.T) {
	e := newLoginsEnv(t)
	e.hass.Press(e.svc, u1, e.viaHass, 0)
	if res := result(t, e.pending); res.Outcome != OutcomeApproved || res.By != u1 || res.Via != ViaPush {
		t.Errorf("result = %+v", res)
	}
	e.start(t, u1)
	e.hass.Press(e.svc, u1, e.viaHass, 1)
	if res := result(t, e.pending); res.Outcome != OutcomeRejected || res.By != u1 {
		t.Errorf("result = %+v", res)
	}
}

// S6-F4: a dismissal from the second adapter sends nothing again; one from the sign-in
// source does.
func TestDismissalOfASecondAdapterIsIgnored(t *testing.T) {
	e := newLoginsEnv(t)
	e.other.Dismiss(e.svc, u1, e.viaOther)
	time.Sleep(testwait.Never) // the resend waits 1 ms; nothing must come
	if n := len(e.hass.Sent()) + len(e.other.Sent()); n != 2 {
		t.Fatalf("%d messages after a dismissal of the second adapter, want 2", n)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "reason=unknown_login") {
		t.Errorf("ignored dismissal not logged:\n%s", logs)
	}
	e.hass.Dismiss(e.svc, u1, e.viaHass)
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	if _, err := e.hass.WaitSent(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if _, err := e.other.WaitSent(ctx, 2); err != nil {
		t.Fatal(err)
	}
	if !e.svc.IsOpen(e.pending.ID) {
		t.Error("a dismissal ended the request")
	}
}

// S6-F4: an approver whose person has no login of the sign-in source (only a person of
// another source, stored by hand) cannot answer with their person ID from the sign-in
// source either: the ID is no login.
func TestAnswerOfAnUnknownLoginIsRefused(t *testing.T) {
	e := newLoginsEnv(t)
	e.svc.CancelAll()
	persons := testPersons(t, e.approvers.db)
	id, err := persons.Ensure(context.Background(), people.Login{Source: "openhab", Subject: "anna"}, people.SightingSignIn)
	if err != nil {
		t.Fatal(err)
	}
	// Such a person cannot be added as approver, the subject of the sign-in source would
	// name another person.
	if err := e.approvers.Put(context.Background(), Approver{UserID: id, Devices: phones("mobile_app_anna")}, changer); !errors.Is(err, ErrInvalidApprover) ||
		!errors.Is(err, people.ErrLoginConflict) {
		t.Fatalf("Put of a person of another source = %v", err)
	}
	if _, err := e.approvers.db.Exec(`INSERT INTO approvers (user_id, created_at) VALUES (?, 't')`, id); err != nil {
		t.Fatal(err)
	}
	if _, err := e.approvers.db.Exec(`INSERT INTO approver_devices (user_id, address) VALUES (?, 'mobile_app_anna')`, id); err != nil {
		t.Fatal(err)
	}
	e.start(t, id)
	e.hass.Press(e.svc, id, e.viaHass, 0)
	if res := result(t, e.pending); res.Outcome != OutcomeInvalidResponse || res.By != id {
		t.Errorf("result = %+v", res)
	}
	if logs := e.logs.String(); !strings.Contains(logs, "reason=unknown_login") {
		t.Errorf("refusal not logged with its reason:\n%s", logs)
	}
}

// An approver is a person: adding one is a sighting of their login of the sign-in
// source; without persons nobody is added.
func TestPutMakesTheApproverAPerson(t *testing.T) {
	a, _ := newApprovers(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_markus")}, changer); err != nil {
		t.Fatal(err)
	}
	var person, confirmed string
	if err := a.db.QueryRow(`SELECT person_id, confirmed FROM person_logins WHERE source = 'hass' AND subject = ?`, u1).Scan(&person, &confirmed); err != nil ||
		person != u1 || confirmed != "approver" {
		t.Errorf("login %q %q, %v", person, confirmed, err)
	}
	logins, err := a.Logins(ctx, []string{u1, u2})
	if id, ok := logins.Person(LegacyAdapter, u1); err != nil || len(logins) != 1 || !ok || id != u1 {
		t.Errorf("Logins = %+v, %v", logins, err)
	}
	without := NewApprovers(a.db, a.rec, testChecks, nil)
	if err := without.Put(ctx, Approver{UserID: u2, Devices: phones("mobile_app_anna")}, changer); !errors.Is(err, ErrNoPersons) {
		t.Errorf("Put without persons = %v", err)
	}
	if l, err := without.Logins(ctx, []string{u1}); err != nil || len(l) != 0 {
		t.Errorf("Logins without persons = %+v, %v", l, err)
	}
	// The persons' store fails: nothing is stored.
	broken := NewApprovers(a.db, a.rec, testChecks, testPersons(t, a.db))
	_ = a.db.Close()
	if err := broken.Put(ctx, Approver{UserID: u2, Devices: phones("mobile_app_anna")}, changer); err == nil || errors.Is(err, ErrInvalidApprover) {
		t.Errorf("Put with a closed database = %v", err)
	}
}

// Gateway step 6b: approvers stored since persons are (migration 0027) keep the version
// of before, pinned in TestApproverVersionOfPhonesIsUnchanged: the persons are not part
// of it.
func TestApproverVersionAfterThePersonsMigration(t *testing.T) {
	a, _ := newApprovers(t)
	ctx := context.Background()
	for _, ap := range []Approver{
		{UserID: "u1", Language: "de", UI: true, UICritical: true, Devices: []Device{{Channel: phone("mobile_app_iphone"), Critical: true}, {Channel: phone("mobile_app_mac")}}},
		{UserID: "u2", Devices: []Device{{Channel: phone("mobile_app_pixel_9")}}},
		{UserID: "u3", UI: true},
	} {
		if err := a.Put(ctx, ap, changer); err != nil {
			t.Fatal(err)
		}
	}
	if v, err := a.Version(ctx); err != nil || v != "175678625428082847541460083157f0" {
		t.Errorf("version = %s, %v", v, err)
	}
	var persons int
	if err := a.db.QueryRow(`SELECT count(*) FROM persons`).Scan(&persons); err != nil || persons != 3 {
		t.Errorf("%d persons, %v", persons, err)
	}
}
