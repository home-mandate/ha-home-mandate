// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"log/slog"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// coreSeen is the core as the adapter sees it, for tests: it keeps the messages in order;
// hook, if set, runs with each before it is kept.
type coreSeen struct {
	mu   sync.Mutex
	got  []any
	hook func(message any)
}

func (c *coreSeen) keep(m any) {
	c.mu.Lock()
	hook := c.hook
	c.mu.Unlock()
	if hook != nil {
		hook(m)
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.got = append(c.got, m)
}
func (c *coreSeen) Status(s platform.Status)                   { c.keep(s) }
func (c *coreSeen) Directory(s platform.Snapshot) platform.Ack { c.keep(s); return platform.Ack{} }
func (c *coreSeen) Changed(u platform.Update) platform.Ack     { c.keep(u); return platform.Ack{} }
func (c *coreSeen) States(u platform.StateUpdate) platform.Ack { c.keep(u); return platform.Ack{} }
func (c *coreSeen) Home(h platform.Home)                       { c.keep(h) }
func (c *coreSeen) Account(a platform.Account)                 { c.keep(a) }
func (c *coreSeen) ChannelsChanged()                           { c.keep("channels") }
func (c *coreSeen) Answered(a platform.Answer)                 { c.keep(a) }
func (c *coreSeen) Dismissed(d platform.Dismissal)             { c.keep(d) }

func (c *coreSeen) messages() []any {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.got)
}

// seen returns the messages of type T, in order.
func seen[T any](c *coreSeen) []T {
	var out []T
	for _, m := range c.messages() {
		if v, ok := m.(T); ok {
			out = append(out, v)
		}
	}
	return out
}

func berlinConfig(fakeMsg) (any, *CommandError) {
	return map[string]any{"state": "RUNNING", "version": "2026.9.4", "time_zone": "Europe/Berlin", "language": "de", "country": "DE",
		"unit_system": map[string]any{"temperature": "°C", "length": "km"}}, nil
}

// household makes f answer what the adapter reads after connecting.
func household(f *fakeHA) {
	f.handle("get_config", berlinConfig)
	f.handle("auth/current_user", func(fakeMsg) (any, *CommandError) { return map[string]any{"id": "own", "name": "Home-Mandate"}, nil })
	for _, list := range []string{"get_states", "config/entity_registry/list", "config/device_registry/list", "config/area_registry/list", "config/floor_registry/list"} {
		f.handle(list, func(fakeMsg) (any, *CommandError) { return []any{}, nil })
	}
}

func adapterConfig(f *fakeHA, logs *lockedBuffer) AdapterConfig {
	return AdapterConfig{RetryMin: time.Millisecond, Connection: Config{URL: f.url(), Token: platform.Secret(fakeToken),
		ReconnectMin: time.Millisecond, ReconnectMax: 5 * time.Millisecond, Logger: slog.New(slog.NewTextHandler(logs, nil))}}
}

// runAdapter runs an adapter on f with core as its host until stop or the end of the test.
func runAdapter(t *testing.T, f *fakeHA, core *coreSeen) (a *Adapter, logs *lockedBuffer, stop func() error) {
	t.Helper()
	logs = &lockedBuffer{}
	a, err := NewAdapter(adapterConfig(f, logs))
	if err != nil {
		t.Fatal(err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, core) }()
	stop = sync.OnceValue(func() error {
		cancel()
		select {
		case err := <-done:
			return err
		case <-time.After(waitLong):
			t.Error("Run did not return")
			return nil
		}
	})
	t.Cleanup(func() { _ = stop() })
	return a, logs, stop
}

// The core is told of the connection once every subscription is confirmed and before
// anything is read; the household comes in one message, then the own account.
func TestAdapterTellsOfTheConnectionBeforeItReads(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	core := &coreSeen{}
	var first sync.Once
	core.hook = func(m any) {
		if !isConnected(m) {
			return
		}
		first.Do(func() {
			if subs, reads := f.count("subscribe_events"), f.count("get_config")+f.count("auth/current_user"); subs != 7 || reads != 0 {
				t.Errorf("told after %d subscriptions and %d reads", subs, reads)
			}
		})
	}
	a, _, _ := runAdapter(t, f, core)
	eventually(t, "the household, the account and the directory", func() bool {
		return len(seen[platform.Home](core)) == 1 && len(seen[platform.Account](core)) == 1 && len(seen[platform.Snapshot](core)) > 0
	})
	want := platform.Home{TimeZone: "Europe/Berlin", Language: "de", Country: "DE", Units: map[string]string{"temperature": "°C", "length": "km"}, Version: "2026.9.4"}
	if got := seen[platform.Home](core)[0]; !reflect.DeepEqual(got, want) || seen[platform.Account](core)[0].Subject != "own" {
		t.Errorf("home %+v, account %+v", got, seen[platform.Account](core))
	}
	if a.temperatureUnit() != "°C" {
		t.Errorf("unit %q", a.temperatureUnit())
	}
	home, account := indexOf[platform.Home](core), indexOf[platform.Account](core)
	if home > account || home < slices.IndexFunc(core.messages(), isConnected) {
		t.Errorf("order %+v", core.messages())
	}
}

func isConnected(m any) bool { st, ok := m.(platform.Status); return ok && st.Connected }

func connectedStatuses(c *coreSeen) []platform.Status {
	return slices.DeleteFunc(seen[platform.Status](c), func(s platform.Status) bool { return !s.Connected })
}

func indexOf[T any](c *coreSeen) int {
	return slices.IndexFunc(c.messages(), func(m any) bool { _, ok := m.(T); return ok })
}

// While Home Assistant does not answer for its configuration, answers, dismissals and
// changes of the phones reach the core.
func TestEventsReachTheCoreDuringASlowRead(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	release := make(chan struct{})
	f.handle("get_config", func(m fakeMsg) (any, *CommandError) { <-release; return berlinConfig(m) })
	core := &coreSeen{}
	runAdapter(t, f, core)
	eventually(t, "the connection", func() bool { return len(connectedStatuses(core)) > 0 })
	f.pushEvent(EventMobileAppNotificationAction, map[string]any{"data": map[string]any{"action": "HM_YES"}, "context": map[string]any{"user_id": "u"}})
	f.pushEvent(EventMobileAppNotificationCleared, map[string]any{"data": map[string]any{"tag": "hm_1"}, "context": map[string]any{"user_id": "u"}})
	channels := len(seen[string](core))
	f.pushEvent("device_registry_updated", map[string]any{"data": map[string]any{"action": "update"}})
	eventually(t, "the events", func() bool {
		return len(seen[platform.Answer](core)) == 1 && len(seen[platform.Dismissal](core)) == 1 && len(seen[string](core)) > channels
	})
	if a, d := seen[platform.Answer](core)[0], seen[platform.Dismissal](core)[0]; a != (platform.Answer{Adapter: AdapterName, User: "u", Choice: "HM_YES"}) ||
		d != (platform.Dismissal{Adapter: AdapterName, User: "u", Key: "hm_1"}) {
		t.Errorf("answer %+v, dismissal %+v", a, d)
	}
	if n := len(seen[platform.Home](core)); n != 0 {
		t.Errorf("%d households before Home Assistant answered", n)
	}
	close(release)
	eventually(t, "the household", func() bool { return len(seen[platform.Home](core)) == 1 })
}

// What was asked on a connection that ended is not reported on the next: the core gets
// the household and the account once per connection, after its status.
func TestNothingOfAnEndedConnectionIsReportedLater(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	hold := make(chan struct{})
	f.handle("auth/current_user", func(fakeMsg) (any, *CommandError) { <-hold; return map[string]any{"id": "late"}, nil })
	core := &coreSeen{}
	_, _, stop := runAdapter(t, f, core)
	eventually(t, "the question for the account", func() bool { return f.count("auth/current_user") > 0 })
	f.handle("auth/current_user", func(fakeMsg) (any, *CommandError) { return map[string]any{"id": "own"}, nil })
	f.dropAll()
	close(hold)
	eventually(t, "the account", func() bool { return len(seen[platform.Account](core)) > 0 })
	if err := stop(); !errors.Is(err, context.Canceled) {
		t.Errorf("Run = %v", err)
	}
	if got := seen[platform.Account](core); len(got) != 1 || got[0].Subject != "own" {
		t.Errorf("accounts %+v", got)
	}
	connected, told := false, 0
	for i, m := range core.messages() {
		switch m := m.(type) {
		case platform.Status:
			if m.Connected != connected {
				connected, told = m.Connected, 0
			}
		case platform.Home:
			if told++; !connected || told > 1 {
				t.Errorf("message %d: a household, connected %v, number %d", i, connected, told)
			}
		}
	}
	if connected {
		t.Error("the core was not told of the end")
	}
}

func TestAdapterAsksUntilHomeAssistantAnswers(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	var mu sync.Mutex
	failures := map[string]int{}
	failing := func(typ string, then func(fakeMsg) (any, *CommandError)) {
		f.handle(typ, func(m fakeMsg) (any, *CommandError) {
			mu.Lock()
			defer mu.Unlock()
			if failures[typ]++; failures[typ] <= 3 {
				return nil, &CommandError{Code: "unknown_error", Message: "starting"}
			}
			return then(m)
		})
	}
	failing("get_config", berlinConfig)
	failing("auth/current_user", func(fakeMsg) (any, *CommandError) { return map[string]any{"id": "own"}, nil })
	core := &coreSeen{}
	_, logs, _ := runAdapter(t, f, core)
	eventually(t, "the account", func() bool { return len(seen[platform.Account](core)) == 1 })
	for _, line := range []string{`level=WARN msg="cannot read the Home Assistant configuration, retrying"`, `level=WARN msg="cannot read Home-Mandate's own Home Assistant user, retrying"`} {
		if !strings.Contains(logs.String(), line) {
			t.Errorf("log without %s:\n%s", line, logs)
		}
	}
}

func TestAdapterEndsWhenTheTokenIsRejected(t *testing.T) {
	f := newFakeHA(t)
	f.set(func(f *fakeHA) { f.authMode = "invalid" })
	a, err := NewAdapter(adapterConfig(f, &lockedBuffer{}))
	if err != nil {
		t.Fatal(err)
	}
	if err := a.Run(t.Context(), &coreSeen{}); !errors.Is(err, platform.ErrCredentialsRefused) || !errors.Is(err, ErrAuthInvalid) {
		t.Errorf("Run = %v", err)
	}
}

// Without the events of the directory there is no connection for the core; without those
// of the Companion App there is.
func TestRefusedSubscriptions(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	f.set(func(f *fakeHA) {
		f.refuseEvents = []string{"area_registry_updated", EventMobileAppNotificationAction, EventMobileAppNotificationCleared}
	})
	core := &coreSeen{}
	_, logs, _ := runAdapter(t, f, core)
	f.waitAuthenticated(3)
	if n := len(connectedStatuses(core)); n != 0 || len(seen[platform.Home](core)) != 0 {
		t.Errorf("%d connections, households %v", n, seen[platform.Home](core))
	}
	f.set(func(f *fakeHA) { f.refuseEvents = f.refuseEvents[1:] })
	eventually(t, "the account", func() bool { return len(seen[platform.Account](core)) > 0 })
	if !strings.Contains(logs.String(), `level=ERROR msg="home assistant subscription failed" event_type=`+EventMobileAppNotificationAction) {
		t.Errorf("log %s", logs)
	}
	if st := connectedStatuses(core); len(st) == 0 || !st[0].NoAnswers {
		t.Errorf("statuses %+v, want one that says answers do not arrive", st)
	}
}

// Only a refusal of the answers themselves counts: without the dismissals they still arrive.
func TestTheStatusSaysWhetherAnswersArrive(t *testing.T) {
	for name, c := range map[string]struct {
		refused []string
		none    bool
	}{
		"all confirmed": {nil, false},
		"no dismissals": {[]string{EventMobileAppNotificationCleared}, false},
		"no answers":    {[]string{EventMobileAppNotificationAction}, true},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakeHA(t)
			household(f)
			f.set(func(f *fakeHA) { f.refuseEvents = c.refused })
			core := &coreSeen{}
			runAdapter(t, f, core)
			eventually(t, "the connection", func() bool { return len(connectedStatuses(core)) > 0 })
			if st := connectedStatuses(core)[0]; st.NoAnswers != c.none {
				t.Errorf("status %+v, want NoAnswers %v", st, c.none)
			}
		})
	}
}

func TestAnUnknownCoreStateCountsAsStarted(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	f.handle("get_config", func(fakeMsg) (any, *CommandError) {
		return map[string]any{"state": "AWAKE\n\u202e" + strings.Repeat("x", 100), "time_zone": "UTC"}, nil
	})
	core := &coreSeen{}
	_, logs, _ := runAdapter(t, f, core)
	eventually(t, "the directory", func() bool { return len(seen[platform.Snapshot](core)) > 0 })
	if want := `level=WARN msg="home assistant did not say whether it has started; not waiting for it" state="AWAKE ` + strings.Repeat("x", maxStateShown-7) + "…\"\n"; !strings.Contains(logs.String(), want) {
		t.Errorf("log %s", logs)
	}
}

func TestAdapterParts(t *testing.T) {
	cfg := AdapterConfig{Slug: "local_home_mandate", Connection: Config{URL: "ws://localhost:1/api/websocket", Token: "t"},
		SignIn: SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org", HTTPURL: "https://ha.example.org", WebSocketURL: "wss://ha.example.org/api/websocket"}}
	a, err := NewAdapter(cfg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := platform.CheckAdapter(a); err != nil || a.Name() != "hass" || a.cfg.RetryMin != time.Second {
		t.Errorf("%s: %v, retry %v", a.Name(), err, a.cfg.RetryMin)
	}
	p := a.Parts()
	if p.Notifier == nil || p.Board == nil || p.Channels == nil || p.Frontend == nil || !slices.Equal(p.Operations, AllowedCommands()) {
		t.Errorf("parts %+v", p)
	}
	if got := p.Page("/requests/1"); got != "/app/local_home_mandate/requests/1" || p.Page("") != "/app/local_home_mandate" || Panel("")("/x") != "" {
		t.Errorf("page %q", got)
	}
	for _, callback := range []string{"/oauth/ha-callback", "/ui/signin/callback"} {
		s, err := p.SignIn(callback)
		if err != nil || s.(*SignIn).redirectURI != "https://hm.example.org"+callback {
			t.Errorf("%s: %+v, %v", callback, s, err)
		}
	}
	if s, err := p.SignIn("no path"); err == nil || s != nil {
		t.Errorf("sign-in without a callback: %v, %v", s, err)
	}
	a.phonesChanged() // before Run nobody listens
	cfg.Connection.Token = ""
	if _, err := NewAdapter(cfg); !errors.Is(err, ErrInvalidConfig) {
		t.Errorf("without a token: %v", err)
	}
}

func TestRetriesEndWithTheConnection(t *testing.T) {
	a := &Adapter{log: slog.New(slog.DiscardHandler), cfg: AdapterConfig{RetryMin: time.Hour}}
	ctx, cancel := context.WithCancel(t.Context())
	reads := 0
	if a.retry(ctx, "x", func(context.Context) error { reads++; cancel(); return errors.New("no") }) || reads != 1 {
		t.Errorf("went on after the end, %d reads", reads)
	}
	if !a.retry(t.Context(), "x", func(context.Context) error { return nil }) {
		t.Error("a read that works failed")
	}
}

// A connection that is lost while the client is about to report it stays lost: the report
// comes after the end and does not count.
func TestALostConnectionIsNotReportedAsUp(t *testing.T) {
	f := newFakeHA(t)
	a, err := NewAdapter(adapterConfig(f, &lockedBuffer{}))
	if err != nil {
		t.Fatal(err)
	}
	core := &coreSeen{}
	a.directory.Attach(core)
	ctx, lost := context.WithCancel(t.Context())
	lost()
	a.disconnected()
	a.connected(ctx)
	if statuses := seen[platform.Status](core); statuses[len(statuses)-1].Connected || len(connectedStatuses(core)) != 0 {
		t.Errorf("statuses %+v", statuses)
	}
}

// The adapter's own unit is there before the core learns the time zone: a command may
// follow at once.
func TestTheUnitIsKnownBeforeTheHouseholdIsTold(t *testing.T) {
	f := newFakeHA(t)
	household(f)
	core := &coreSeen{}
	var a *Adapter
	built := make(chan struct{})
	units := make(chan string, 8)
	core.hook = func(m any) {
		if _, ok := m.(platform.Home); ok {
			<-built
			units <- a.temperatureUnit()
		}
	}
	a, _, _ = runAdapter(t, f, core)
	close(built)
	eventually(t, "the household", func() bool { return len(seen[platform.Home](core)) > 0 })
	if unit := <-units; unit != "°C" {
		t.Errorf("unit %q when the household was told", unit)
	}
}

func TestShownState(t *testing.T) {
	for in, want := range map[string]string{
		"RUNNING":                       "RUNNING",
		"läuft\nnicht\u202e":            "läuft nicht",
		strings.Repeat("ü", 32):         strings.Repeat("ü", 32),
		strings.Repeat("ü", 33):         strings.Repeat("ü", 31) + "…",
		"\xff" + strings.Repeat("a", 3): "\ufffdaaa",
	} {
		if got := shownState(in); got != want {
			t.Errorf("shownState(%q) = %q, want %q", in, got, want)
		}
	}
}

// endsWith is a context that ends with the answer to a question: once ended is set, Err
// says so, but nobody waits for Done any more.
type endsWith struct {
	context.Context
	ended *atomic.Bool
}

func (e endsWith) Err() error {
	if e.ended.Load() {
		return context.Canceled
	}
	return nil
}

// What was read just as the connection ended is not reported: the core would take it for
// the next connection's.
func TestAReadThatEndsWithTheConnectionIsNotReported(t *testing.T) {
	for question, read := range map[string]func(*Adapter, context.Context) error{
		"get_config": (*Adapter).readConfig, "auth/current_user": (*Adapter).readSelf,
	} {
		f := newFakeHA(t)
		household(f)
		core := &coreSeen{}
		a, _, stop := runAdapter(t, f, core)
		eventually(t, question, func() bool { return len(seen[platform.Account](core)) == 1 })
		before := len(seen[platform.Home](core)) + len(seen[platform.Account](core))
		var ended atomic.Bool
		for i, want := range []int{1, 0} { // the second answer comes with the end
			f.handle(question, func(m fakeMsg) (any, *CommandError) {
				ended.Store(i == 1)
				if question == "get_config" {
					return berlinConfig(m)
				}
				return map[string]any{"id": "own"}, nil
			})
			if err := read(a, endsWith{t.Context(), &ended}); err != nil {
				t.Fatal(err)
			}
			if got := len(seen[platform.Home](core)) + len(seen[platform.Account](core)) - before; got != want {
				t.Errorf("%s, attempt %d: %d reports, want %d", question, i, got, want)
			}
			before += want
		}
		_ = stop()
	}
}
