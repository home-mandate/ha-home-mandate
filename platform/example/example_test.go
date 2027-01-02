// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"context"
	"errors"
	"log/slog"
	"maps"
	"math"
	"slices"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// What platform/adaptertest cannot see (its package comment) every adapter tests itself.

// host keeps what the adapter reports.
type host struct {
	platform.Host // what the example never calls

	mu        sync.Mutex
	status    []platform.Status
	homes     []platform.Home
	snapshots []platform.Snapshot
	at        []time.Time // when each of snapshots came
	updates   []platform.StateUpdate
	rejected  []platform.Rejection
}

func (h *host) Status(s platform.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.status = append(h.status, s)
}

func (h *host) Home(f platform.Home) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.homes = append(h.homes, f)
}

func (h *host) Account(platform.Account) {}

func (h *host) Directory(s platform.Snapshot) platform.Ack {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.snapshots, h.at = append(h.snapshots, s), append(h.at, time.Now())
	return platform.Ack{Rejected: h.rejected}
}

func (h *host) States(u platform.StateUpdate) platform.Ack {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.updates = append(h.updates, u)
	return platform.Ack{}
}

// runs starts the adapter of b in a bubble of synctest and waits until it has nothing to do.
func runs(t *testing.T, b *Bus) (*Adapter, *host) {
	t.Helper()
	a, h := New(b, password, slog.New(slog.DiscardHandler)), &host{}
	ctx, cancel := context.WithCancel(t.Context())
	ended := make(chan error, 1)
	go func() { ended <- a.Run(ctx, h) }()
	t.Cleanup(func() {
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Errorf("Run: %v", err)
		}
	})
	synctest.Wait()
	return a, h
}

func TestTheDirectoryIsComplete(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		b.setup.devices = append(b.setup.devices, device{address: "1/1/3", serial: "new-0001", name: "Something", place: "ground", reachable: true})
		_, h := runs(t, b)
		if len(h.snapshots) != 1 || len(h.homes) != 1 {
			t.Fatalf("%d directories and %d households, want one of each", len(h.snapshots), len(h.homes))
		}
		got, left, err := platform.Check(h.snapshots[0], known)
		if err != nil || len(left) > 0 {
			t.Fatalf("the directory: %v, left out %v", err, left)
		}
		categories := map[string]string{}
		for _, r := range got.Resources {
			categories[r.ID] = r.Category
			if r.ID == Lamp && !slices.Equal(r.Areas, []string{"ground", "hall"}) {
				t.Errorf("the areas of the lamp: %v, want the hall and the floor above it", r.Areas)
			}
		}
		if want := map[string]string{Lamp: "light", Thermo: "sensor", "1/1/3": "other"}; !maps.Equal(categories, want) {
			t.Errorf("categories %v, want %v", categories, want)
		}
	})
}

// The core neither decides nor reads on a directory that is too old, also if nothing ever
// changed.
func TestTheDirectoryIsNeverTooOld(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		_, h := runs(t, NewBus(password))
		time.Sleep(3 * platform.MaxDirectoryAge)
		synctest.Wait()
		if len(h.snapshots) < 4 {
			t.Fatalf("%d directories", len(h.snapshots))
		}
		for i := 1; i < len(h.at); i++ {
			if age := h.at[i].Sub(h.snapshots[i-1].Started); age >= platform.MaxDirectoryAge {
				t.Errorf("a directory was %v old before the next came", age)
			}
		}
	})
}

// A device the bus no longer reaches is one whose state nobody knows.
func TestADeviceOutOfReach(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		a, h := runs(t, b)
		b.SetReachable(Lamp, false)
		synctest.Wait()
		if len(h.updates) != 1 || len(h.updates[0].States) != 1 {
			t.Fatalf("updates: %+v, want the lamp alone", h.updates)
		}
		got := h.updates[0].States[0]
		if got.ID != Lamp || got.Available || len(got.Readings) != 1 || got.Readings["state"].Quality != platform.QualityUnknown {
			t.Errorf("the lamp: %+v", got)
		}
		r := a.Execute(t.Context(), command("turn_on", nil))
		if r.Outcome != platform.OutcomeRefusedByPlatform {
			t.Errorf("a command for it: %+v", r)
		}
	})
}

// A device that took the address of another is not the one a command was decided for.
func TestAnAddressUsedAgain(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		a, h := runs(t, b)
		b.change(setupChanged, func() { b.find(Lamp).serial = "dimmer-0002" })
		synctest.Wait()
		if r := a.Execute(t.Context(), command("turn_on", nil)); r.Outcome != platform.OutcomeRefusedByAdapter || b.written() != 0 {
			t.Errorf("%+v after %d writes", r, b.written())
		}
		if n := len(h.snapshots); n != 2 || h.snapshots[1].Rev <= h.snapshots[0].Rev {
			t.Errorf("%d directories, want a second one with a higher Rev", n)
		}
	})
}

// From an event until the directory was read again the adapter does not know which device
// has an address: nothing is sent.
func TestNoCommandWhileTheDirectoryIsRead(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		a, _ := runs(t, b)
		release := b.hold(&b.silent)
		b.change(setupChanged, func() { b.find(Lamp).serial = "dimmer-0002" })
		synctest.Wait()
		if r := a.Execute(t.Context(), command("turn_on", nil)); r.Outcome != platform.OutcomeNotSent || b.written() != 0 {
			t.Errorf("%+v after %d writes", r, b.written())
		}
		release()
	})
}

// A bus that stops answering is taken for lost; the next connection reads everything.
func TestASilentBus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		_, h := runs(t, b)
		b.hold(&b.silent)
		b.SetReachable(Lamp, false)
		time.Sleep(readTime + retry/2)
		synctest.Wait()
		if last := h.status[len(h.status)-1]; last.Connected {
			t.Errorf("status %+v", last)
		}
	})
}

// So many events that the adapter does not keep up with them end the connection: nothing
// is lost without a word.
func TestAFullLine(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		a, h := runs(t, b)
		a.mu.Lock() // the reading goroutine stops at the first event
		for range cap(b.line.in) + 2 {
			b.change(setupChanged, func() {})
		}
		a.mu.Unlock()
		time.Sleep(2 * retry)
		synctest.Wait()
		lost := slices.IndexFunc(h.status, func(s platform.Status) bool { return !s.Connected })
		if last := h.status[len(h.status)-1]; lost < 0 || !last.Connected || last.Missed <= h.status[0].Missed {
			t.Errorf("statuses %+v, want a second connection", h.status)
		}
	})
}

func TestARefusedPasswordEndsTheAdapter(t *testing.T) {
	a := New(NewBus("another"), password, slog.New(slog.DiscardHandler))
	if err := a.Run(t.Context(), &host{}); !errors.Is(err, platform.ErrCredentialsRefused) {
		t.Errorf("Run: %v", err)
	}
}

func command(action string, params map[string]platform.Value) platform.Command {
	return platform.Command{ID: "c", Target: platform.Target{ID: Lamp, Identity: LampSerial, Category: "light"}, Action: action, Params: params,
		Deadline: time.Now().Add(time.Minute)}
}

// Commands and states mean on the bus what they mean in the vocabulary.
func TestLevels(t *testing.T) {
	percent := func(n float64) map[string]platform.Value {
		return map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: n}}
	}
	lamp, thermo := device{kind: dimmer, reachable: true}, device{kind: thermometer, level: 215, reachable: true}
	for _, tc := range []struct {
		device device
		action string
		params map[string]platform.Value
		want   int // -1: refused
	}{
		{lamp, "turn_on", nil, 255}, {lamp, "turn_off", nil, 0}, {lamp, "turn_on", percent(40), -1}, {lamp, "turn_off", percent(0), -1},
		{lamp, "set", percent(0), 0}, {lamp, "set", percent(40), 102}, {lamp, "set", percent(100), 255},
		{lamp, "set", percent(101), -1}, {lamp, "set", percent(-1), -1}, {lamp, "set", percent(0.5), -1}, {lamp, "set", nil, -1},
		{lamp, "set", map[string]platform.Value{"hue": {Kind: platform.KindNumber, Number: 1}}, -1}, {lamp, "toggle", nil, -1},
		{thermo, "turn_on", nil, -1},
	} {
		got, ok := levelOf(tc.device, command(tc.action, tc.params))
		if !ok {
			got = -1
		}
		if got != tc.want {
			t.Errorf("%s %v: %d, want %d", tc.action, tc.params, got, tc.want)
		}
	}
	for n := range 101 {
		level, _ := levelOf(lamp, command("set", percent(float64(n))))
		back := stateOf(device{kind: dimmer, reachable: true, level: level}).Readings["brightness"].Value.Number
		if math.Round(back) != float64(n) {
			t.Errorf("%d %% is reported as %v", n, back)
		}
	}
	if r := stateOf(thermo).Readings["state"]; r.Value.Text != "21.5" || r.Unit != "°C" {
		t.Errorf("the thermometer: %+v", r)
	}
}

func TestPeople(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		b := NewBus(password)
		b.users = append(b.users, user{id: "old", name: "Old", admin: true})
		a, _ := runs(t, b)
		persons, err := a.Persons(t.Context())
		if err != nil || len(persons) != 3 {
			t.Fatalf("%v, %v", persons, err)
		}
		for _, p := range persons {
			if err := platform.CheckPerson(p); err != nil {
				t.Errorf("%+v: %v", p, err)
			}
			if p.Admin != (p.Subject == Resident) {
				t.Errorf("%+v", p)
			}
		}
		household, err := a.HouseholdPersons(t.Context())
		if err != nil || len(household) != 1 || household[0].Subject != Resident {
			t.Errorf("the household: %v, %v", household, err)
		}
	})
}
