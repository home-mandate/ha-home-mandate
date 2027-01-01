// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"bytes"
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

// oldDerive is the derivation with a known mistake (a generated quote between a digit
// and a comma kept the comma): the safety net must hold without the port being right.
func oldDerive(name string) string {
	s := serviceOfName(name)
	if strings.Contains(name, "1\u2019,0") {
		return strings.Replace(s, "10", "1_0", 1)
	}
	return s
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
	for name, derive := range map[string]func(string) string{"port": serviceOfName, "port with the old mistake": oldDerive} {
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

// Two names that give the same service are in each other's way however they are written:
// with a character that separates or drops out beside an ampersand, or made of combining
// marks only. A name that gives another service is in nobody's way, whatever characters
// it has.
func TestNamesOfOneServiceAreAmbiguousOthersAreNot(t *testing.T) {
	for _, tc := range []struct {
		name, other string
		same        bool
	}{
		{"Pixel 9", "Pixel 9 &\ufffd", true},
		{"Pixel 9", "Pixel 9 &\u2028", true},
		{"Pixel 9", "Pixel\u20299;", true},
		{"Tim", "\u036d\u0365\u036b", true},
		{"aa", "\u0363\u0363", true},
		{"Pixel 9", "\ufffde\ufffd", false}, // mobile_app_e
		{"e", "\ufffde\ufffd", true},
		{"Pixel 9", "\ufffd", false},
		{"Pixel 9", "&\ufffd;", false},
		{"Pixel 9", "\ufffd Pixel", false},
		{"Pixel 9", "", false},
	} {
		s := serviceOfName(tc.name)
		// Home Assistant offers the services of both.
		v := newPhoneView(phoneReading{devices: []Device{app(Device{ID: "dev-one", Name: tc.name}), app(Device{ID: "dev-two", Name: tc.other})},
			services: []string{s, serviceOfName(tc.other)}})
		want := platform.ChannelStatus{Channel: bound(s, "dev-one"), State: platform.ChannelOK, Name: tc.name}
		if tc.same {
			want.State, want.BlockedBy = platform.ChannelAmbiguous, "dev-two"
		}
		if st := v.status(bound(s, "dev-one")); st != want {
			t.Errorf("%q beside %q: %+v, want %+v", tc.name, tc.other, st, want)
		}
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
	b := newPhoneBook(func(context.Context) (phoneReading, error) {
		if reads.Add(1) == 1 {
			<-release
		}
		return phoneReading{}, nil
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

// While Home Assistant starts its registry is complete, its notify services are not:
// every unbound channel is unknown, and so is a bound phone whose service is not offered
// yet or whose service another phone's, not offered yet, may be; a phone that is there with
// its service is ok, and what the registry alone tells is told.
func TestStatusWhileHomeAssistantStarts(t *testing.T) {
	r := phoneReading{starting: true, services: []string{"mobile_app_pixel_9", "mobile_app_pixel_10", "mobile_app_twin"}, devices: []Device{
		app(Device{ID: "dev-pixel", Name: "Pixel 9"}), app(Device{ID: "dev-late", Name: "Late"}),
		app(Device{ID: "dev-ten", Name: "Pixel 10"}), app(Device{ID: "dev-ten-2", Name: "Pixel 1 0"}),
		app(Device{ID: "dev-t1", Name: "Twin"}), app(Device{ID: "dev-t2", Name: "twin"})}}
	for _, tc := range []struct {
		ch                platform.Channel
		starting, started platform.ChannelState
	}{
		{bound("mobile_app_pixel_9", "dev-pixel"), platform.ChannelOK, platform.ChannelOK},
		{bound("mobile_app_late", "dev-late"), platform.ChannelUnknown, platform.ChannelUnsupported},
		{bound("mobile_app_pixel_10", "dev-ten"), platform.ChannelUnknown, platform.ChannelAmbiguous},
		{bound("mobile_app_twin", "dev-t1"), platform.ChannelAmbiguous, platform.ChannelAmbiguous},
		{bound("mobile_app_old", "dev-late"), platform.ChannelChanged, platform.ChannelChanged},
		{bound("mobile_app_late", "dev-gone"), platform.ChannelMissing, platform.ChannelMissing},
		{phoneOf("mobile_app_pixel_9"), platform.ChannelUnknown, platform.ChannelOK},
		{phoneOf("mobile_app_late"), platform.ChannelUnknown, platform.ChannelUnsupported},
		{phoneOf("mobile_app_none"), platform.ChannelUnknown, platform.ChannelNoDevice},
		{phoneOf("mobile_app_twin"), platform.ChannelUnknown, platform.ChannelAmbiguous},
	} {
		r.starting = true
		if st := newPhoneView(r).status(tc.ch); st.State != tc.starting || st.State == platform.ChannelUnknown && (st.Channel != tc.ch || st.BlockedBy != "") {
			t.Errorf("starting: %+v = %+v, want %s", tc.ch, st, tc.starting)
		}
		r.starting = false
		if st := newPhoneView(r).status(tc.ch); st.State != tc.started {
			t.Errorf("started: %+v = %+v, want %s", tc.ch, st, tc.started)
		}
	}
}

// Whether Home Assistant is starting is asked before the services are read, and a
// configuration that cannot be read makes no view.
func TestReadPhonesAsksForTheStartFirst(t *testing.T) {
	h := newPhoneHousehold()
	h.state = "STARTING"
	r, err := readPhones(h)(context.Background())
	if err != nil || !r.starting || strings.Join(h.calls, " ") != "config devices services" {
		t.Errorf("%v %v %v", r.starting, h.calls, err)
	}
	h.state = "RUNNING"
	if r, err = readPhones(h)(context.Background()); err != nil || r.starting {
		t.Errorf("running: %v, %v", r.starting, err)
	}
	h.err = map[string]error{"config": errors.New("no answer")}
	if got, err := NewPhones(h).Resolve(context.Background(), []platform.Channel{phoneOf("mobile_app_pixel_9")}); err == nil || got != nil {
		t.Errorf("no configuration: %+v, %v", got, err)
	}
}

// onChange is told again while Home Assistant starts, a while apart, and after a read that
// failed on a connection, until a read finds it started; without a connection the next one
// tells.
func TestPhonesAreLookedAtAgainOnceStarted(t *testing.T) {
	var mu sync.Mutex
	state, failure := "STARTING", error(nil)
	reads := 0
	set := func(s string, err error) {
		mu.Lock()
		defer mu.Unlock()
		state, failure = s, err
	}
	count := func() int {
		mu.Lock()
		defer mu.Unlock()
		return reads
	}
	b := newPhoneBook(func(context.Context) (phoneReading, error) {
		mu.Lock()
		defer mu.Unlock()
		reads++
		return phoneReading{starting: state == "STARTING"}, failure
	})
	if b.unsettledTTL != phoneUnsettledTTL || b.retry != phoneBookTTL {
		t.Errorf("waits %s, %s", b.unsettledTTL, b.retry)
	}
	b.unsettledTTL, b.retry = 40*time.Millisecond, 40*time.Millisecond
	b.onChange = func() { go func() { _, _ = b.current(context.Background()) }() }
	quiet := func(what string) {
		t.Helper()
		before := count()
		time.Sleep(200 * time.Millisecond)
		if n := count(); n != before {
			t.Errorf("%s: %d more reads", what, n-before)
		}
	}
	begin := time.Now()
	b.invalidate()
	eventually(t, "looked at while starting", func() bool { return count() >= 3 })
	if d := time.Since(begin); d < 70*time.Millisecond {
		t.Errorf("three reads within %s", d)
	}
	set("RUNNING", errors.New("no answer"))
	failed := count()
	eventually(t, "looked at after a failed read", func() bool { return count() >= failed+3 })
	set("RUNNING", nil)
	eventually(t, "started", func() bool {
		b.mu.Lock()
		defer b.mu.Unlock()
		return b.view != nil && !b.view.starting
	})
	quiet("started")
	set("RUNNING", ErrDisconnected)
	b.invalidate()
	time.Sleep(20 * time.Millisecond)
	quiet("disconnected")
}

// After a change whose read misses a phone's service the phones are looked at a few times
// more, ever later: Home Assistant registers the service of a new name only after the name.
// A phone that never gets one makes no further look, until the next change.
func TestPhonesAreLookedAtAgainForAServiceNotOfferedYet(t *testing.T) {
	var reads atomic.Int32
	b := newPhoneBook(func(context.Context) (phoneReading, error) {
		reads.Add(1)
		return phoneReading{devices: []Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"})}}, nil
	})
	b.unsettledTTL = 20 * time.Millisecond
	b.onChange = func() { go func() { _, _ = b.current(context.Background()) }() }
	const perChange = 1 + phoneLooksAfterChange
	for i := range int32(2) {
		begin := time.Now()
		b.invalidate()
		eventually(t, "looked at a few times more", func() bool { return reads.Load() == perChange*(i+1) })
		if d := time.Since(begin); d < 15*b.unsettledTTL { // 1 + 2 + 4 + 8
			t.Errorf("all looks within %s", d)
		}
		time.Sleep(20 * b.unsettledTTL)
		if n := reads.Load(); n != perChange*(i+1) {
			t.Fatalf("%d reads after %d changes", n, i+1)
		}
	}
}

// A read for someone else, e.g. before a message, does not take the place of the next look:
// only onChange makes the settings learn of a service that is there now. The end of the
// connection ends the looks.
func TestTheNextLookForAServiceStaysUntilItOrTheEndOfTheConnection(t *testing.T) {
	phones := []Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"})}
	missing := phoneReading{devices: phones}
	for name, tc := range map[string]struct {
		then phoneReading
		err  error
		told int32
	}{
		"the service is there": {phoneReading{devices: phones, services: []string{"mobile_app_pixel_9"}}, nil, 2},
		"still missing":        {missing, nil, 2},
		"disconnected":         {phoneReading{}, ErrDisconnected, 1},
	} {
		t.Run(name, func(t *testing.T) {
			r, failure, now := missing, error(nil), time.Unix(1000, 0)
			b := newPhoneBook(func(context.Context) (phoneReading, error) { return r, failure })
			b.now = func() time.Time { return now }
			b.unsettledTTL = 200 * time.Millisecond
			var told atomic.Int32
			b.onChange = func() { told.Add(1) }
			b.invalidate()
			_, _ = b.current(context.Background())
			r, failure, now = tc.then, tc.err, now.Add(phoneBookTTL)
			_, _ = b.current(context.Background()) // someone else's
			if tc.told > 1 {
				eventually(t, "told of the next look", func() bool { return told.Load() == tc.told })
			}
			time.Sleep(2 * b.unsettledTTL)
			if n := told.Load(); n != tc.told {
				t.Errorf("told %d times, want %d", n, tc.told)
			}
		})
	}
}

// The end of the connection ends the looks also if nobody reads the phones after it.
func TestTheEndOfTheConnectionEndsTheLooks(t *testing.T) {
	r := phoneReading{devices: []Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"})}}
	b := newPhoneBook(func(context.Context) (phoneReading, error) { return r, nil })
	b.unsettledTTL = 100 * time.Millisecond
	var told atomic.Int32
	b.onChange = func() { told.Add(1) }
	b.invalidate()
	_, _ = b.current(context.Background())
	b.lost()
	time.Sleep(3 * b.unsettledTTL)
	if n := told.Load(); n != 2 { // of the change and of the loss
		t.Errorf("told %d times, want 2", n)
	}
}

// A view that may miss a service is kept only a short time: registering one fires no event
// of the registry.
func TestViewWithoutAServiceIsReadAgainSoon(t *testing.T) {
	phones := []Device{app(Device{ID: "dev-pixel", Name: "Pixel 9"})}
	for name, tc := range map[string]struct {
		r    phoneReading
		want time.Duration
	}{
		"complete":    {phoneReading{devices: phones, services: []string{"mobile_app_pixel_9"}}, phoneBookTTL},
		"not offered": {phoneReading{devices: phones}, phoneUnsettledTTL},
		"starting":    {phoneReading{devices: phones, services: []string{"mobile_app_pixel_9"}, starting: true}, phoneUnsettledTTL},
	} {
		reads := 0
		now := time.Unix(1000, 0)
		b := newPhoneBook(func(context.Context) (phoneReading, error) { reads++; return tc.r, nil })
		b.now = func() time.Time { return now }
		_, _ = b.current(context.Background())
		now = now.Add(tc.want - time.Millisecond)
		_, _ = b.current(context.Background())
		if reads != 1 {
			t.Errorf("%s: read again before %s", name, tc.want)
		}
		now = now.Add(time.Millisecond)
		_, _ = b.current(context.Background())
		if reads != 2 {
			t.Errorf("%s: %d reads after %s", name, reads, tc.want)
		}
	}
}

// No caller gets a view older than a change: while changes keep coming it is read again,
// ever slower, and if they do not end in time there is none.
func TestPhoneBookNeverGivesAViewOlderThanAChange(t *testing.T) {
	changes := 3
	reads := 0
	var b *phoneBook
	b = newPhoneBook(func(ctx context.Context) (phoneReading, error) {
		reads++
		if err := ctx.Err(); err != nil {
			return phoneReading{}, err
		}
		if reads <= changes {
			b.invalidate()
		}
		return phoneReading{devices: []Device{app(Device{ID: string(rune('0' + reads))})}}, nil
	})
	begin := time.Now()
	v, err := b.current(context.Background())
	if err != nil || reads != 4 || len(v.byID) != 1 || v.byID["4"].ID == "" {
		t.Errorf("view %+v, %v after %d reads", v, err, reads)
	}
	if d := time.Since(begin); d < 3*phoneChangeWait {
		t.Errorf("four reads within %s", d)
	}
	// Changes without an end.
	reads, changes = 0, 1<<30
	b.invalidate()
	ctx, cancel := context.WithTimeout(context.Background(), 300*time.Millisecond)
	defer cancel()
	call := &phoneCall{done: make(chan struct{})}
	b.load(ctx, call)
	if call.view != nil || !errors.Is(call.err, errPhonesChanging) || reads > 6 {
		t.Errorf("endless changes: %+v, %v after %d reads", call.view, call.err, reads)
	}
	if b.view != nil {
		t.Error("a view older than a change kept")
	}
}

// Push refuses a phone it cannot check with ErrUncheckedChannel, which says nothing about
// the phone; one that is not reachable for certain without it. During the start it sends
// to a phone that has its service already.
func TestPushTellsUncheckedFromUnreachable(t *testing.T) {
	f := newFakeHA(t)
	f.handle("call_service", func(fakeMsg) (any, *CommandError) { return map[string]any{}, nil })
	reg := withRegistry(f)
	c, _ := startClient(t, testConfig(f.url()))
	waitReady(t, c)
	clear := func(ch platform.Channel) error {
		c.phones.invalidate()
		return c.Push().Clear(context.Background(), ch, "hm_request_1")
	}
	unchecked := func(what string) {
		t.Helper()
		if err := clear(phone()); !errors.Is(err, platform.ErrUncheckedChannel) || !errors.Is(err, platform.ErrUnreachableChannel) {
			t.Errorf("%s: %v", what, err)
		}
	}
	reg.change(func(r *registry) { r.state, r.late = "STARTING", true })
	unchecked("service not offered yet")
	reg.change(func(r *registry) { r.late = false })
	if err := clear(phone()); err != nil {
		t.Errorf("offered during the start: %v", err)
	}
	reg.change(func(r *registry) { r.state, r.noConfig = "", true })
	unchecked("no configuration")
	reg.change(func(r *registry) { r.noConfig = false })
	if err := clear(bound("mobile_app_pixel_9", "dev-gone")); !errors.Is(err, platform.ErrUnreachableChannel) || errors.Is(err, platform.ErrUncheckedChannel) {
		t.Errorf("missing: %v", err)
	}
	c.disconnected()
	unchecked("disconnected")
}

// A message nobody waits for any more says nothing about the phone or the registry.
func TestPushOfACallerGoneIsNoFailure(t *testing.T) {
	var logs bytes.Buffer
	cfg := testConfig("ws://127.0.0.1:1/api/websocket")
	cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	c, err := New(cfg) // never connected: the registry cannot be read
	if err != nil {
		t.Fatal(err)
	}
	const says = "the device registry cannot be read"
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	if err := c.Push().Clear(gone, phone(), "hm_request_1"); !errors.Is(err, platform.ErrUncheckedChannel) || strings.Contains(logs.String(), says) {
		t.Errorf("caller gone: %v, log %s", err, logs.String())
	}
	if err := c.Push().Clear(context.Background(), phone(), "hm_request_1"); !errors.Is(err, platform.ErrUncheckedChannel) || !strings.Contains(logs.String(), says) {
		t.Errorf("caller there: %v, log %s", err, logs.String())
	}
}
