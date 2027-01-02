// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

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
	onePhone := []Device{{Channel: boundPhone("mobile_app_markus", "dev-1")}, {Channel: boundPhone("mobile_app_markus_neu", "dev-1")}}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: onePhone}, changer); !errors.Is(err, ErrInvalidApprover) {
		t.Errorf("one binding at two addresses: %v", err)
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
// them: user, address, binding (- for none yet, ? for none that waits for an
// administrator's choice).
func rawDevices(t *testing.T, db *sql.DB) string {
	t.Helper()
	rows, err := db.Query(`SELECT user_id, address, coalesce(binding, iif(needs_choice, '?', '-')) FROM approver_devices ORDER BY user_id, address`)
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

// shown is what List tells of a device.
type shown struct {
	channel   platform.Channel
	state     platform.ChannelState
	name      string
	blockedBy string
}

func shownOf(list []Approver) []shown {
	var got []shown
	for _, ap := range list {
		for _, d := range ap.Devices {
			got = append(got, shown{d.Channel, d.State, d.Name, d.BlockedBy})
		}
	}
	return got
}

// List asks the adapters what is behind the stored devices. A device without a binding is
// bound at its first resolution if exactly one device has its address (F5), else it waits
// for an administrator's choice; a bound device whose device has another address now is
// changed, and nothing of it is stored (F3). Each device carries its state and name; a
// device that turns bad is a warning with the binding and the addresses, never a name.
// An adapter that cannot tell leaves the devices as they are, state unknown.
func TestListResolvesTheDevices(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_alt", "dev-1"), Critical: true},
		{Channel: phone("mobile_app_mac")}, {Channel: phone("mobile_app_twin")}}}, changer); err != nil {
		t.Fatal(err)
	}
	if err := a.Put(ctx, Approver{UserID: u2, Devices: []Device{{Channel: phone("mobile_app_anna")}, {Channel: phone("mobile_app_odd")},
		{Channel: phone("mobile_app_bad")}, {Channel: phone("mobile_app_neu")}, {Channel: boundPhone("mobile_app_gone", "dev-9")}}}, changer); err != nil {
		t.Fatal(err)
	}
	before, _ := a.Version(ctx)
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_alt":  {Channel: boundPhone("mobile_app_neu", "dev-1"), State: platform.ChannelChanged, Name: "Neues Handy"},
		"mobile_app_mac":  {Channel: boundPhone("mobile_app_mac", "dev-2"), State: platform.ChannelOK, Name: "Mac"},
		"mobile_app_twin": {Channel: phone("mobile_app_twin"), State: platform.ChannelAmbiguous, BlockedBy: "dev-8"},
		"mobile_app_anna": {Channel: boundPhone("mobile_app_anna", "dev-3"), State: platform.ChannelOK, Name: "Annas Pixel"},
		// An adapter must keep its own adapter and kind and give a valid channel.
		"mobile_app_odd": {Channel: platform.Channel{Adapter: "other", Kind: platform.ChannelPush, Address: "mobile_app_odd", Binding: "x"}, State: platform.ChannelOK},
		"mobile_app_bad": {Channel: boundPhone("mobile_app_bad", "dev 5"), State: platform.ChannelOK, Name: "Bad"},
		// u2 has the address u1's phone has now: it is bound to its own device.
		"mobile_app_neu":  {Channel: boundPhone("mobile_app_neu", "dev-4"), State: platform.ChannelOK, Name: "Bens Handy"},
		"mobile_app_gone": {Channel: boundPhone("mobile_app_gone", "dev-9"), State: platform.ChannelMissing},
	}}
	var logs lockedLog
	a.SetResolver(LegacyAdapter, r.resolve, slog.New(slog.NewTextHandler(&logs, nil)))
	list, err := a.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	want := []shown{
		{boundPhone("mobile_app_alt", "dev-1"), platform.ChannelChanged, "Neues Handy", ""},
		{boundPhone("mobile_app_mac", "dev-2"), platform.ChannelOK, "Mac", ""},
		{phone("mobile_app_twin"), platform.ChannelNeedsChoice, "", "dev-8"},
		{boundPhone("mobile_app_anna", "dev-3"), platform.ChannelOK, "Annas Pixel", ""},
		{phone("mobile_app_bad"), platform.ChannelNeedsChoice, "Bad", ""},
		{boundPhone("mobile_app_gone", "dev-9"), platform.ChannelMissing, "", ""},
		{boundPhone("mobile_app_neu", "dev-4"), platform.ChannelOK, "Bens Handy", ""},
		{phone("mobile_app_odd"), platform.ChannelNeedsChoice, "", ""},
	}
	if got := shownOf(list); !slices.Equal(got, want) {
		t.Errorf("listed\n%+v\nwant\n%+v", got, want)
	}
	stored := u1 + " mobile_app_alt dev-1; " + u1 + " mobile_app_mac dev-2; " + u1 + " mobile_app_twin ?; " +
		u2 + " mobile_app_anna dev-3; " + u2 + " mobile_app_bad ?; " + u2 + " mobile_app_gone dev-9; " + u2 + " mobile_app_neu dev-4; " + u2 + " mobile_app_odd ?"
	if raw := rawDevices(t, db); raw != stored {
		t.Errorf("stored %s\nwant   %s", raw, stored)
	}
	if after, _ := a.Version(ctx); after != before {
		t.Error("the version changed without a change of the approvers")
	}
	out := logs.String()
	for _, line := range []string{
		"level=INFO msg=\"approver's device bound\" approver=" + u1 + " adapter=hass address=mobile_app_mac binding=dev-2",
		"level=WARN msg=\"approver's device has another address now: nothing is sent to it until an administrator chooses it again\" approver=" + u1 +
			" adapter=hass binding=dev-1 address=mobile_app_alt new_address=mobile_app_neu",
		"level=WARN msg=\"approver's device not bound: an administrator must choose it\" approver=" + u1 + " adapter=hass address=mobile_app_twin state=ambiguous blocked_by=dev-8",
		"level=WARN msg=\"approver's device not bound: the adapter gave a binding it does not admit\" approver=" + u2 + " adapter=hass address=mobile_app_bad",
		"level=WARN msg=\"approver's device not reachable\" approver=" + u2 + " adapter=hass address=mobile_app_gone binding=dev-9 state=missing",
	} {
		if !strings.Contains(out, line) {
			t.Errorf("log lacks %s:\n%s", line, out)
		}
	}
	for _, name := range []string{"Neues Handy", "Mac\"", "Annas", "Bad\""} {
		if strings.Contains(out, name) {
			t.Errorf("a name in the log: %s\n%s", name, out)
		}
	}
	// Once stored, nothing changes any more, and nothing is warned of again.
	warnings := strings.Count(out, "level=WARN")
	if _, err := a.List(ctx); err != nil || rawDevices(t, db) != stored {
		t.Errorf("second list changed %s, %v", rawDevices(t, db), err)
	}
	if n := strings.Count(logs.String(), "level=WARN"); n != warnings {
		t.Errorf("%d warnings after the second list, %d before:\n%s", n, warnings, logs.String())
	}
	// The adapter cannot tell: the devices stay, state unknown, one warning however often.
	r.mu.Lock()
	r.err = errors.New("registry unreadable")
	r.mu.Unlock()
	for range 3 {
		list, err = a.List(ctx)
		if err != nil || list[0].Devices[1].State != platform.ChannelUnknown || list[0].Devices[1].Channel != boundPhone("mobile_app_mac", "dev-2") {
			t.Errorf("adapter fails: %+v, %v", list, err)
		}
	}
	if rawDevices(t, db) != stored {
		t.Error("stored while the adapter failed")
	}
	if n := strings.Count(logs.String(), "approvers' devices not resolved"); n != 1 {
		t.Errorf("%d warnings of the failing adapter:\n%s", n, logs.String())
	}
}

// A device without a binding gets one only at its first resolution: one without a device
// then, or with several, waits for an administrator's choice for good, even once exactly
// one device has its address; nothing is sent to it.
func TestUnboundDeviceIsBoundOnlyAtItsFirstResolution(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_later")}, changer); err != nil {
		t.Fatal(err)
	}
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_later": {Channel: phone("mobile_app_later"), State: platform.ChannelNoDevice},
	}}
	a.SetResolver(LegacyAdapter, r.resolve, nil)
	// An adapter that cannot tell is no resolution.
	r.mu.Lock()
	r.err = errors.New("registry unreadable")
	r.mu.Unlock()
	if _, err := a.List(ctx); err != nil || rawDevices(t, db) != u1+" mobile_app_later -" {
		t.Fatalf("stored %s, %v", rawDevices(t, db), err)
	}
	r.mu.Lock()
	r.err = nil
	r.mu.Unlock()
	if _, err := a.List(ctx); err != nil || rawDevices(t, db) != u1+" mobile_app_later ?" {
		t.Fatalf("no device: stored %s, %v", rawDevices(t, db), err)
	}
	// The phone appears.
	r.mu.Lock()
	r.status["mobile_app_later"] = platform.ChannelStatus{Channel: boundPhone("mobile_app_later", "dev-7"), State: platform.ChannelOK, Name: "Später"}
	r.mu.Unlock()
	list, err := a.List(ctx)
	if err != nil || rawDevices(t, db) != u1+" mobile_app_later ?" {
		t.Fatalf("phone later: stored %s, %v", rawDevices(t, db), err)
	}
	if got := shownOf(list); !slices.Equal(got, []shown{{phone("mobile_app_later"), platform.ChannelNeedsChoice, "Später", ""}}) {
		t.Errorf("listed %+v", got)
	}
	// Nothing is sent to it: the adapter sends only to a bound device, and a request
	// finds nobody to reach.
	n := newFakeNotifier()
	svc := New(Config{Approvers: a, Notifier: boundOnly{n}, MaxTimeout: time.Minute})
	if _, err := svc.Ask(ctx, request()); !errors.Is(err, ErrNoApprover) {
		t.Errorf("Ask = %v", err)
	}
	if n.count() != 0 {
		t.Errorf("%d sent", n.count())
	}
	// The administrator chooses it: stored with its binding, ok from then on.
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_later", "dev-7"), Critical: true}}}, changer); err != nil {
		t.Fatal(err)
	}
	if list, err := a.List(ctx); err != nil || rawDevices(t, db) != u1+" mobile_app_later dev-7" || list[0].Devices[0].State != platform.ChannelOK {
		t.Errorf("chosen: stored %s, %+v, %v", rawDevices(t, db), list, err)
	}
}

// Every combination of two devices, the UI and the administrator role: critical requests
// reach nobody whom ordinary ones do not reach, and are unknown only where ordinary ones
// are not none; the settings word their sentences by that.
func TestReachByOfCriticalNeverExceedsNormal(t *testing.T) {
	states := []platform.ChannelState{platform.ChannelOK, platform.ChannelMissing, platform.ChannelUnknown}
	seen := map[string]bool{}
	for i := range 1 << 5 * len(states) * len(states) {
		bit := func(n int) bool { return i>>n&1 == 1 }
		s := i >> 5
		ap := Approver{UserID: u1, UI: bit(0), UICritical: bit(0) && bit(1), Devices: []Device{
			{Channel: phone("mobile_app_a"), Critical: bit(2), State: states[s%len(states)]},
			{Channel: phone("mobile_app_b"), Critical: bit(3), State: states[s/len(states)]},
		}}
		normal, critical := ap.ReachBy(bit(4))
		seen[normal+"/"+critical] = true
	}
	want := []string{"none/none", "push/none", "push/push", "push/ui", "push/unknown", "ui/none", "ui/ui", "ui/unknown", "unknown/none", "unknown/unknown"}
	if got := slices.Sorted(maps.Keys(seen)); !slices.Equal(got, want) {
		t.Errorf("combinations %q, want %q", got, want)
	}
}

// A list whose caller goes away says nothing about the adapter: no warning then, and the
// next real failure is warned of; a failure warned of before stays so.
func TestListOfACallerGoneIsNoFailureOfTheAdapter(t *testing.T) {
	a, db := newApproversDB(t)
	if err := a.Put(context.Background(), Approver{UserID: u1, Devices: phones("mobile_app_a")}, changer); err != nil {
		t.Fatal(err)
	}
	stored := rawDevices(t, db)
	var logs lockedLog
	var answer func() ([]platform.ChannelStatus, error)
	a.SetResolver(LegacyAdapter, func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) { return answer() },
		slog.New(slog.NewTextHandler(&logs, nil)))
	warnings := func() int { return strings.Count(logs.String(), "level=WARN") }
	failed := func() ([]platform.ChannelStatus, error) { return nil, errors.New("registry unreadable") }
	gone := func(then func() ([]platform.ChannelStatus, error)) {
		t.Helper()
		ctx, cancel := context.WithCancel(context.Background())
		answer = func() ([]platform.ChannelStatus, error) { cancel(); return then() }
		list, err := a.List(ctx)
		if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || rawDevices(t, db) != stored {
			t.Errorf("caller gone: %+v, %v, stored %s", list, err, rawDevices(t, db))
		}
	}
	gone(func() ([]platform.ChannelStatus, error) { return nil, context.Canceled })
	gone(func() ([]platform.ChannelStatus, error) {
		return []platform.ChannelStatus{{Channel: boundPhone("mobile_app_a", "dev-1"), State: platform.ChannelOK}}, nil
	})
	if n := warnings(); n != 0 {
		t.Fatalf("%d warnings though only the callers went:\n%s", n, logs.String())
	}
	answer = failed
	if _, err := a.List(context.Background()); err != nil || warnings() != 1 {
		t.Fatalf("a real failure: %v, %d warnings:\n%s", err, warnings(), logs.String())
	}
	gone(func() ([]platform.ChannelStatus, error) { return nil, context.Canceled })
	answer = failed
	if _, err := a.List(context.Background()); err != nil || warnings() != 1 {
		t.Errorf("still failing: %v, %d warnings:\n%s", err, warnings(), logs.String())
	}
}

// A device whose address the adapter does not deliver to is warned of without a new one.
func TestChangedDeviceWithoutANewAddress(t *testing.T) {
	var logs lockedLog
	d := Device{Channel: boundPhone("mobile_app_a", "dev-1"), State: platform.ChannelChanged}
	log := slog.New(slog.NewTextHandler(&logs, nil))
	warnDevice(log, u1, &d, d.Channel)
	if out := logs.String(); !strings.Contains(out, "address=mobile_app_a") || strings.Contains(out, "new_address") {
		t.Errorf("log %s", out)
	}
	warnDevice(log, u1, &d, boundPhone("mobile_app_b", "dev-1"))
	if out := logs.String(); !strings.Contains(out, "new_address=mobile_app_b") {
		t.Errorf("log %s", out)
	}
}

// An adapter that does not answer in time is no answer: the devices are unknown, warned
// of once.
func TestListDoesNotWaitForAnAdapterForEver(t *testing.T) {
	a, _ := newApproversDB(t)
	a.resolveTimeout = 20 * time.Millisecond
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_a")}, changer); err != nil {
		t.Fatal(err)
	}
	var logs lockedLog
	a.SetResolver(LegacyAdapter, func(ctx context.Context, _ []platform.Channel) ([]platform.ChannelStatus, error) {
		<-ctx.Done()
		return nil, ctx.Err()
	}, slog.New(slog.NewTextHandler(&logs, nil)))
	start := time.Now()
	list, err := a.List(ctx)
	if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || time.Since(start) > 5*time.Second {
		t.Errorf("list %+v, %v after %v", list, err, time.Since(start))
	}
	if !strings.Contains(logs.String(), "level=WARN msg=\"approvers' devices not resolved:") {
		t.Errorf("log:\n%s", logs.String())
	}
}

// lockedLog is a log buffer for a logger used by several goroutines.
type lockedLog struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (l *lockedLog) Write(p []byte) (int, error) {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.Write(p)
}

func (l *lockedLog) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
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

// boundOnly is a notifier that, like the adapters, sends only to a bound channel.
type boundOnly struct{ n *fakeNotifier }

func (b boundOnly) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if ch.Binding == "" {
		return fmt.Errorf("%w: unbound", platform.ErrUnreachableChannel)
	}
	ch.Binding = ""
	return b.n.Send(ctx, ch, m)
}

// A device the adapter found not reaching its device is no push: a person with nothing
// else is reached in the UI or not at all, and one whom nothing else reaches than devices
// that could not be checked is unknown (never reachable). A device not checked (the command line) counts as before.
// Channels stays as stored: the adapter decides when it sends.
func TestReachCountsOnlyDevicesThatReach(t *testing.T) {
	with := func(ui bool, states ...platform.ChannelState) Approver {
		ap := Approver{UserID: u1, UI: ui, UICritical: ui}
		for i, st := range states {
			ap.Devices = append(ap.Devices, Device{Channel: phone(fmt.Sprintf("mobile_app_%d", i)), Critical: true, State: st})
		}
		return ap
	}
	for _, c := range []struct {
		ap   Approver
		want string
	}{
		{with(false, ""), ReachPush},
		{with(false, platform.ChannelOK), ReachPush},
		{with(false, platform.ChannelMissing, platform.ChannelOK), ReachPush},
		{with(false, platform.ChannelMissing), ReachNone},
		{with(false, platform.ChannelChanged, platform.ChannelNeedsChoice, platform.ChannelAmbiguous), ReachNone},
		{with(true, platform.ChannelNeedsChoice), ReachUI},
		{with(false, platform.ChannelUnknown), ReachUnknown},
		{with(false, platform.ChannelUnknown, platform.ChannelMissing), ReachUnknown},
		{with(true, platform.ChannelUnknown), ReachUI},
		{with(true, platform.ChannelUnknown, platform.ChannelMissing), ReachUI},
		{with(true, platform.ChannelUnknown, platform.ChannelOK), ReachPush},
		{with(false, platform.ChannelUnknown, platform.ChannelOK), ReachPush},
	} {
		normal, critical := c.ap.ReachBy(true)
		if normal != c.want || critical != c.want {
			t.Errorf("%+v: %s/%s, want %s", c.ap.Devices, normal, critical, c.want)
		}
		r := c.ap.Reach(true)
		if want := c.want == ReachPush || c.want == ReachUI; r.Normal != want || r.Critical != want {
			t.Errorf("%+v: Reach %+v", c.ap.Devices, r)
		}
		if got := c.ap.Channels(false, true); len(got.Devices) != len(c.ap.Devices) {
			t.Errorf("%+v: channels %+v", c.ap.Devices, got)
		}
	}
}

// A person's phone is bound once: a device whose first resolution finds the phone another
// device of the person is bound to waits for a choice. Another person may have the same
// phone.
func TestFirstResolutionDoesNotBindAPhoneTwice(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_alt", "dev-1")}, {Channel: phone("mobile_app_neu")}}}, changer); err != nil {
		t.Fatal(err)
	}
	if err := a.Put(ctx, Approver{UserID: u2, Devices: phones("mobile_app_neu")}, changer); err != nil {
		t.Fatal(err)
	}
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_alt": {Channel: boundPhone("mobile_app_neu", "dev-1"), State: platform.ChannelChanged},
		"mobile_app_neu": {Channel: boundPhone("mobile_app_neu", "dev-1"), State: platform.ChannelOK},
	}}
	a.SetResolver(LegacyAdapter, r.resolve, nil)
	if _, err := a.List(ctx); err != nil {
		t.Fatal(err)
	}
	if raw, want := rawDevices(t, db), u1+" mobile_app_alt dev-1; "+u1+" mobile_app_neu ?; "+u2+" mobile_app_neu dev-1"; raw != want {
		t.Errorf("stored %s\nwant   %s", raw, want)
	}
}

// A device waiting for a choice since an earlier run, and a bound one another device is
// in the way of, are warned of once each, with the registry ID in the way; a state the
// contract does not know is unknown.
func TestListWarnsOfEachDeviceThatDoesNotReach(t *testing.T) {
	a, _ := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: phone("mobile_app_wait"), NeedsChoice: true},
		{Channel: boundPhone("mobile_app_twin", "dev-1")}, {Channel: boundPhone("mobile_app_odd", "dev-2")}}}, changer); err != nil {
		t.Fatal(err)
	}
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_wait": {Channel: phone("mobile_app_wait"), State: platform.ChannelOK},
		"mobile_app_twin": {Channel: boundPhone("mobile_app_twin", "dev-1"), State: platform.ChannelAmbiguous, BlockedBy: "dev-3"},
		"mobile_app_odd":  {Channel: boundPhone("mobile_app_odd", "dev-2"), State: "bogus"},
	}}
	var logs lockedLog
	a.SetResolver(LegacyAdapter, r.resolve, slog.New(slog.NewTextHandler(&logs, nil)))
	for range 2 {
		list, err := a.List(ctx)
		if err != nil {
			t.Fatal(err)
		}
		if got := shownOf(list); !slices.Equal(got, []shown{{boundPhone("mobile_app_odd", "dev-2"), platform.ChannelUnknown, "", ""},
			{boundPhone("mobile_app_twin", "dev-1"), platform.ChannelAmbiguous, "", "dev-3"}, {phone("mobile_app_wait"), platform.ChannelNeedsChoice, "", ""}}) {
			t.Errorf("listed %+v", got)
		}
	}
	out := logs.String()
	for _, line := range []string{
		"level=WARN msg=\"approver's device waits for an administrator's choice\" approver=" + u1 + " adapter=hass address=mobile_app_wait\n",
		"level=WARN msg=\"approver's device not reachable\" approver=" + u1 + " adapter=hass address=mobile_app_twin binding=dev-1 state=ambiguous blocked_by=dev-3\n",
	} {
		if strings.Count(out, line) != 1 {
			t.Errorf("log lacks once %s:\n%s", line, out)
		}
	}
	if strings.Count(out, "level=WARN") != 2 {
		t.Errorf("log:\n%s", out)
	}
}

// What an adapter says of a device that does not reach is its raw text: the log and the
// settings show nothing hidden of it, and not all of a text without an end.
func TestWarningsShowNoRawTextOfTheAdapter(t *testing.T) {
	a, _ := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_old", "dev-1")},
		{Channel: boundPhone("mobile_app_twin", "dev-2")}}}, changer); err != nil {
		t.Fatal(err)
	}
	raw := "dev\u202e-3\n" + strings.Repeat("x", 2*platform.MaxAddressLength)
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_old":  {Channel: boundPhone(raw, "dev-1"), State: platform.ChannelChanged},
		"mobile_app_twin": {Channel: boundPhone("mobile_app_twin", "dev-2"), State: platform.ChannelAmbiguous, BlockedBy: raw},
	}}
	var logs lockedLog
	a.SetResolver(LegacyAdapter, r.resolve, slog.New(slog.NewJSONHandler(&logs, nil)))
	list, err := a.List(ctx)
	if err != nil {
		t.Fatal(err)
	}
	out := logs.String() + fmt.Sprint(shownOf(list))
	if n := strings.Count(out, "dev-3 xxx"); n != 3 { // both warnings, and the settings
		t.Errorf("the device in the way or the new address is named %d times, want 3: %s", n, out)
	}
	if strings.Contains(out, "\u202e") || strings.Contains(out, strings.Repeat("x", platform.MaxAddressLength)) {
		t.Errorf("raw text of the adapter: %s", out)
	}
}

// What a first resolution found is stored only if nobody changed the device meanwhile:
// another list that stored first is no warning (debug), and the device has what that one
// stored; a database that refuses is, and the device is unknown until the next list.
func TestFirstResolutionStoresOnlyAnUnchangedDevice(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_one", "mobile_app_none")}, changer); err != nil {
		t.Fatal(err)
	}
	var meanwhile string
	r := &resolver{status: map[string]platform.ChannelStatus{
		"mobile_app_one":  {Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK},
		"mobile_app_none": {Channel: phone("mobile_app_none"), State: platform.ChannelNoDevice},
	}}
	var logs lockedLog
	a.SetResolver(LegacyAdapter, func(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
		if meanwhile != "" {
			if _, err := db.Exec(meanwhile); err != nil {
				t.Fatal(err)
			}
		}
		return r.resolve(ctx, chs)
	}, slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug})))
	// Another list stored both first.
	meanwhile = `UPDATE approver_devices SET binding = 'dev-9'`
	list, err := a.List(ctx)
	if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || list[0].Devices[1].State != platform.ChannelUnknown {
		t.Errorf("changed meanwhile: %+v, %v", list, err)
	}
	for i, d := range list[0].Devices { // bound to a phone nobody asked about here
		if d.Channel.Binding != "dev-9" || d.NeedsChoice {
			t.Errorf("device %d: %+v", i, d)
		}
	}
	if out := logs.String(); strings.Count(out, "level=DEBUG") != 2 || strings.Contains(out, "level=WARN") || !strings.Contains(out, "changed meanwhile") {
		t.Errorf("log:\n%s", out)
	}
	// The database refuses.
	if _, err := db.Exec(`UPDATE approver_devices SET binding = NULL`); err != nil {
		t.Fatal(err)
	}
	meanwhile = `CREATE TRIGGER IF NOT EXISTS refuse BEFORE UPDATE ON approver_devices BEGIN SELECT RAISE(ABORT, 'refused'); END`
	list, err = a.List(ctx)
	if err != nil || list[0].Devices[0].State != platform.ChannelUnknown || list[0].Devices[1].State != platform.ChannelUnknown {
		t.Errorf("refused: %+v, %v", list, err)
	}
	if out := logs.String(); !strings.Contains(out, "level=WARN msg=\"approver's device not bound\"") ||
		!strings.Contains(out, "level=WARN msg=\"approver's device not marked as waiting for a choice\"") {
		t.Errorf("log:\n%s", out)
	}
	if raw := rawDevices(t, db); raw != u1+" mobile_app_none -; "+u1+" mobile_app_one -" {
		t.Errorf("stored %s", raw)
	}
}

// BindNotified leaves the journal's devices as they are when the approvers cannot be
// read, and those of someone who is no approver (any more).
func TestBindNotifiedWithoutApprovers(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := context.Background()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: boundPhone("mobile_app_one", "dev-1")}}}, changer); err != nil {
		t.Fatal(err)
	}
	in := []Notified{{UserID: u2, Channel: phone("mobile_app_one")}, {UserID: u1, Channel: phone("mobile_app_one")}}
	if got, err := a.BindNotified(ctx, in); err != nil || !slices.Equal(got, []Notified{in[0], {UserID: u1, Channel: boundPhone("mobile_app_one", "dev-1")}}) {
		t.Errorf("bound %+v, %v", got, err)
	}
	_ = db.Close()
	if got, err := a.BindNotified(ctx, in); err == nil || !slices.Equal(got, in) {
		t.Errorf("unreadable: %+v, %v", got, err)
	}
}

// Two lists at the same time during the first resolution: whichever stores second has
// what the first stored, the binding (its device is ok, not left without a phone) or the
// need of a choice.
func TestListsAtTheSameTimeEndWithWhatIsStored(t *testing.T) {
	for name, tc := range map[string]struct {
		found     platform.ChannelStatus
		meanwhile string
		want      Device
	}{
		"the same phone": {platform.ChannelStatus{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK, Name: "One"},
			`UPDATE approver_devices SET binding = 'dev-1'`, Device{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK, Name: "One"}},
		"a choice needed, a phone here": {platform.ChannelStatus{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK},
			`UPDATE approver_devices SET needs_choice = 1`, Device{Channel: phone("mobile_app_one"), State: platform.ChannelNeedsChoice, NeedsChoice: true}},
		"a phone, none here": {platform.ChannelStatus{Channel: phone("mobile_app_one"), State: platform.ChannelNoDevice},
			`UPDATE approver_devices SET binding = 'dev-1'`, Device{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelUnknown}},
		"removed": {platform.ChannelStatus{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK},
			`DELETE FROM approver_devices`, Device{Channel: phone("mobile_app_one"), State: platform.ChannelUnknown}},
	} {
		t.Run(name, func(t *testing.T) {
			a, db := newApproversDB(t)
			if err := a.Put(t.Context(), Approver{UserID: u1, Devices: phones("mobile_app_one")}, changer); err != nil {
				t.Fatal(err)
			}
			tc.want.Critical = phones("mobile_app_one")[0].Critical
			var logs lockedLog
			a.SetResolver(LegacyAdapter, func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
				_, err := db.Exec(tc.meanwhile)
				return []platform.ChannelStatus{tc.found}, err
			}, slog.New(slog.NewTextHandler(&logs, nil)))
			list, err := a.List(t.Context())
			if err != nil || len(list) != 1 || list[0].Devices[0] != tc.want {
				t.Errorf("list %+v, %v; want %+v", list, err, tc.want)
			}
			if out := logs.String(); out != "" {
				t.Errorf("log:\n%s", out)
			}
		})
	}
	// For real: all of them see the binding.
	a, _ := newApproversDB(t)
	if err := a.Put(t.Context(), Approver{UserID: u1, Devices: phones("mobile_app_one")}, changer); err != nil {
		t.Fatal(err)
	}
	const lists = 8
	var asked sync.WaitGroup
	asked.Add(lists)
	a.SetResolver(LegacyAdapter, func(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
		asked.Done()
		asked.Wait() // everyone read the device without a binding
		return []platform.ChannelStatus{{Channel: boundPhone("mobile_app_one", "dev-1"), State: platform.ChannelOK}}, nil
	}, nil)
	var wg sync.WaitGroup
	for range lists {
		wg.Go(func() {
			l, err := a.List(t.Context())
			if err != nil || l[0].Devices[0].Channel.Binding != "dev-1" || l[0].Devices[0].State != platform.ChannelOK {
				t.Errorf("%+v, %v", l, err)
			}
		})
	}
	wg.Wait()
}

// A device Kept by a change stays as it is stored when the change is, though it was bound
// or marked after the change was read (which changes no version); only Critical changes.
// One stored no longer means the approvers changed.
func TestPutKeepsADeviceAsStored(t *testing.T) {
	a, db := newApproversDB(t)
	ctx := t.Context()
	if err := a.Put(ctx, Approver{UserID: u1, Devices: phones("mobile_app_one", "mobile_app_two")}, changer); err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec(`UPDATE approver_devices SET binding = 'dev-1' WHERE address = 'mobile_app_one'; UPDATE approver_devices SET needs_choice = 1 WHERE address = 'mobile_app_two'`); err != nil {
		t.Fatal(err)
	}
	keep := []Device{{Channel: phone("mobile_app_one"), Kept: true}, {Channel: phone("mobile_app_two"), Critical: true, Kept: true}}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: keep}, changer); err != nil {
		t.Fatal(err)
	}
	list, err := a.List(ctx)
	if want := []Device{{Channel: boundPhone("mobile_app_one", "dev-1")}, {Channel: phone("mobile_app_two"), Critical: true, NeedsChoice: true}}; err != nil || !slices.Equal(list[0].Devices, want) {
		t.Errorf("kept %+v, %v", list[0].Devices, err)
	}
	if keep[0].Channel.Binding != "" {
		t.Error("the caller's devices changed")
	}
	// The kept device's phone chosen for another one too: once per person.
	twice := []Device{keep[0], {Channel: boundPhone("mobile_app_three", "dev-1")}}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: twice}, changer); !errors.Is(err, ErrInvalidApprover) {
		t.Errorf("one phone twice: %v", err)
	}
	if err := a.Put(ctx, Approver{UserID: u1, Devices: []Device{{Channel: phone("mobile_app_gone"), Kept: true}}}, changer); !errors.Is(err, ErrApproversChanged) {
		t.Errorf("stored no longer: %v", err)
	}
}

// What a list found is not stored once its caller is gone, whatever the database says then:
// no failure either. A list that ran out of time is one.
func TestNothingStoredForACallerGoneIsNoFailure(t *testing.T) {
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	late, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	for name, tc := range map[string]struct {
		ctx  context.Context
		want string
	}{"gone": {gone, "level=DEBUG"}, "late": {late, "level=WARN"}, "there": {context.Background(), "level=WARN"}} {
		var logs lockedLog
		log := slog.New(slog.NewTextHandler(&logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
		storeFailed(tc.ctx, log, "approver's device not bound", u1, phone("mobile_app_a"), sql.ErrTxDone)
		if !strings.Contains(logs.String(), tc.want) {
			t.Errorf("%s: %s", name, logs.String())
		}
	}
}
