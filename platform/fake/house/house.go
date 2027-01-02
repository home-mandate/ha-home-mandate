// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"context"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Name is the name of the adapter.
const Name = "house"

// Version is the version the house reports.
const Version = "house 1.0"

// resend is how often the house sends the directory and the states again although nothing
// changed, well within platform.MaxDirectoryAge. The household and the account it tells once
// per connection.
const resend = platform.MaxDirectoryAge / 3

// Options are what a house needs to know of its surroundings.
type Options struct {
	// SignInPage is the address SignInPage is served at, and Gateway the origin of the
	// gateway it sends people back to, both without a path. Without them nobody signs in.
	SignInPage, Gateway string
	// Password is everyone's password on the sign-in page; required with SignInPage.
	Password string
}

// The errors of what a test asks of the house.
var (
	ErrAway          = errors.New("house: not connected")
	ErrConnected     = errors.New("house: connected already")
	ErrUnknownDevice = errors.New("house: unknown device")
	ErrUnknownArea   = errors.New("house: unknown area")
	ErrTaken         = errors.New("house: another device has this ID")
	ErrName          = errors.New("house: a name is required")
)

// House is the adapter and the house behind it.
type House struct {
	signIn *signInPage

	mu   sync.Mutex
	host platform.Host // nil before Run and after it
	// connected tells whether the gateway has a connection to the house; a house starts
	// with one as soon as it runs.
	connected bool
	rev       uint64 // the newest change of the directory or the connection
	missed    uint64 // the newest change of the connection, the host may have missed something before it
	areas     []platform.Area
	devices   []*device
	// untold is what the host does not know yet. Run alone tells it, each message made of
	// the house as it is then, so that the directory and the states never contradict each
	// other. wake has an element while there may be something in it.
	untold untold
	told   *platform.Snapshot // the directory the host has, nil if it needs a whole one
	wake   chan struct{}

	fault    Fault
	release  chan struct{} // closed by Release
	lost     chan struct{} // closed when the connection ends, a new one for each
	seen     map[string]bool
	calls    []*Call
	phone    notifications
	board    board
	rejected []platform.Rejection
	// news is closed and replaced with every change a test may wait for.
	news chan struct{}
}

// untold are the messages the host still has to get.
type untold struct {
	home, account, directory bool
	states                   map[*device]bool
}

var _ platform.Adapter = (*House)(nil)

// New returns a house; it is connected as soon as Run is called.
func New(o Options) (*House, error) {
	page, err := newSignInPage(o)
	if err != nil {
		return nil, err
	}
	return &House{signIn: page, connected: true, rev: 1, areas: areas(), devices: devices(), wake: make(chan struct{}, 1),
		release: make(chan struct{}), lost: make(chan struct{}), seen: map[string]bool{}, news: make(chan struct{})}, nil
}

// Name returns the adapter's name.
func (h *House) Name() string { return Name }

// Parts are all a platform can offer but for a frontend: people open the gateway's own UI.
func (h *House) Parts() platform.Parts {
	p := platform.Parts{Executor: executor{h}, Identity: identity{h}, Notifier: notifier{h}, Board: hints{h}, Channels: channels{h},
		Operations: []string{"house.command", "house.notify"}}
	if h.signIn != nil {
		p.SignIn = h.signIn.part(h)
	}
	return p
}

// Run reports the house to host until ctx ends.
func (h *House) Run(ctx context.Context, host platform.Host) error {
	h.mu.Lock()
	h.host = host
	if h.connected {
		h.connect()
	}
	h.mu.Unlock()
	defer func() {
		h.mu.Lock()
		defer h.mu.Unlock()
		h.host = nil
		if h.connected {
			close(h.lost)
			h.lost = make(chan struct{})
		}
	}()
	again := time.NewTicker(resend)
	defer again.Stop()
	for {
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-h.wake:
		case <-again.C:
			h.mu.Lock()
			h.told, h.untold.directory = nil, true // a whole snapshot: an update needs a change
			h.mu.Unlock()
		}
		for send := h.next(); send != nil && ctx.Err() == nil; send = h.next() {
			h.acknowledge(send(host))
		}
	}
}

// next makes the next message, nil if the host knows everything: the household, the
// gateway's own account, the directory, and then states.
func (h *House) next() func(platform.Host) platform.Ack {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case !h.connected:
		return nil
	case h.untold.home:
		h.untold.home = false
		return func(host platform.Host) platform.Ack {
			host.Home(platform.Home{TimeZone: "Europe/Berlin", Language: "en", Country: "DE",
				Units: map[string]string{platform.UnitTemperature: celsius}, Version: Version})
			return platform.Ack{}
		}
	case h.untold.account:
		h.untold.account = false
		return func(host platform.Host) platform.Ack {
			host.Account(platform.Account{Subject: Service})
			return platform.Ack{}
		}
	case h.untold.directory:
		h.untold.directory = false
		return h.directory()
	case len(h.untold.states) > 0:
		u := platform.StateUpdate{}
		for _, d := range h.devices {
			if h.untold.states[d] {
				u.States = append(u.States, d.report())
			}
		}
		h.untold.states = nil
		return func(host platform.Host) platform.Ack { return host.States(u) }
	}
	return nil
}

// directory makes the message that brings the host the directory as it is now: a snapshot
// with the states, or what changed since the one it has. h.mu is held.
func (h *House) directory() func(platform.Host) platform.Ack {
	before := h.told
	now := platform.Snapshot{Rev: h.rev, Started: time.Now(), Areas: slices.Clone(h.areas)}
	for _, d := range h.devices {
		now.Resources = append(now.Resources, d.resource())
	}
	h.told = &now
	if before == nil {
		full := now
		for _, d := range h.devices {
			full.States = append(full.States, d.report())
		}
		h.untold.states = nil
		return func(host platform.Host) platform.Ack { return host.Directory(full) }
	}
	u := platform.Update{From: before.Rev, To: now.Rev, Started: now.Started, SetAreas: true, Areas: slices.Clone(now.Areas)}
	for i, r := range now.Resources {
		if !slices.ContainsFunc(before.Resources, func(b platform.Resource) bool { return reflect.DeepEqual(b, r) }) {
			u.Changed = append(u.Changed, r)
			h.untell(h.devices[i]) // under another ID it has no state yet
		}
	}
	for _, b := range before.Resources {
		if h.device(b.ID) == nil {
			u.Removed = append(u.Removed, b.ID)
		}
	}
	return func(host platform.Host) platform.Ack { return host.Changed(u) }
}

// acknowledge keeps what the host refused, and sends the whole directory if it asks.
func (h *House) acknowledge(ack platform.Ack) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.rejected = append(h.rejected, ack.Rejected...)
	if ack.NeedFull {
		h.told, h.untold.directory = nil, true
		h.rouse()
	}
}

// untell makes Run tell the host the state of d; h.mu is held.
func (h *House) untell(d *device) {
	if h.untold.states == nil {
		h.untold.states = map[*device]bool{}
	}
	h.untold.states[d] = true
}

// rouse makes Run look for something to tell.
func (h *House) rouse() {
	select {
	case h.wake <- struct{}{}:
	default: // it will look anyway
	}
}

// connect tells the host of a new connection, and then everything again: the status
// first. h.mu is held.
func (h *House) connect() {
	h.connected = true
	h.rev++
	h.missed = h.rev
	h.told, h.untold = nil, untold{home: true, account: true, directory: true}
	if h.host != nil {
		h.host.Status(platform.Status{Connected: true, Behind: h.rev, Missed: h.missed})
	}
	h.rouse()
	h.changed()
}

// Disconnect ends the connection: the gateway hears nothing and reaches nothing until
// Reconnect.
func (h *House) Disconnect() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.connected {
		return ErrAway
	}
	h.connected = false
	close(h.lost)
	h.rev++
	h.missed = h.rev
	if h.host != nil {
		h.host.Status(platform.Status{Behind: h.rev, Missed: h.missed})
	}
	h.changed()
	return nil
}

// Reconnect brings the connection back.
func (h *House) Reconnect() error {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.connected {
		return ErrConnected
	}
	h.lost = make(chan struct{})
	h.connect()
	return nil
}

// device is the device id, nil if there is none; h.mu is held.
func (h *House) device(id string) *device {
	i := slices.IndexFunc(h.devices, func(d *device) bool { return d.ID == id })
	if i < 0 {
		return nil
	}
	return h.devices[i]
}

// reportState tells the host the state of d; h.mu is held.
func (h *House) reportState(d *device) {
	h.untell(d)
	h.rouse()
	h.changed()
}

// reportDirectory tells the host the directory after a change; h.mu is held.
func (h *House) reportDirectory() {
	h.rev++
	h.untold.directory = true
	if h.connected && h.host != nil {
		h.host.Status(platform.Status{Connected: true, Behind: h.rev, Missed: h.missed})
	}
	h.rouse()
	h.changed()
}

// RenameDevice gives the device id another name, and with newID another ID as well, under
// which it is the same device (its identity stays).
func (h *House) RenameDevice(id, name, newID string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(id)
	switch {
	case d == nil:
		return fmt.Errorf("%w: %q", ErrUnknownDevice, id)
	case name == "":
		return ErrName
	case newID != "" && newID != id && h.device(newID) != nil:
		return fmt.Errorf("%w: %q", ErrTaken, newID)
	}
	d.Name = name
	if newID != "" {
		d.ID = newID
	}
	h.reportDirectory()
	return nil
}

// RenameArea gives the area id another name.
func (h *House) RenameArea(id, name string) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	i := slices.IndexFunc(h.areas, func(a platform.Area) bool { return a.ID == id })
	switch {
	case i < 0:
		return fmt.Errorf("%w: %q", ErrUnknownArea, id)
	case name == "":
		return ErrName
	}
	h.areas = slices.Clone(h.areas)
	h.areas[i].Name = name
	h.reportDirectory()
	return nil
}

// SetAvailable says whether the house reaches the device id.
func (h *House) SetAvailable(id string, available bool) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	d := h.device(id)
	if d == nil {
		return fmt.Errorf("%w: %q", ErrUnknownDevice, id)
	}
	d.unavailable = !available
	h.reportState(d)
	return nil
}

// Next makes f happen to the next command that is sent.
func (h *House) Next(f Fault) error {
	if f != FaultFail && f != FaultHang {
		return fmt.Errorf("%w: %q", ErrUnknownFault, f)
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	h.fault = f
	return nil
}

// Release lets the commands that hang answer.
func (h *House) Release() {
	h.mu.Lock()
	defer h.mu.Unlock()
	close(h.release)
	h.release = make(chan struct{})
}

// States are the states of all devices now, by ID.
func (h *House) States() map[string]platform.State {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make(map[string]platform.State, len(h.devices))
	for _, d := range h.devices {
		out[d.ID] = d.report()
	}
	return out
}

// Rejected is what the core refused of the directory and the states: nothing, unless the
// house or the core is wrong.
func (h *House) Rejected() []platform.Rejection {
	h.mu.Lock()
	defer h.mu.Unlock()
	return slices.Clone(h.rejected)
}

// News returns a channel that is closed with the next change of the house: take it, look,
// and wait for it if what you look for is not there yet.
func (h *House) News() <-chan struct{} {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.news
}

// changed tells whoever waits for News; h.mu is held.
func (h *House) changed() {
	close(h.news)
	h.news = make(chan struct{})
}
