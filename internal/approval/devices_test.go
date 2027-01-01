// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// Tests of the approvers' devices as channels of an adapter (gateway step 5b).

// The version of approvers whose devices are all phones of Home Assistant is the one of
// before: approvers stored before an update keep their version (computed on main
// 1f13f99, when devices were notify services).
func TestApproverVersionOfPhonesIsUnchanged(t *testing.T) {
	list := []Approver{
		{UserID: "u1", Language: "de", UI: true, UICritical: true, Devices: []Device{{Channel: phone("mobile_app_iphone"), Critical: true}, {Channel: phone("mobile_app_mac")}}},
		{UserID: "u2", Devices: []Device{{Channel: phone("mobile_app_pixel_9")}}},
		{UserID: "u3", UI: true},
	}
	if got, want := versionOf(list), "175678625428082847541460083157f0"; got != want {
		t.Errorf("version = %s, want %s", got, want)
	}
	if got, want := versionOf(nil), "e3b0c44298fc1c149afbf4c8996fb924"; got != want {
		t.Errorf("version of none = %s, want %s", got, want)
	}
	// The same address of another adapter or kind is another version.
	versions := map[string]bool{versionOf(list): true}
	for _, ch := range []platform.Channel{
		{Adapter: "other", Kind: platform.ChannelPush, Address: "mobile_app_pixel_9"},
		{Adapter: LegacyAdapter, Kind: "mail", Address: "mobile_app_pixel_9"},
	} {
		other := slices.Clone(list)
		other[1] = Approver{UserID: "u2", Devices: []Device{{Channel: ch}}}
		v := versionOf(other)
		if versions[v] {
			t.Errorf("%+v: version %s taken already", ch, v)
		}
		versions[v] = true
	}
}

// otherChecks admit the phones of Home Assistant and any push channel of a second adapter.
func otherChecks() map[string]ChannelCheck {
	return map[string]ChannelCheck{LegacyAdapter: testChecks[LegacyAdapter], "other": func(ch platform.Channel) error {
		if ch.Adapter != "other" || ch.Kind != platform.ChannelPush {
			return platform.ErrInvalidChannel
		}
		return nil
	}}
}

// A device is stored only if the contract and the check of its adapter admit its channel,
// once per person, adapter, kind and address; the adapter comes from the stored channel.
func TestPutApproverChecksTheChannelOfEachDevice(t *testing.T) {
	other := func(address string) platform.Channel {
		return platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: address}
	}
	for _, tc := range []struct {
		name    string
		devices []platform.Channel
		ok      bool
	}{
		{"a phone", []platform.Channel{phone("mobile_app_pixel_9")}, true},
		{"the same address of two adapters", []platform.Channel{phone("mobile_app_pixel_9"), other("mobile_app_pixel_9")}, true},
		{"a channel of the second adapter", []platform.Channel{other("anna@example")}, true},
		{"an adapter without a check", []platform.Channel{{Adapter: "mallory", Kind: platform.ChannelPush, Address: "mobile_app_pixel_9"}}, false},
		{"no adapter", []platform.Channel{{Kind: platform.ChannelPush, Address: "mobile_app_pixel_9"}}, false},
		{"an unknown kind", []platform.Channel{{Adapter: LegacyAdapter, Kind: "mail", Address: "mobile_app_pixel_9"}}, false},
		{"no kind", []platform.Channel{{Adapter: LegacyAdapter, Address: "mobile_app_pixel_9"}}, false},
		{"an address the adapter refuses", []platform.Channel{phone("telegram_family")}, false},
		{"an address the contract refuses", []platform.Channel{other("anna example")}, false},
		{"the same channel twice", []platform.Channel{other("anna@example"), other("anna@example")}, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			a, _ := newApprovers(t)
			a.checks = otherChecks()
			ap := Approver{UserID: u1}
			for i, ch := range tc.devices {
				ap.Devices = append(ap.Devices, Device{Channel: ch, Critical: i == 0})
			}
			err := a.Put(context.Background(), ap, changer)
			if (err == nil) != tc.ok || err != nil && !errors.Is(err, ErrInvalidApprover) {
				t.Fatalf("Put = %v, want ok %v", err, tc.ok)
			}
			// The cause stays: a twin, or why the contract or the adapter refused it.
			if want := errDuplicateDevice; err != nil && tc.name == "the same channel twice" && !errors.Is(err, want) ||
				err != nil && tc.name != "the same channel twice" && !errors.Is(err, platform.ErrInvalidChannel) {
				t.Errorf("Put = %v, cause lost", err)
			}
			list, err := a.List(context.Background())
			if err != nil {
				t.Fatal(err)
			}
			if !tc.ok {
				if len(list) != 0 {
					t.Errorf("stored %+v", list)
				}
				return
			}
			want := slices.Clone(ap.Devices)
			slices.SortFunc(want, func(x, y Device) int {
				return strings.Compare(x.Channel.Address+" "+x.Channel.Adapter, y.Channel.Address+" "+y.Channel.Adapter)
			})
			if len(list) != 1 || !slices.Equal(list[0].Devices, want) {
				t.Errorf("stored %+v, want %+v", list, want)
			}
		})
	}
}

// The approvers without checks store no device: NewApprovers keeps its own copy.
func TestApproversWithoutChecksStoreNoDevice(t *testing.T) {
	checks := otherChecks()
	a := NewApprovers(nil, nil, checks, nil)
	delete(checks, LegacyAdapter)
	if a.checks[LegacyAdapter] == nil {
		t.Error("the checks were not copied")
	}
	b, _ := newApprovers(t)
	b.checks = nil
	if err := b.Put(context.Background(), Approver{UserID: u1, Devices: phones("mobile_app_pixel_9")}, changer); !errors.Is(err, ErrInvalidApprover) {
		t.Errorf("Put without checks = %v", err)
	}
}

// A request goes out over the adapter of each device, to its channel; the adapter comes
// from the stored channel. An answer counts only from an adapter it went out over (S5-F4)
// and only from a login of the gateway's sign-in source (S6-F4): since step 6b, an answer
// from the device's adapter that is not the sign-in source no longer counts either, with
// a user ID that looks like the approver's.
func TestRequestsGoOverTheAdaptersOfTheDevices(t *testing.T) {
	other := &fake.Notifier{Adapter: "other"}
	svc, approvers := newService(t, time.Minute, other)
	approvers.checks = otherChecks()
	ch := platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "anna@example"}
	if err := approvers.Put(context.Background(), Approver{UserID: u1, Devices: []Device{{Channel: ch, Critical: true}}}, changer); err != nil {
		t.Fatal(err)
	}
	req := request()
	req.Approvers = []string{u1}
	p, err := svc.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithTimeout(context.Background(), testwait.Long)
	defer cancel()
	sent, err := other.WaitSent(ctx, 1)
	if err != nil || sent[0].Channel != ch {
		t.Fatalf("sent %+v, %v", sent, err)
	}
	// An answer from Home Assistant's adapter does not count; one from the device's does.
	svc.Answered(platform.Answer{Adapter: LegacyAdapter, User: u1, Choice: sent[0].Message.Choices[0].ID})
	if res := result(t, p); res.Outcome != OutcomeInvalidResponse {
		t.Errorf("answer from another adapter = %+v", res)
	}
	p, err = svc.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	// The second request, the warning about the first answer comes in any order.
	sent, err = other.WaitSent(ctx, 3)
	if err != nil {
		t.Fatal(err)
	}
	second := slices.IndexFunc(sent, func(d fake.Delivery) bool { return len(d.Message.Choices) > 0 && d.Message.Key != sent[0].Message.Key })
	if second < 0 {
		t.Fatalf("no second request in %+v", sent)
	}
	other.Press(svc, u1, sent[second], 0)
	if res := result(t, p); res.Outcome != OutcomeInvalidResponse || res.By != "account:"+u1 {
		t.Errorf("answer from the device's adapter, which is not the sign-in source = %+v", res)
	}
}

// Rows of the journal written by 0.1.x name only a notify service: they are phones of Home
// Assistant. Rows of today name the channel with all its parts. A device of neither form
// (empty, null, a user alone, parts of a channel, parts of both forms, a channel the
// contract refuses), or a column that is no JSON, is left out and reported.
func TestDecodeNotified(t *testing.T) {
	for _, tc := range []struct {
		name, column string
		want         []Notified
		err          bool
	}{
		{"old form", `[{"user_id":"u1","service":"mobile_app_markus","lang":"de"},{"user_id":"u2","service":"mobile_app_anna","lang":""}]`,
			[]Notified{{"u1", phone("mobile_app_markus"), "de"}, {"u2", phone("mobile_app_anna"), ""}}, false},
		{"new form", `[{"user_id":"u1","adapter":"other","kind":"push","address":"anna@example","lang":"en"}]`,
			[]Notified{{"u1", platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "anna@example"}, "en"}}, false},
		{"both in one column", `[{"user_id":"u1","service":"mobile_app_markus","lang":"de"},{"user_id":"u2","adapter":"hass","kind":"push","address":"mobile_app_anna","lang":"en"}]`,
			[]Notified{{"u1", phone("mobile_app_markus"), "de"}, {"u2", phone("mobile_app_anna"), "en"}}, false},
		{"none", `[]`, []Notified{}, false},
		{"null", `null`, []Notified{}, false},
		{"parts of both forms", `[{"user_id":"u1","service":"mobile_app_markus","address":"mobile_app_anna"},{"user_id":"u2","service":"mobile_app_anna"}]`,
			[]Notified{{"u2", phone("mobile_app_anna"), ""}}, true},
		{"an empty device", `[{}]`, []Notified{}, true},
		{"a null device", `[null,{"user_id":"u2","service":"mobile_app_anna"}]`, []Notified{{"u2", phone("mobile_app_anna"), ""}}, true},
		{"only a user and a language", `[{"user_id":"u1","lang":"de"}]`, []Notified{}, true},
		{"an adapter alone", `[{"user_id":"u1","adapter":"hass"}]`, []Notified{}, true},
		{"a new form without an address", `[{"user_id":"u1","adapter":"hass","kind":"push","lang":"de"}]`, []Notified{}, true},
		{"a new form without a kind", `[{"user_id":"u1","adapter":"hass","address":"mobile_app_markus"}]`, []Notified{}, true},
		{"a new form of an unknown kind", `[{"user_id":"u1","adapter":"hass","kind":"mail","address":"mobile_app_markus"}]`, []Notified{}, true},
		{"a new form with a space in the address", `[{"user_id":"u1","adapter":"hass","kind":"push","address":"mobile app"}]`, []Notified{}, true},
		{"an old form with an adapter", `[{"user_id":"u1","service":"mobile_app_markus","adapter":"hass"}]`, []Notified{}, true},
		{"no JSON", `[{"user_id":`, []Notified{}, true},
		{"a wrong type", `[{"user_id":7,"service":"mobile_app_markus","lang":"de"}]`, []Notified{{"", phone("mobile_app_markus"), "de"}}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, err := decodeNotified([]byte(tc.column))
			if (err != nil) != tc.err || !slices.Equal(got, tc.want) {
				t.Errorf("decodeNotified = %+v, %v; want %+v, error %v", got, err, tc.want, tc.err)
			}
		})
	}
}

// The journal writes the new form, and reads back what it wrote.
func TestNotifiedRoundTrip(t *testing.T) {
	je := newJournalEnv(t)
	o := je.open(t, idOpen)
	row := je.rows(t)[0]
	if want := `[{"user_id":"` + u1 + `","adapter":"hass","kind":"push","address":"mobile_app_markus","lang":"de"},` +
		`{"user_id":"` + u2 + `","adapter":"hass","kind":"push","address":"mobile_app_anna","lang":"en"}]`; row.Notified != want {
		t.Errorf("notified = %s, want %s", row.Notified, want)
	}
	got, err := decodeNotified([]byte(row.Notified))
	if err != nil || !slices.Equal(got, o.Notified) {
		t.Errorf("read back %+v, %v; want %+v", got, err, o.Notified)
	}
}

// After an update from 0.1.6 the rows of the old form are ended by Recover and announced
// to the phones they name, in their languages. Those rows have no bindings: each device
// takes the binding its approver's stored device has now (bound at its first resolution),
// as the adapters send only to bound devices; one whose approver's device waits for a
// choice is not told.
func TestOldJournalRowsAreRecoveredAndAnnounced(t *testing.T) {
	je := newJournalEnv(t)
	ctx := context.Background()
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_markus": {Channel: boundPhone("mobile_app_markus", "dev-1"), State: platform.ChannelOK},
		"mobile_app_anna":   {Channel: boundPhone("mobile_app_anna", "dev-2"), State: platform.ChannelOK},
		"mobile_app_tablet": {Channel: phone("mobile_app_tablet"), State: platform.ChannelAmbiguous},
	}}
	je.approvers.SetResolver(LegacyAdapter, r.resolve, nil)
	je.open(t, idOpen)
	je.open(t, idExecuting)
	if err := je.journal.Executing(ctx, idExecuting, audit.Approval{Outcome: OutcomeApproved, By: u1, Via: ViaPush, At: je.now}); err != nil {
		t.Fatal(err)
	}
	old, _ := json.Marshal([]map[string]string{{"user_id": u1, "service": "mobile_app_markus", "lang": "de"}, {"user_id": u2, "service": "mobile_app_anna", "lang": "en"},
		{"user_id": u1, "service": "mobile_app_tablet", "lang": "de"}, {"user_id": u2, "service": "mobile_app_markus", "lang": "en"}})
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = ?`, string(old)); err != nil {
		t.Fatal(err)
	}
	if r, err := je.journal.Recover(ctx, je.log); err != nil || r.Interrupted != 1 || r.Unknown != 1 {
		t.Fatalf("Recover = %+v, %v", r, err)
	}
	if n, err := je.journal.Announce(ctx, boundOnly{je.notifier}, je.approvers); err != nil || n != 2 {
		t.Fatalf("Announce = %d, %v", n, err)
	}
	if c := je.notifier.count(); c != 4 {
		t.Errorf("%d notices sent, want 4", c)
	}
	got := map[string]string{}
	for range 4 {
		s := je.notifier.next(t)
		got[s.service+" "+s.n.Key] = s.n.Title
	}
	want := map[string]string{
		"mobile_app_markus " + tagPrefix + idOpen: "Freigabe-Anfrage beendet", "mobile_app_anna " + tagPrefix + idOpen: "Approval request ended",
		"mobile_app_markus " + tagPrefix + idExecuting: "Bitte prüfen: Front door", "mobile_app_anna " + tagPrefix + idExecuting: "Please check: Front door",
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s: %q, want %q (all %v)", k, got[k], v, got)
		}
	}
	for _, r := range je.rows(t) {
		if r.Notice != "" {
			t.Errorf("notice owed still: %+v", r)
		}
	}
}

// If the approvers cannot be read, a notice for a device of the old form reaches nobody:
// the log says why, and the notice is owed still.
func TestNoticeWithoutApproversIsLogged(t *testing.T) {
	je := newJournalEnv(t)
	ctx := context.Background()
	je.open(t, idOpen)
	old, _ := json.Marshal([]map[string]string{{"user_id": u1, "service": "mobile_app_markus", "lang": "de"}})
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = ?`, string(old)); err != nil {
		t.Fatal(err)
	}
	if _, err := je.journal.Recover(ctx, je.log); err != nil {
		t.Fatal(err)
	}
	unreadable, db := newApproversDB(t)
	_ = db.Close()
	if _, err := je.journal.Announce(ctx, boundOnly{je.notifier}, unreadable); err != nil {
		t.Fatal(err)
	}
	if out := je.logs.String(); !strings.Contains(out, "approvers not read") || !strings.Contains(out, "database is closed") {
		t.Errorf("log:\n%s", out)
	}
	if rows := je.rows(t); len(rows) != 1 || rows[0].Notice == "" || je.notifier.count() != 0 {
		t.Errorf("rows %+v, %d sent", rows, je.notifier.count())
	}
}

// A row whose devices cannot be read is logged and its notice not sent again, as before;
// a device of no known form is left out and the others are still told.
func TestUnreadableJournalDevices(t *testing.T) {
	je := newJournalEnv(t)
	ctx := context.Background()
	je.open(t, idOpen)
	je.open(t, idExecuting)
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = '[{' WHERE id = ?`, idOpen); err != nil {
		t.Fatal(err)
	}
	if _, err := je.db.Exec(`UPDATE approval_journal SET notified = ? WHERE id = ?`,
		`[{"user_id":"`+u1+`","service":"mobile_app_markus","address":"mobile_app_x"},{},null,{"user_id":"`+u1+`","lang":"de"},`+
			`{"adapter":"hass"},{"user_id":"`+u2+`","service":"mobile_app_anna","lang":"en"}]`, idExecuting); err != nil {
		t.Fatal(err)
	}
	if _, err := je.journal.Recover(ctx, je.log); err != nil {
		t.Fatal(err)
	}
	if n, err := je.journal.Announce(ctx, je.notifier, nil); err != nil || n != 1 { // the other names nobody
		t.Fatalf("Announce = %d, %v", n, err)
	}
	if s := je.notifier.next(t); s.service != "mobile_app_anna" || s.n.Key != tagPrefix+idExecuting {
		t.Errorf("sent %+v", s)
	}
	if c := je.notifier.count(); c != 1 {
		t.Errorf("%d notices sent, want 1", c)
	}
	// Each row's unreadable devices are logged once, with the row; the notice still went
	// to the device that could be read.
	logs := je.logs.String()
	if strings.Count(logs, "journal devices unreadable") != 2 || !strings.Contains(logs, "id="+idOpen) || !strings.Contains(logs, "id="+idExecuting) ||
		strings.Contains(logs, "not sent") {
		t.Errorf("log = %s", logs)
	}
	for _, r := range je.rows(t) {
		if r.Notice != "" {
			t.Errorf("notice owed still: %+v", r)
		}
	}
}
