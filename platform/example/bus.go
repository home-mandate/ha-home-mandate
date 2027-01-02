// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"context"
	"errors"
	"slices"
	"sync"
)

// The simulated platform: a bus with a few devices, and the client of it that a real adapter
// would have. Nothing here is part of the contract.

// The serial numbers of the devices of NewBus that others name.
const (
	Lamp   = "dimmer-0001"
	Thermo = "thermo-0001"
)

// The account of NewBus that lives in the house and administers it.
const Resident = "anna"

const fullLevel = 255 // the highest level of a dimmer

type kind int

const (
	dimmer kind = iota + 1
	thermometer
)

// device is a device of the bus. Its address can be given to another device; its serial
// number is its own for ever.
type device struct {
	address, serial, name string
	place                 string // the room it is in
	kind                  kind
	level                 int // 0 to fullLevel of a dimmer, tenths of a degree of a thermometer
	reachable             bool
}

type place struct {
	id, name string
	in       string // the place it lies in
	floor    bool
}

type user struct {
	id, name                         string
	admin, active, service, resident bool
}

// setup is everything the bus knows but its accounts.
type setup struct {
	timeZone, language, version string
	account                     string // the one the line is logged in with
	places                      []place
	devices                     []device
}

// event is what the bus tells by itself.
type event int

const (
	levelChanged event = iota + 1 // a level, or whether a device can be reached
	setupChanged                  // a device or a room
)

var (
	errPassword = errors.New("the bus refuses the password")
	errNoBus    = errors.New("the bus does not answer")
	errLost     = errors.New("the connection to the bus was lost")
	errNotSent  = errors.New("not sent")
	errRefused  = errors.New("the bus refuses it")
)

// Bus is the simulated platform. Its methods may be called from any goroutine.
type Bus struct {
	mu       sync.Mutex
	password string
	setup    setup
	users    []user
	line     *line // the only one
	away     bool
	writes   int
	// quiet keeps back the answers to writes, silent every answer; kept are those answers.
	quiet, silent bool
	kept          []message
}

// NewBus returns a bus that takes password.
func NewBus(password string) *Bus {
	return &Bus{password: password,
		setup: setup{timeZone: "Europe/Berlin", language: "de", version: "1.0", account: "gateway",
			places: []place{{id: "ground", name: "Ground floor", floor: true}, {id: "hall", name: "Hall", in: "ground"}},
			devices: []device{{address: "1/1/1", serial: Lamp, name: "Hall lamp", place: "hall", kind: dimmer, reachable: true},
				{address: "1/1/2", serial: Thermo, name: "Hall temperature", place: "hall", kind: thermometer, level: 215, reachable: true}}},
		users: []user{{id: Resident, name: "Anna", admin: true, active: true, resident: true}, {id: "gateway", name: "Gateway", active: true, service: true}}}
}

// SetReachable says whether the bus reaches the device with serial.
func (b *Bus) SetReachable(serial string, reachable bool) {
	b.change(levelChanged, func() { b.find(serial).reachable = reachable })
}

// change changes the bus with fn and tells of it.
func (b *Bus) change(e event, fn func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	fn()
	b.send(message{event: e})
}

// find returns the device with serial, one of no kind if there is none; b.mu is held.
func (b *Bus) find(serial string) *device {
	for i := range b.setup.devices {
		if b.setup.devices[i].serial == serial {
			return &b.setup.devices[i]
		}
	}
	return &device{}
}

// message is an event or the answer to a question: the bus sends both in the order they
// arose.
type message struct {
	event  event
	answer func()
}

// send puts m on the line; b.mu is held. A line that is full is dropped: a reader that
// missed an event must read everything again, which is what it does on a new line.
func (b *Bus) send(m message) {
	if b.line == nil {
		return
	}
	select {
	case b.line.in <- m:
	default:
		b.drop()
	}
}

func (b *Bus) drop() {
	if b.line != nil {
		close(b.line.lost)
		b.line = nil
	}
}

// line is a connection that is logged in.
type line struct {
	bus  *Bus
	in   chan message
	lost chan struct{}
}

// Dial logs in. The line gets every event from now on: on a platform where events are asked
// for, this is where the client asks and waits until that is confirmed.
func (b *Bus) Dial(ctx context.Context, password string) (*line, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	switch {
	case ctx.Err() != nil:
		return nil, ctx.Err()
	case b.away:
		return nil, errNoBus
	case password != b.password:
		return nil, errPassword
	}
	b.drop()
	b.line = &line{bus: b, in: make(chan message, 64), lost: make(chan struct{})}
	return b.line, nil
}

// Close ends the line.
func (l *line) Close() {
	l.bus.mu.Lock()
	defer l.bus.mu.Unlock()
	if l.bus.line == l {
		l.bus.drop()
	}
}

// Next waits for the next event, and hands out the answers that come before it: who asks
// gets one only while somebody reads.
func (l *line) Next() (event, error) {
	for {
		select {
		case <-l.lost:
			return 0, errLost
		case m := <-l.in:
			if m.answer == nil {
				return m.event, nil
			}
			m.answer()
		}
	}
}

// Setup asks for everything but the accounts.
func (l *line) Setup(ctx context.Context) (setup, error) {
	return ask(ctx, l, false, func(b *Bus) (setup, error) {
		s := b.setup
		s.places, s.devices = slices.Clone(s.places), slices.Clone(s.devices)
		return s, nil
	})
}

// Users asks for the accounts.
func (l *line) Users(ctx context.Context) ([]user, error) {
	return ask(ctx, l, false, func(b *Bus) ([]user, error) { return slices.Clone(b.users), nil })
}

// Write sets the level of to. It names the address and the serial number: the bus refuses it
// if another device has the address by now. The error wraps errNotSent if nothing was sent,
// and errRefused if the bus said no; any other leaves open what became of it.
func (l *line) Write(ctx context.Context, to device, level int) error {
	_, err := ask(ctx, l, true, func(b *Bus) (struct{}, error) {
		b.writes++
		d := b.find(to.serial)
		if d.address != to.address || !d.reachable {
			return struct{}{}, errRefused
		}
		d.level = level
		b.send(message{event: levelChanged})
		return struct{}{}, nil
	})
	return err
}

// ask sends a question, which serve answers on the bus, and waits for the answer.
func ask[T any](ctx context.Context, l *line, write bool, serve func(*Bus) (T, error)) (T, error) {
	type answer struct {
		value T
		err   error
	}
	answers := make(chan answer, 1)
	var none T
	if !l.bus.take(ctx, l, write, func() func() {
		v, err := serve(l.bus)
		return func() { answers <- answer{v, err} }
	}) {
		return none, errNotSent
	}
	select {
	case a := <-answers:
		return a.value, a.err
	case <-l.lost:
		return none, errLost
	case <-ctx.Done():
		return none, ctx.Err()
	}
}

// take answers a question from l with what serve returns, later if the bus keeps its
// answers back. It reports whether the question was sent.
func (b *Bus) take(ctx context.Context, l *line, write bool, serve func() func()) bool {
	b.mu.Lock()
	defer b.mu.Unlock()
	if ctx.Err() != nil || b.line != l {
		return false
	}
	m := message{answer: serve()}
	if b.silent || b.quiet && write {
		b.kept = append(b.kept, m)
		return true
	}
	b.send(m)
	return true
}
