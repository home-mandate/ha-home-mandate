// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"maps"
	"reflect"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// The core as an adapter sees it (coreHost), with the script of an adapter that has no
// platform, every message through JSON.

// berlin is a household with every fact; hm is the gateway's own account.
var (
	berlin = platform.Home{TimeZone: "Europe/Berlin", Language: "de", Country: "DE",
		Units: map[string]string{platform.UnitTemperature: "°C"}, Version: "1.2.3"}
	hm = platform.Account{Subject: "hm"}
)

// hostWatch records what a coreHost tells the rest of the core.
type hostWatch struct {
	mu         sync.Mutex
	zones      []string
	ready      []time.Time
	contexts   []context.Context
	changed    int
	channels   int
	answers    [2][]platform.Answer
	dismissals []platform.Dismissal
	logs       lockedBuffer
}

func (w *hostWatch) with(f func()) {
	w.mu.Lock()
	defer w.mu.Unlock()
	f()
}

func (w *hostWatch) told() (zones []string, ready []time.Time, changed int) {
	w.mu.Lock()
	defer w.mu.Unlock()
	return slices.Clone(w.zones), slices.Clone(w.ready), w.changed
}

func watchedHost() (*coreHost, *hostWatch) {
	w := &hostWatch{}
	logger := slog.New(slog.NewTextHandler(&w.logs, &slog.HandlerOptions{Level: slog.LevelDebug}))
	h := newCoreHost("fake", catalog.New(slog.New(slog.DiscardHandler)), logger)
	h.answers = []func(platform.Answer){
		func(a platform.Answer) { w.with(func() { w.answers[0] = append(w.answers[0], a) }) },
		func(a platform.Answer) { w.with(func() { w.answers[1] = append(w.answers[1], a) }) }}
	h.dismissals = []func(platform.Dismissal){func(d platform.Dismissal) { w.with(func() { w.dismissals = append(w.dismissals, d) }) }}
	h.channelsChanged = func() { w.with(func() { w.channels++ }) }
	h.zoneRead = func(_ context.Context, zone string) { w.with(func() { w.zones = append(w.zones, zone) }) }
	h.ready = func(ctx context.Context, since time.Time, _ bool) {
		w.with(func() { w.ready, w.contexts = append(w.ready, since), append(w.contexts, ctx) })
	}
	h.disconnected = func() {}
	h.changed = func() { w.with(func() { w.changed++ }) }
	return h, w
}

// tell sends steps to h as an adapter does, through JSON.
func tell(t *testing.T, h *coreHost, steps ...fake.Step) {
	t.Helper()
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	a := &fake.Adapter{Script: steps}
	a.End(nil)
	if err := a.Run(ctx, fake.JSON(t, h)); err != nil {
		t.Fatal(err)
	}
}

func up() fake.Step   { return fake.Step{Status: &platform.Status{Connected: true}} }
func down() fake.Step { return fake.Goes(1) }

func at(h platform.Home) fake.Step         { return fake.Step{Home: &h} }
func account(a platform.Account) fake.Step { return fake.Step{Account: &a} }

// What waits for a connection starts once on each, as soon as the household and the own
// account are known, whichever came first.
func TestHostIsReadyOncePerConnection(t *testing.T) {
	for name, steps := range map[string][]fake.Step{
		"household first": {up(), at(berlin), account(hm)},
		"account first":   {up(), account(hm), at(berlin)},
	} {
		t.Run(name, func(t *testing.T) {
			h, w := watchedHost()
			tell(t, h, steps[:2]...)
			if _, ready, changed := w.told(); len(ready) != 0 || changed != 0 {
				t.Errorf("ready %v and told %d with one of the two", ready, changed)
			}
			tell(t, h, steps[2], at(berlin), account(hm))
			if _, ready, changed := w.told(); len(ready) != 1 || changed != 3 {
				t.Errorf("ready %v, told %d", ready, changed)
			}
			tell(t, h, append([]fake.Step{down()}, steps...)...)
			if _, ready, _ := w.told(); len(ready) != 2 || w.contexts[0].Err() == nil || w.contexts[1].Err() != nil {
				t.Errorf("ready %v; the first context ended %v, the second %v", ready, w.contexts[0].Err(), w.contexts[1].Err())
			}
		})
	}
}

// When the connection came up is taken from its first status, before the adapter reads
// anything: a request made while it reads does not ask twice (#306).
func TestHostTakesTheTimeOfTheConnectionFromItsStatus(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, w := watchedHost()
		time.Sleep(time.Hour) // the host is older than the connection
		start := time.Now()
		tell(t, h, up())
		time.Sleep(time.Minute)
		tell(t, h, up(), at(berlin), account(hm))
		if _, ready, _ := w.told(); len(ready) != 1 || !ready[0].Equal(start) || !h.facts().since.Equal(start) {
			t.Errorf("ready since %v, shown %v, want %v", ready, h.facts().since, start)
		}
		end := time.Now()
		tell(t, h, down())
		time.Sleep(time.Minute)
		if since := h.facts().since; !since.Equal(end) {
			t.Errorf("lost since %v, want %v", since, end)
		}
	})
}

// The end of a connection takes the time zone at once and nothing else.
func TestHostDropsTheTimeZoneWithTheConnection(t *testing.T) {
	h, _ := watchedHost()
	tell(t, h, up(), at(berlin), account(hm), down())
	f := h.facts()
	want := berlin
	want.TimeZone = ""
	if f.connected || !reflect.DeepEqual(f.home, want) || f.own != "hm" || h.unit(platform.UnitTemperature) != "°C" {
		t.Errorf("facts %+v", f)
	}
}

// What was read on an ended connection does not count, neither while there is none nor
// for the next: that one needs both again.
func TestHostIgnoresWhatComesWithoutAConnection(t *testing.T) {
	h, w := watchedHost()
	tell(t, h, at(berlin), account(hm))
	if f := h.facts(); f.home.TimeZone != "" || f.home.Language != "" || f.own != "" {
		t.Errorf("before the first connection: %+v", f)
	}
	tell(t, h, up(), at(berlin), account(hm), down(), at(berlin), account(platform.Account{Subject: "late"}))
	if f := h.facts(); f.home.TimeZone != "" || f.own != "hm" {
		t.Errorf("after the end: %+v", f)
	}
	tell(t, h, up(), account(hm))
	if zones, ready, _ := w.told(); len(ready) != 1 || len(zones) != 1 {
		t.Errorf("ready %v, zones %v: the household of the former connection counted", ready, zones)
	}
}

// A household outside the contract sets no time zone, and one that was valid does not
// stay: nothing is decided in a zone the platform no longer names.
func TestHostTakesNoTimeZoneFromAHostileHousehold(t *testing.T) {
	for name, home := range fake.HostileHomes() {
		t.Run(name, func(t *testing.T) {
			h, w := watchedHost()
			tell(t, h, up(), account(hm), at(berlin), at(home))
			f := h.facts()
			zone, version := "", "1.2.3"
			if name == "units and version" {
				zone = "UTC"
				if h.unit(platform.UnitTemperature) != "" || len(f.home.Units) != 0 {
					t.Errorf("units %v", f.home.Units)
				}
			} else if _, rejected := platform.CheckHome(home); !slices.Contains(rejected, platform.HomeTimeZone) {
				t.Fatalf("rejected %v", rejected)
			} else {
				version = home.Version
			}
			if f.home.TimeZone != zone || f.home.Version != version {
				t.Errorf("zone %.40q, version %.40q; want %q, %q", f.home.TimeZone, f.home.Version, zone, version)
			}
			log := w.logs.String()
			if !strings.Contains(log, "facts of the household outside the contract") || strings.Count(log, "\n") != 1 || len(log) > 300 {
				t.Errorf("log: %.400s", log)
			}
		})
	}
}

// Facts that are only shown or choose a language keep their last valid value.
func TestHostKeepsTheLastValidFacts(t *testing.T) {
	h, _ := watchedHost()
	bad := platform.Home{TimeZone: "UTC", Language: "d e", Country: "germany", Version: "1\n2", Units: map[string]string{platform.UnitTemperature: "°F"}}
	tell(t, h, up(), account(hm), at(berlin), at(bad))
	want := berlin
	want.TimeZone, want.Units = "UTC", map[string]string{platform.UnitTemperature: "°F"}
	if got := h.facts().home; !reflect.DeepEqual(got, want) {
		t.Errorf("home %+v, want %+v", got, want)
	}
	tell(t, h, at(platform.Home{TimeZone: "UTC"}))
	if got := h.facts().home; got.Language != "" || got.Country != "" || got.Version != "" || len(got.Units) != 0 {
		t.Errorf("a platform that no longer knows them: %+v", got)
	}
}

// An own account outside the contract is not taken: without a valid one nothing starts.
func TestHostRefusesAnInvalidAccount(t *testing.T) {
	h, w := watchedHost()
	tell(t, h, up(), at(berlin), account(platform.Account{}), account(platform.Account{Subject: "h m"}))
	if _, ready, _ := w.told(); len(ready) != 0 || h.facts().own != "" || strings.Count(w.logs.String(), "own account is outside the contract") != 2 {
		t.Errorf("ready %v, own %q, log %s", ready, h.facts().own, w.logs.String())
	}
	tell(t, h, account(hm), account(platform.Account{Subject: "h m"}))
	if _, ready, _ := w.told(); len(ready) != 1 || h.facts().own != "hm" {
		t.Errorf("ready %v, own %q", ready, h.facts().own)
	}
}

// Whoever sees the time zone sees the units that came with it.
func TestHostShowsTheZoneAndTheUnitsTogether(t *testing.T) {
	h, _ := watchedHost()
	other := platform.Home{TimeZone: "America/New_York", Units: map[string]string{platform.UnitTemperature: "°F"}}
	unit := map[string]string{"Europe/Berlin": "°C", "America/New_York": "°F"}
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if home := h.facts().home; home.TimeZone != "" && home.Units[platform.UnitTemperature] != unit[home.TimeZone] {
				t.Errorf("home %+v", home)
				return
			}
		}
	}()
	for range 200 {
		tell(t, h, up(), at(berlin), at(other), down())
	}
	close(stop)
	<-done
}

// The facts handed out are the reader's: nobody changes the units of the host with them.
func TestHostHandsOutCopies(t *testing.T) {
	h, _ := watchedHost()
	tell(t, h, up(), at(berlin))
	maps.DeleteFunc(h.facts().home.Units, func(string, string) bool { return true })
	if h.unit(platform.UnitTemperature) != "°C" {
		t.Error("the units changed")
	}
}

// Recording a new time zone may wait for the database; answers and the end of the
// connection do not wait with it.
func TestHostTakesAnswersWhileTheZoneIsRecorded(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, w := watchedHost()
		release := make(chan struct{})
		h.zoneRead = func(context.Context, string) { <-release }
		tell(t, h, up(), account(hm))
		go h.Home(berlin)
		synctest.Wait()
		tell(t, h, fake.Step{Answer: &platform.Answer{Adapter: "fake", User: "u", Choice: "c"}}, down())
		if len(w.answers[0]) != 1 || h.connected() || h.householdZone() != "" {
			t.Errorf("answers %v, connected %v", w.answers[0], h.connected())
		}
		close(release)
		synctest.Wait()
		if _, ready, _ := w.told(); len(ready) != 0 {
			t.Error("ready for a connection that is gone")
		}
	})
}

// householdZone is the zone the decisions use.
func (h *coreHost) householdZone() string { return h.facts().home.TimeZone }

// Everyone who asked people something gets each answer; a dismissal goes to those who
// send again; a change of the channels is passed on, connected or not.
func TestHostHandsOnWhatPeopleDid(t *testing.T) {
	h, w := watchedHost()
	answer, dismissal := platform.Answer{Adapter: "fake", User: "u", Choice: "c"}, platform.Dismissal{Adapter: "fake", User: "u", Key: "k"}
	tell(t, h, fake.Step{Answer: &answer}, fake.Step{Dismissal: &dismissal}, fake.Step{Channels: true})
	for i, got := range w.answers {
		if !slices.Equal(got, []platform.Answer{answer}) {
			t.Errorf("answers of %d: %v", i, got)
		}
	}
	if !slices.Equal(w.dismissals, []platform.Dismissal{dismissal}) || w.channels != 1 {
		t.Errorf("dismissals %v, channels %d", w.dismissals, w.channels)
	}
}

// A connection lost before it was confirmed is news for the UI once; the same status
// again is none.
func TestHostTellsOfAFailedAttempt(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, w := watchedHost()
		time.Sleep(time.Minute)
		tell(t, h, fake.Goes(1), fake.Goes(1))
		if _, _, changed := w.told(); changed != 1 || !h.facts().since.Equal(time.Now()) {
			t.Errorf("told %d times, since %v", changed, h.facts().since)
		}
	})
}

// Messages in any order leave the host with what holds: no zone without a connection, and
// it is ready once per connection.
func TestHostWithMessagesOutOfOrder(t *testing.T) {
	steps := []fake.Step{up(), down(), at(berlin), account(hm), {Channels: true}, up()}
	var rounds int
	permute(steps, func(order []fake.Step) {
		rounds++
		h, w := watchedHost()
		connections := 0
		connected := false
		for _, s := range order {
			tell(t, h, s)
			if s.Status != nil {
				if s.Status.Connected && !connected {
					connections++
				}
				connected = s.Status.Connected
			}
			f := h.facts()
			if f.connected != connected || !connected && f.home.TimeZone != "" {
				t.Fatalf("connected %v, facts %+v", connected, f)
			}
		}
		if _, ready, _ := w.told(); len(ready) > connections {
			t.Fatalf("ready %d times on %d connections", len(ready), connections)
		}
	})
	if rounds != 720 {
		t.Errorf("%d orders", rounds)
	}
}

func permute(steps []fake.Step, each func([]fake.Step)) {
	var from func(int)
	from = func(k int) {
		if k == len(steps) {
			each(steps)
			return
		}
		for i := k; i < len(steps); i++ {
			steps[k], steps[i] = steps[i], steps[k]
			from(k + 1)
			steps[k], steps[i] = steps[i], steps[k]
		}
	}
	from(0)
}

// After close nothing of the adapter reaches the core, the connection is over and calls
// into the adapter end.
func TestHostIgnoresEverythingOnceClosed(t *testing.T) {
	h, w := watchedHost()
	tell(t, h, up(), at(berlin), account(hm))
	zones, ready, changed := w.told()
	h.close()
	if h.connected() || h.householdZone() != "" || h.gone.Err() == nil || w.contexts[0].Err() == nil {
		t.Errorf("after close: %+v", h.facts())
	}
	snapshot := platform.Snapshot{Rev: 9, Started: time.Now(), Resources: []platform.Resource{{ID: "light.a", Identity: "a", Category: "light"}}}
	tell(t, h, append(fake.Connects(snapshot, berlin, hm), down(),
		fake.Step{Update: &platform.Update{From: 9, To: 10, Started: time.Now()}}, fake.Step{States: &platform.StateUpdate{}},
		fake.Step{Channels: true}, fake.Step{Answer: &platform.Answer{Adapter: "fake", User: "u", Choice: "c"}},
		fake.Step{Dismissal: &platform.Dismissal{Adapter: "fake", User: "u", Key: "k"}})...)
	z, r, c := w.told()
	if !slices.Equal(z, zones) || len(r) != len(ready) || c != changed || len(w.answers[0]) != 0 || len(w.dismissals) != 0 || w.channels != 0 || h.connected() {
		t.Errorf("zones %v, ready %v, told %d, answers %v, dismissals %v, channels %d", z, r, c, w.answers[0], w.dismissals, w.channels)
	}
	if h.directory.(*catalog.Catalog).Ready() {
		t.Error("the directory was taken")
	}
}

// close waits for the message under way: afterwards nothing uses the database.
func TestHostCloseWaitsForAMessageUnderWay(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		h, _ := watchedHost()
		release, closed := make(chan struct{}), make(chan struct{})
		h.zoneRead = func(context.Context, string) { <-release }
		tell(t, h, up())
		go h.Home(berlin)
		synctest.Wait()
		go func() { h.close(); close(closed) }()
		synctest.Wait()
		select {
		case <-closed:
			t.Fatal("closed before the message was done")
		default:
		}
		close(release)
		<-closed
	})
}

// Decisions need the own account of this connection; the account of an earlier one stays
// known, so that it never approves meanwhile.
func TestHostNeedsTheAccountOfThisConnection(t *testing.T) {
	for name, steps := range map[string][]fake.Step{
		"none":             nil,
		"empty":            {account(platform.Account{})},
		"no valid subject": {account(platform.Account{Subject: "h m"})},
	} {
		t.Run(name, func(t *testing.T) {
			h, _ := watchedHost()
			tell(t, h, up(), at(berlin), account(hm))
			if h.confirmedOwn() != "hm" {
				t.Fatalf("own account %q", h.confirmedOwn())
			}
			tell(t, h, down())
			if h.confirmedOwn() != "" || h.facts().own != "hm" {
				t.Errorf("without a connection: confirmed %q, known %q", h.confirmedOwn(), h.facts().own)
			}
			tell(t, h, append([]fake.Step{up(), at(berlin)}, steps...)...)
			if h.confirmedOwn() != "" || h.facts().own != "hm" {
				t.Errorf("on the next connection: confirmed %q, known %q", h.confirmedOwn(), h.facts().own)
			}
			tell(t, h, account(platform.Account{Subject: "hm2"}))
			if h.confirmedOwn() != "hm2" || h.facts().own != "hm2" {
				t.Errorf("once told: confirmed %q, known %q", h.confirmedOwn(), h.facts().own)
			}
		})
	}
}

// What waits for a connection does not start with a household whose time zone was
// refused; a valid one starts it, once, with the time the connection came up.
func TestHostIsNotReadyWithoutAUsableTimeZone(t *testing.T) {
	noZone := berlin
	noZone.TimeZone = "Mars/Olympus"
	for name, before := range map[string][]fake.Step{
		"account first":                      {up(), account(hm), at(noZone)},
		"household first":                    {up(), at(noZone), account(hm)},
		"a valid zone taken back in between": {up(), at(berlin), at(noZone), account(hm)},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				h, w := watchedHost()
				start := time.Now()
				tell(t, h, before...)
				if _, ready, changed := w.told(); len(ready) != 0 || changed == 0 {
					t.Errorf("ready %v, told %d without a time zone", ready, changed)
				}
				time.Sleep(time.Minute)
				tell(t, h, at(berlin), at(noZone), at(berlin))
				if _, ready, _ := w.told(); len(ready) != 1 || !ready[0].Equal(start) {
					t.Errorf("ready %v, want once with %v", ready, start)
				}
			})
		})
	}
}

// The UI and the log learn of a refused account or time zone, and the log says what it
// means.
func TestHostTellsOfWhatItRefused(t *testing.T) {
	const consequence = "requests are refused until a valid one comes"
	for name, refused := range map[string]fake.Step{
		"account":   account(platform.Account{Subject: "h m"}),
		"time zone": at(platform.Home{TimeZone: "Mars/Olympus"}),
	} {
		h, w := watchedHost()
		tell(t, h, up(), refused)
		if _, _, changed := w.told(); changed != 1 || strings.Count(w.logs.String(), consequence) != 1 || !strings.Contains(w.logs.String(), "level=WARN") {
			t.Errorf("%s: told %d, log %s", name, changed, w.logs.String())
		}
	}
	h, w := watchedHost()
	tell(t, h, up(), account(hm), account(platform.Account{Subject: "h m"}), at(platform.Home{TimeZone: "UTC", Version: "1\n2"}))
	if log := w.logs.String(); strings.Contains(log, consequence) || strings.Count(log, "level=WARN") != 2 {
		t.Errorf("nothing is refused, log %s", log)
	}
}

func TestHostNotesWhatCameWithoutAConnection(t *testing.T) {
	h, w := watchedHost()
	tell(t, h, at(berlin), account(hm))
	if log := w.logs.String(); strings.Count(log, "level=DEBUG") != 2 || strings.Count(log, "\n") != 2 || !strings.Contains(log, "household") || !strings.Contains(log, "own account") {
		t.Errorf("log %s", log)
	}
}

// An answer or a dismissal counts only under the name of the adapter it came over.
func TestHostDropsAnswersInTheNameOfAnotherAdapter(t *testing.T) {
	for _, other := range []string{"hass", "", "a b\nc"} {
		h, w := watchedHost()
		tell(t, h, fake.Step{Answer: &platform.Answer{Adapter: other, User: "u", Choice: "c"}},
			fake.Step{Dismissal: &platform.Dismissal{Adapter: other, User: "u", Key: "k"}})
		if len(w.answers[0]) != 0 || len(w.dismissals) != 0 {
			t.Errorf("%q: answers %v, dismissals %v", other, w.answers[0], w.dismissals)
		}
		if log := w.logs.String(); strings.Count(log, "level=WARN") != 2 || strings.Count(log, "\n") != 2 || strings.Contains(log, "a b") {
			t.Errorf("%q: log %s", other, log)
		}
	}
}

// A household that waited while the connection was lost and made again belongs to the
// former one: the new connection still waits for its own.
func TestHostDropsAHouseholdThatWaitedAcrossAReconnect(t *testing.T) {
	h, w := watchedHost()
	release, holds := make(chan struct{}), make(chan struct{})
	var once sync.Once
	h.zoneRead = func(context.Context, string) { once.Do(func() { close(holds); <-release }) }
	tell(t, h, up())
	var homes sync.WaitGroup
	homes.Go(func() { h.Home(berlin) }) // holds the time zone up
	<-holds
	homes.Go(func() { h.Home(platform.Home{TimeZone: "UTC"}) }) // waits behind it
	waitUntil(t, func() bool { return waitsForAMutex("(*coreHost).Home(") })
	tell(t, h, down(), up(), account(hm))
	close(release)
	homes.Wait()
	if _, ready, _ := w.told(); h.householdZone() != "" || len(ready) != 0 {
		t.Errorf("time zone %q, ready %v on a connection that told none", h.householdZone(), ready)
	}
	if log := w.logs.String(); strings.Count(log, "level=DEBUG") != 1 || !strings.Contains(log, "earlier connection") {
		t.Errorf("log %s", log)
	}
	tell(t, h, at(platform.Home{TimeZone: "UTC"}))
	if _, ready, _ := w.told(); h.householdZone() != "UTC" || len(ready) != 1 {
		t.Errorf("time zone %q, ready %v once told", h.householdZone(), ready)
	}
}

// waitsForAMutex reports whether a goroutine that runs function waits for a mutex.
func waitsForAMutex(function string) bool {
	buf := make([]byte, 1<<20)
	for _, g := range strings.Split(string(buf[:runtime.Stack(buf, true)]), "\n\n") {
		if head, _, _ := strings.Cut(g, "\n"); strings.Contains(head, "Mutex.Lock") && strings.Contains(g, function) {
			return true
		}
	}
	return false
}

// Whoever waits for answers hears of a loss once, and before the next connection is ready.
func TestTheLossIsToldOnceBeforeTheNextConnection(t *testing.T) {
	h, _ := watchedHost()
	var order []string
	h.ready = func(context.Context, time.Time, bool) { order = append(order, "ready") }
	h.disconnected = func() { order = append(order, "lost") }
	home, own := berlin, hm
	up := func(rev uint64) []fake.Step {
		return []fake.Step{{Status: &platform.Status{Connected: true, Behind: rev}}, {Home: &home}, {Account: &own}}
	}
	tell(t, h, up(1)...)
	tell(t, h, fake.Goes(2), fake.Goes(3))
	tell(t, h, up(4)...)
	if want := []string{"ready", "lost", "ready"}; !slices.Equal(order, want) {
		t.Errorf("order %v, want %v", order, want)
	}
}
