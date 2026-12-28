// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"log/slog"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// boundPhone is the phone of service bound to the device id.
func boundPhone(service, id string) platform.Channel {
	ch := phone(service)
	ch.Binding = id
	return ch
}

// A device is stored with the binding its adapter gave it and listed with it; the binding
// is no part of the version, and a device is still there once per address.
func TestApproversStoreBindings(t *testing.T) {
	a, _ := newApprovers(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_markus", "mobile_app_mac")}, changer); err != nil {
		t.Fatal(err)
	}
	unbound, err := a.Version(ctx)
	if err != nil {
		t.Fatal(err)
	}
	devices := []Device{{Channel: boundPhone("mobile_app_markus", "dev-1"), Critical: true}, {Channel: phone("mobile_app_mac"), Critical: true}}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: devices}, changer); err != nil {
		t.Fatal(err)
	}
	list, err := a.List(ctx)
	if err != nil || !slices.Equal(list[0].Devices, []Device{devices[1], devices[0]}) {
		t.Fatalf("list = %+v, %v", list, err)
	}
	if v, _ := a.Version(ctx); v != unbound {
		t.Errorf("version with a binding %s, without %s", v, unbound)
	}
	twice := []Device{{Channel: boundPhone("mobile_app_markus", "dev-1")}, {Channel: boundPhone("mobile_app_markus", "dev-2")}}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: twice}, changer); !errors.Is(err, ErrInvalidApprover) {
		t.Errorf("one address with two bindings: %v", err)
	}
}

// resolver is an adapter's Resolve for tests: the status of each channel by its address,
// or the error.
type resolver struct {
	mu     sync.Mutex
	status map[string]platform.ChannelStatus
	err    error
	asked  [][]platform.Channel
}

func (r *resolver) resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.asked = append(r.asked, slices.Clone(chs))
	if r.err != nil {
		return nil, r.err
	}
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		st, ok := r.status[ch.Address]
		if !ok {
			st = platform.ChannelStatus{Channel: ch, State: platform.ChannelOK}
		}
		out[i] = st
	}
	return out, nil
}

// rawDevices are the stored devices of everyone, with their bindings, as the table has
// them: user, address, binding (- for none).
func rawDevices(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT user_id, address, coalesce(binding, '-') FROM approver_devices ORDER BY user_id, address`)
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var out []string
	for rows.Next() {
		var user, address, binding string
		if err := rows.Scan(&user, &address, &binding); err != nil {
			t.Fatal(err)
		}
		out = append(out, user+" "+address+" "+binding)
	}
	return strings.Join(out, "; ")
}

// List asks the adapters what is behind the stored devices: a device bound now (F5) and
// one that followed its phone to a new address (F3) are stored so, with a log line; each
// device carries its state and name. An adapter that cannot tell leaves the devices as
// they are, state unknown; a change the adapter must not make is not stored.
func TestListResolvesTheDevices(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_alt", "dev-1"), Critical: true},
		{Channel: phone("mobile_app_mac")}, {Channel: phone("mobile_app_twin")}}}, changer); err != nil {
		t.Fatal(err)
	}
	if err := a.Put(ctx, Approver{UserID: u2, Devices: []Device{{Channel: phone("mobile_app_anna")}, {Channel: phone("mobile_app_odd")},
		{Channel: phone("mobile_app_neu")}, {Channel: boundPhone("mobile_app_gone", "dev-9")}}}, changer); err != nil {
		t.Fatal(err)
	}
	before, _ := a.Version(ctx)
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_alt":  {Channel: boundPhone("mobile_app_neu", "dev-1"), State: platform.ChannelOK, Name: "Neues Handy"},
		"mobile_app_mac":  {Channel: boundPhone("mobile_app_mac", "dev-2"), State: platform.ChannelOK, Name: "Mac"},
		"mobile_app_twin": {Channel: phone("mobile_app_twin"), State: platform.ChannelAmbiguous},
		"mobile_app_anna": {Channel: boundPhone("mobile_app_anna", "dev-3"), State: platform.ChannelOK, Name: "Annas Pixel"},
		// An adapter must keep its own adapter and kind and give a valid channel.
		"mobile_app_odd": {Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "mobile_app_odd", Binding: "x"}, State: platform.ChannelOK},
		// u2 has the address u1's phone moved to: it is bound to its own device.
		"mobile_app_neu":  {Channel: boundPhone("mobile_app_neu", "dev-4"), State: platform.ChannelOK, Name: "Bens Handy"},
		"mobile_app_gone": {Channel: boundPhone("mobile_app_gone", "dev-9"), State: platform.ChannelMissing},
	}}
	var logs bytes.Buffer
	a.SetResolver(LegacyAdapter, r.resolve, slog.New(slog.NewTextHandler(&logs, nil)))
	list, err := a.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	type shown struct {
		channel platform.Channel
		state   platform.ChannelState
		name    string
	}
	var got []shown
	for _, ap := range list {
		for _, d := range ap.Devices {
			got = append(got, shown{d.Channel, d.State, d.Name})
		}
	}
	want := []shown{
		{boundPhone("mobile_app_mac", "dev-2"), platform.ChannelOK, "Mac"},
		{boundPhone("mobile_app_neu", "dev-1"), platform.ChannelOK, "Neues Handy"},
		{phone("mobile_app_twin"), platform.ChannelAmbiguous, ""},
		{boundPhone("mobile_app_anna", "dev-3"), platform.ChannelOK, "Annas Pixel"},
		{boundPhone("mobile_app_gone", "dev-9"), platform.ChannelMissing, ""},
		{boundPhone("mobile_app_neu", "dev-4"), platform.ChannelOK, "Bens Handy"},
		{phone("mobile_app_odd"), platform.ChannelOK, ""},
	}
	if !slices.Equal(got, want) {
		t.Errorf("listed\n%+v\nwant\n%+v", got, want)
	}
	if raw, want := rawDevices(t, db), u1+" mobile_app_mac dev-2; "+u1+" mobile_app_neu dev-1; "+u1+" mobile_app_twin -; "+
		u2+" mobile_app_anna dev-3; "+u2+" mobile_app_gone dev-9; "+u2+" mobile_app_neu dev-4; "+u2+" mobile_app_odd -"; raw != want {
		t.Errorf("stored %s\nwant   %s", raw, want)
	}
	if after, _ := a.Version(ctx); after == before {
		t.Error("the version did not change with a new address")
	}
	for _, line := range []string{"msg=\"approver's device bound\" approver=" + u1 + " adapter=hass address=mobile_app_mac",
		"msg=\"approver's device renamed: following it\" approver=" + u1 + " adapter=hass old_address=mobile_app_alt new_address=mobile_app_neu"} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("log lacks %s:\n%s", line, logs.String())
		}
	}
	if strings.Contains(logs.String(), "dev-") {
		t.Errorf("a binding in the log:\n%s", logs.String())
	}
	// Once stored, nothing changes any more.
	stored := rawDevices(t, db)
	if _, err := a.List(ctx); err != nil || rawDevices(t, db) != stored {
		t.Errorf("second list changed %s, %v", rawDevices(t, db), err)
	}
	// The adapter cannot tell: the devices stay, state unknown.
	r.mu.Lock()
	r.err = errors.New("registry unreadable")
	r.mu.Unlock()
	list, err = a.List(ctx)
	if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || list[0].Devices[0].Channel != boundPhone("mobile_app_mac", "dev-2") {
		t.Errorf("adapter fails: %+v, %v", list, err)
	}
	if rawDevices(t, db) != stored {
		t.Error("stored while the adapter failed")
	}
}

// A device whose new address the person already has keeps its row; the adapter follows
// the phone when it sends anyway.
func TestListKeepsADeviceWhoseNewAddressIsTaken(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_alt", "dev-1")}, {Channel: phone("mobile_app_neu")}}}, changer); err != nil {
		t.Fatal(err)
	}
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_alt": {Channel: boundPhone("mobile_app_neu", "dev-1"), State: platform.ChannelOK},
		"mobile_app_neu": {Channel: phone("mobile_app_neu"), State: platform.ChannelAmbiguous},
	}}
	var logs bytes.Buffer
	a.SetResolver(LegacyAdapter, r.resolve, slog.New(slog.NewTextHandler(&logs, nil)))
	if _, err := a.List(ctx); err != nil {
		t.Fatal(err)
	}
	if raw := rawDevices(t, db); raw != u1+" mobile_app_alt dev-1; "+u1+" mobile_app_neu -" {
		t.Errorf("stored %s", raw)
	}
	if !strings.Contains(logs.String(), "level=WARN") {
		t.Errorf("no warning:\n%s", logs.String())
	}
}

// An adapter that answers with another number of statuses is not believed.
func TestListIgnoresAResolverOfAnotherCount(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_a", "mobile_app_b")}, changer); err != nil {
		t.Fatal(err)
	}
	a.SetResolver(LegacyAdapter, func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
		return []platform.ChannelStatus{{Channel: boundPhone("mobile_app_a", "dev-1"), State: platform.ChannelOK}}, nil
	}, nil)
	list, err := a.List(ctx)
	if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || rawDevices(t, db) != u1+" mobile_app_a -; "+u1+" mobile_app_b -" {
		t.Errorf("list %+v, %v, stored %s", list, err, rawDevices(t, db))
	}
}

// The journal keeps the binding of a device a request went to, so that a notice after a
// restart reaches the same phone; a row of the old form has none.
func TestDecodeNotifiedBinding(t *testing.T) {
	got, err := decodeNotified([]byte(`[{"user_id":"u1","adapter":"hass","kind":"push","address":"mobile_app_markus","binding":"dev-1","lang":"de"}]`))
	if err != nil || !slices.Equal(got, []Notified{{"u1", boundPhone("mobile_app_markus", "dev-1"), "de"}}) {
		t.Errorf("decodeNotified = %+v, %v", got, err)
	}
	for _, column := range []string{`[{"user_id":"u1","service":"mobile_app_markus","binding":"dev-1"}]`,
		`[{"user_id":"u1","adapter":"hass","kind":"push","address":"mobile_app_markus","binding":"dev 1"}]`} {
		if got, err := decodeNotified([]byte(column)); err == nil || len(got) != 0 {
			t.Errorf("decodeNotified(%s) = %+v, %v", column, got, err)
		}
	}
}

func newApproversDB(t *testing.T) (*Approvers, *sql.DB) {
	t.Helper()
	st, err := store.Open(context.Background(), filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	return NewApprovers(st.DB(), audit.New(st.DB(), "household:hm-0123456789ab"), testChecks, testPersons(t, st.DB())), st.DB()
}
