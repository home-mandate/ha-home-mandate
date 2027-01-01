// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"sync"
	"sync/atomic"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/textclean"
)

const (
	// directoryDebounce lets a burst of registry events cause one fetch.
	directoryDebounce = 500 * time.Millisecond
	// readRetryMin and readRetryMax bound the wait between attempts to read Home
	// Assistant's configuration and Home-Mandate's own user; nothing is decided without.
	readRetryMin = time.Second
	readRetryMax = time.Minute
	// maxStateShown bounds what the log shows of a core state Home Assistant gave.
	maxStateShown = 32
)

// registryEvents keep the directory current (ARCHITECTURE section 11.2).
var registryEvents = []string{"entity_registry_updated", "device_registry_updated", "area_registry_updated", "floor_registry_updated"}

// AdapterConfig configures an Adapter.
type AdapterConfig struct {
	// Connection is Home-Mandate's own connection. Its OnConnect, OnDisconnect and
	// OnPhonesChanged are the adapter's and must not be set.
	Connection Config
	// SignIn is how humans sign in, without its Callback, which the core gives.
	SignIn SignInConfig
	// Slug is the app's slug, which names its panel in Home Assistant's frontend; empty in
	// container mode or when it is not known.
	Slug string
	// RetryMin is the first wait before the configuration is read again, doubled after
	// every failure; 0: one second.
	RetryMin time.Duration
}

// Adapter connects Home Assistant to the core (platform.Adapter): one connection
// (Client), the directory fed by its events, the commands, the Companion App, the
// notification bell, the people and their sign-in.
//
// On every connection it says so once Home Assistant confirmed the subscriptions, before
// it reads anything, then reads the configuration and its own user until Home Assistant
// answers or the connection ends, while the directory is fetched beside it.
type Adapter struct {
	cfg       AdapterConfig
	log       *slog.Logger
	client    *Client
	directory *Directory
	executor  *Executor
	answers   *Subscription                 // to what people answer on their phones
	host      atomic.Pointer[platform.Host] // nil until Run
	unit      atomic.Pointer[string]        // Home Assistant's unit of temperatures; nil until it was read
}

var _ platform.Adapter = (*Adapter)(nil)

// NewAdapter validates cfg and returns an adapter that is not yet connected.
func NewAdapter(cfg AdapterConfig) (*Adapter, error) {
	log := cfg.Connection.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	if cfg.RetryMin <= 0 {
		cfg.RetryMin = readRetryMin
	}
	a := &Adapter{cfg: cfg, log: log}
	connection := cfg.Connection
	connection.OnConnect, connection.OnDisconnect, connection.OnPhonesChanged = a.connected, a.disconnected, a.phonesChanged
	client, err := New(connection)
	if err != nil {
		return nil, err
	}
	a.client = client
	a.directory = NewDirectory(DirectoryConfig{Source: client, TemperatureUnit: a.temperatureUnit,
		Debounce: directoryDebounce, Running: a.started, Logger: log})
	a.executor = NewExecutor(ExecutorConfig{Calls: client, Resources: a.directory, TemperatureUnit: a.temperatureUnit})
	if err := a.subscribe(); err != nil {
		return nil, err
	}
	return a, nil
}

// subscribe registers the events the adapter follows; Home Assistant confirms them on
// every connection. Without those of the directory a connection is of no use; without
// those of the Companion App people still answer in the UI.
func (a *Adapter) subscribe() error {
	inbox := inboxOf{a}
	type subscription struct {
		event   string
		need    Need
		handler func(Event)
	}
	list := []subscription{{EventStateChanged, Required, a.directory.HandleEvent}}
	for _, event := range registryEvents {
		list = append(list, subscription{event, Required, a.directory.HandleEvent})
	}
	list = append(list, subscription{EventMobileAppNotificationAction, Optional, Answers(inbox)},
		subscription{EventMobileAppNotificationCleared, Optional, Dismissals(inbox)})
	for _, s := range list {
		sub, err := a.client.SubscribeEvents(context.Background(), s.event, s.need, s.handler)
		if err != nil {
			return fmt.Errorf("subscribe %s: %w", s.event, err)
		}
		if s.event == EventMobileAppNotificationAction {
			a.answers = sub
		}
	}
	return nil
}

// Name returns AdapterName.
func (a *Adapter) Name() string { return AdapterName }

// Parts returns all of them.
func (a *Adapter) Parts() platform.Parts {
	return platform.Parts{Executor: a.executor, Identity: a.client.Identity(), Notifier: a.client.Push(), Board: a.client.Bell(),
		Channels: a.client.Phones(), Frontend: Ingress{}, SignIn: a.signIn, Page: Panel(a.cfg.Slug), Operations: AllowedCommands()}
}

func (a *Adapter) signIn(callback string) (platform.SignIn, error) {
	cfg := a.cfg.SignIn
	cfg.Callback = callback
	s, err := NewSignIn(cfg)
	if err != nil {
		return nil, err // not s: a nil *SignIn is no nil interface
	}
	return s, nil
}

// Run connects to Home Assistant and reports to h until ctx ends or Home Assistant rejects
// the access token (platform.ErrCredentialsRefused). It returns once its goroutines ended.
func (a *Adapter) Run(ctx context.Context, h platform.Host) error {
	a.host.Store(&h)
	a.directory.Attach(h) // before the client connects, so that h sees every status
	ctx, cancel := context.WithCancel(ctx)
	var fetching sync.WaitGroup
	fetching.Go(func() { _ = a.directory.Run(ctx, h) })
	err := a.client.Run(ctx)
	cancel()
	fetching.Wait()
	if errors.Is(err, ErrAuthInvalid) {
		return fmt.Errorf("%w: %w", platform.ErrCredentialsRefused, err)
	}
	return err
}

// report calls f with the host; before Run there is nobody to tell.
func (a *Adapter) report(f func(h platform.Host)) {
	if h := a.host.Load(); h != nil {
		f(*h)
	}
}

// inboxOf hands answers and dismissals to the adapter's host.
type inboxOf struct{ a *Adapter }

func (i inboxOf) Answered(answer platform.Answer) {
	i.a.report(func(h platform.Host) { h.Answered(answer) })
}

func (i inboxOf) Dismissed(d platform.Dismissal) {
	i.a.report(func(h platform.Host) { h.Dismissed(d) })
}

func (a *Adapter) phonesChanged() { a.report(platform.Host.ChannelsChanged) }

func (a *Adapter) disconnected() { a.directory.Disconnected() }

// connected tells the host of the connection, then reloads what may have changed while
// there was none. The configuration and Home-Mandate's own user are read until Home
// Assistant answers or the connection ends (ctx). The client waits for connected before
// it reconnects or Run returns, so nothing read on one connection reaches the host on
// another.
func (a *Adapter) connected(ctx context.Context) {
	if !a.directory.Reconnected(ctx, a.answers.Active()) {
		return // lost again meanwhile
	}
	if a.retry(ctx, "cannot read the Home Assistant configuration", a.readConfig) {
		a.retry(ctx, "cannot read Home-Mandate's own Home Assistant user", a.readSelf)
	}
}

// readConfig sends the household's time zone, language, country, units and Home
// Assistant's version. The adapter's own unit of temperatures comes first: a command may
// follow as soon as the host has the time zone (#42).
func (a *Adapter) readConfig(ctx context.Context) error {
	cfg, err := a.client.GetConfig(ctx)
	if err != nil {
		return err
	}
	unit := cfg.UnitSystem[platform.UnitTemperature]
	a.unit.Store(&unit)
	if ctx.Err() == nil {
		a.report(func(h platform.Host) {
			h.Home(platform.Home{TimeZone: cfg.TimeZone, Language: cfg.Language, Country: cfg.Country, Units: maps.Clone(cfg.UnitSystem), Version: cfg.Version})
		})
	}
	return nil
}

// readSelf sends Home-Mandate's own Home Assistant user.
func (a *Adapter) readSelf(ctx context.Context) error {
	u, err := a.client.CurrentUser(ctx)
	if err != nil {
		return err
	}
	if ctx.Err() == nil {
		a.report(func(h platform.Host) { h.Account(platform.Account{Subject: u.ID}) })
	}
	return nil
}

// temperatureUnit is the unit of temperatures in Home Assistant's service calls; empty
// until the configuration was read.
func (a *Adapter) temperatureUnit() string {
	if unit := a.unit.Load(); unit != nil {
		return *unit
	}
	return ""
}

// started asks Home Assistant whether it has finished starting, for the directory: before,
// a fetch would take only the entities loaded so far. A state it does not know counts as
// started, with a warning: the gateway does not wait for what it cannot read, and the log
// says so.
func (a *Adapter) started(ctx context.Context) (bool, error) {
	cfg, err := a.client.GetConfig(ctx)
	if err != nil {
		return false, err
	}
	if !cfg.KnownState() {
		a.log.Warn("home assistant did not say whether it has started; not waiting for it", "state", shownState(cfg.State))
	}
	return !cfg.Starting(), nil
}

// shownState is a core state Home Assistant gave, fit for the log.
func shownState(s string) string { return textclean.Clean(s, maxStateShown) }

// retry runs read until it succeeds, waiting twice as long after every failure from
// RetryMin up to readRetryMax; false once ctx ends.
func (a *Adapter) retry(ctx context.Context, failure string, read func(context.Context) error) bool {
	delay := a.cfg.RetryMin
	for {
		err := read(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		a.log.Warn(failure+", retrying", "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay = min(2*delay, readRetryMax)
	}
}
