// SPDX-License-Identifier: AGPL-3.0-or-later

// Package example is the smallest adapter that keeps the contract of package platform. It is
// written to be read, together with docs/adapters.md, and it is tested with
// platform/adaptertest as every adapter is. It has the two parts an adapter must have,
// commands (commands.go) and people (people.go); this file holds the connection and what
// it reports.
//
// The platform it connects is a simulated bus with a few devices (bus.go), so that nothing
// here needs a network. A reader may skip it: a real adapter has the client of its platform
// there.
//
// No program uses this package, only tests (internal/boundary).
package example

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"reflect"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Name is the name of the adapter. It never changes.
const Name = "example"

const (
	// retry is the pause before the next try to connect, and before a directory the core
	// refused is sent again. Across a network it would grow with every failure.
	retry = time.Second
	// readTime is how long the bus has to answer what the adapter asks on its own.
	readTime = 10 * time.Second
	// refresh is how often the whole directory is read and sent although nothing changed,
	// so that the core never takes it for too old.
	refresh = platform.MaxDirectoryAge / 3
)

// Adapter connects a Bus to the core.
type Adapter struct {
	bus      *Bus
	password platform.Secret
	log      *slog.Logger
	wake     chan struct{} // the bus changed: read it again

	mu   sync.Mutex
	line *line // nil while there is no connection
	// rev counts the changes of the directory the adapter heard of, and missed is the newest
	// it may not have heard of in full: that of the connection.
	rev, missed uint64
	// known are the devices by ID as the directory of rev has them, nil while it was not read
	// yet. The map is replaced, never changed.
	known map[string]device
}

// New returns an adapter for b.
func New(b *Bus, password platform.Secret, log *slog.Logger) *Adapter {
	return &Adapter{bus: b, password: password, log: log, wake: make(chan struct{}, 1)}
}

// Name names the adapter.
func (a *Adapter) Name() string { return Name }

// Parts are the two parts an adapter must have; without the others the core does without.
func (a *Adapter) Parts() platform.Parts {
	return platform.Parts{Executor: a, Identity: a}
}

// Run keeps a connection to the bus until ctx ends.
func (a *Adapter) Run(ctx context.Context, h platform.Host) error {
	for ctx.Err() == nil {
		err := a.connection(ctx, h)
		if errors.Is(err, errPassword) {
			return fmt.Errorf("%w: %w", platform.ErrCredentialsRefused, err)
		}
		if ctx.Err() == nil {
			a.log.Warn("no connection to the bus", "error", err)
		}
		pause(ctx, retry)
	}
	return ctx.Err()
}

func pause(ctx context.Context, d time.Duration) {
	select {
	case <-ctx.Done():
	case <-time.After(d):
	}
}

// connection is one connection, from the login to its end. This goroutine reads what the
// bus sends; a second one tells the core, as the core may ask the adapter before it takes a
// directory, and that question is only answered while somebody reads.
func (a *Adapter) connection(run context.Context, h platform.Host) error {
	l, err := a.bus.Dial(run, string(a.password))
	if err != nil {
		return err
	}
	ctx, cancel := context.WithCancel(run)
	defer cancel()
	context.AfterFunc(ctx, l.Close)

	a.connected(l)
	a.status(h, true)
	telling := make(chan struct{})
	go func() {
		defer close(telling)
		if err := a.tell(ctx, h, l); err != nil && ctx.Err() == nil {
			a.log.Warn("the bus does not say what it has", "error", err)
			l.Close()
		}
	}()
	err = a.listen(h, l)

	// From here on the other goroutine starts no report; one it is just about to make may still
	// arrive, and the core decides nothing on it. The core hears of the loss at once, also
	// while it still takes the last one. Only the next connection waits for its end.
	a.disconnected()
	cancel()
	if run.Err() == nil {
		a.status(h, false)
	}
	<-telling
	return err
}

// connected takes l as the connection. What changed before it, nobody heard.
func (a *Adapter) connected(l *line) {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rev++
	a.line, a.missed, a.known = l, a.rev, nil
}

func (a *Adapter) disconnected() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.line = nil
}

// send makes one report of what was read on l, unless that connection is lost by now. The
// lock is free again before the core is called: it may ask the adapter meanwhile.
func (a *Adapter) send(l *line, report func()) bool {
	a.mu.Lock()
	still := a.line == l
	a.mu.Unlock()
	if still {
		report()
	}
	return still
}

// changed counts a change of the directory. No command is sent before it was read.
func (a *Adapter) changed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rev++
	a.known = nil
}

// status tells the core of the connection. Only the goroutine of Run calls it, so the
// statuses come in order.
func (a *Adapter) status(h platform.Host, connected bool) {
	a.mu.Lock()
	s := platform.Status{Connected: connected, Behind: a.rev, Missed: a.missed}
	a.mu.Unlock()
	h.Status(s)
}

// listen reads what the bus sends until the connection is lost. An event only says that
// something changed; the other goroutine then reads what there is now.
func (a *Adapter) listen(h platform.Host, l *line) error {
	for {
		e, err := l.Next()
		if err != nil {
			return err
		}
		if e == setupChanged {
			a.changed()
			a.status(h, true)
		}
		select {
		case a.wake <- struct{}{}:
		default: // it is awake already
		}
	}
}

// told is what the core has: the states as last sent, with the directory of rev.
type told struct {
	rev    uint64
	states map[string]platform.State
}

// tell reports to the core until ctx ends or the bus does not answer.
func (a *Adapter) tell(ctx context.Context, h platform.Host, l *line) error {
	again := time.NewTicker(refresh)
	defer again.Stop()
	var last *told // nil: the core needs the whole directory
	for {
		next, err := a.report(ctx, h, l, last)
		if err != nil {
			return err
		}
		if last = next; last == nil {
			pause(ctx, retry)
			continue
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-a.wake:
		case <-again.C:
			last = nil
		}
	}
}

// report reads the bus and sends what the core does not have: everything, or the states
// that changed since last. It returns what the core has now, nil if it asked for the whole.
func (a *Adapter) report(ctx context.Context, h platform.Host, l *line, last *told) (*told, error) {
	a.mu.Lock()
	rev := a.rev // before the question: the answer has every change up to it
	a.mu.Unlock()
	started := time.Now()
	reading, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	s, err := l.Setup(reading)
	if err != nil {
		return nil, err
	}
	now := &told{rev: rev, states: map[string]platform.State{}}
	for _, d := range s.devices {
		now.states[idOf(d)] = stateOf(d)
	}
	current := a.learn(rev, s.devices)
	var ack platform.Ack
	var sent bool
	switch {
	case last == nil || last.rev != rev:
		a.send(l, func() {
			h.Home(platform.Home{TimeZone: s.timeZone, Language: s.language, Version: s.version,
				Units: map[string]string{platform.UnitTemperature: "°C"}})
		})
		a.send(l, func() { h.Account(platform.Account{Subject: s.account}) })
		sent = a.send(l, func() { ack = h.Directory(snapshotOf(s, rev, started)) })
	case !current:
		return last, nil // the devices changed meanwhile: these may be others, read again
	default:
		var u platform.StateUpdate
		for id, st := range now.states {
			if !reflect.DeepEqual(st, last.states[id]) {
				u.States = append(u.States, st)
			}
		}
		if len(u.States) == 0 {
			return last, nil
		}
		sent = a.send(l, func() { ack = h.States(u) })
	}
	if !sent {
		return nil, errLost
	}
	if len(ack.Rejected) > 0 {
		a.log.Warn("the core left something out", "rejected", ack.Rejected)
	}
	if ack.NeedFull {
		return nil, ctx.Err()
	}
	return now, nil
}

// learn keeps the devices of the directory of rev for the commands, and reports whether the
// directory did not change since.
func (a *Adapter) learn(rev uint64, devices []device) bool {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.rev != rev {
		return false
	}
	a.known = make(map[string]device, len(devices))
	for _, d := range devices {
		a.known[idOf(d)] = d
	}
	return true
}

// idOf is the ID of d in the directory. Rules name it, and they hold for whatever device has
// it. So it is made from the serial number, which no other device ever gets, and not from the
// address, which the bus gives to another one.
func idOf(d device) string { return d.serial }

// snapshotOf puts the whole bus in the terms of the contract.
func snapshotOf(s setup, rev uint64, started time.Time) platform.Snapshot {
	out := platform.Snapshot{Rev: rev, Started: started}
	above := map[string]string{}
	for _, p := range s.places {
		above[p.id] = p.in
		out.Areas = append(out.Areas, platform.Area{ID: p.id, Name: p.name, Floor: p.floor, Parent: p.in})
	}
	for _, d := range s.devices {
		r := platform.Resource{ID: idOf(d), Identity: d.serial, Name: d.name, Category: categoryOf(d)}
		// The room and every area above it, however wrong the bus is: areas that lie in each
		// other have no end, and the core refuses them.
		for place := d.place; place != "" && len(r.Areas) <= len(s.places); place = above[place] {
			r.Areas = append(r.Areas, place)
		}
		out.Resources = append(out.Resources, r)
		out.States = append(out.States, stateOf(d))
	}
	return out
}

func categoryOf(d device) string {
	switch d.kind {
	case dimmer:
		return "light"
	case thermometer:
		return "sensor"
	}
	return "other" // a kind this adapter does not know; never a guess
}

// stateOf is the state of d in the names and units of the vocabulary.
func stateOf(d device) platform.State {
	st := platform.State{ID: idOf(d), Available: d.reachable, Readings: map[string]platform.Reading{},
		Caps: map[string]platform.ActionCap{"read": {}}}
	if d.kind == dimmer {
		st.Caps["turn_on"], st.Caps["turn_off"] = platform.ActionCap{}, platform.ActionCap{}
		st.Caps["set"] = platform.ActionCap{Modes: []string{"brightness"}} // and no color
	}
	switch {
	case !d.reachable:
		// The bus still has the last level, but nobody knows whether it holds.
		st.Readings["state"] = platform.Reading{Quality: platform.QualityUnknown}
	case d.kind == dimmer:
		st.Readings["state"] = text(map[bool]string{true: "on", false: "off"}[d.level > 0])
		st.Readings["brightness"] = platform.Reading{Quality: platform.QualityReported, Unit: "%",
			Value: platform.Value{Kind: platform.KindNumber, Number: float64(d.level) * 100 / fullLevel}}
	case d.kind == thermometer:
		r := text(fmt.Sprintf("%.1f", float64(d.level)/10))
		r.Unit = "°C"
		st.Readings["state"] = r
		st.Readings["class"] = text("temperature")
	}
	return st
}

func text(s string) platform.Reading {
	return platform.Reading{Quality: platform.QualityReported, Value: platform.Value{Kind: platform.KindText, Text: s}}
}
