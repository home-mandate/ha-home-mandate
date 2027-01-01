// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Fault is what goes wrong with the next command.
type Fault string

// The faults.
const (
	// FaultFail: the device refuses, nothing changes.
	FaultFail Fault = "fail"
	// FaultHang: the device acts, but the answer does not come until Release. If the command
	// or the connection ends before, its outcome is unknown.
	FaultHang Fault = "hang"
)

// ErrUnknownFault refuses a fault that is none of these.
var ErrUnknownFault = errors.New("house: unknown fault")

// Call is one command the core handed to the house.
type Call struct {
	Command platform.Command `json:"command"`
	// Sent: the house has the command, whatever became of it. Without it the executor
	// refused the command (also one it got twice) or its time was over: nothing the core
	// should ever let happen while the house is there.
	Sent bool `json:"sent"`
	// Outcome and Detail are the answer, empty as long as there is none.
	Outcome platform.Outcome `json:"outcome"`
	Detail  string           `json:"detail"`
}

// executor carries out commands in the house (platform.Executor).
type executor struct{ h *House }

// Execute checks c as the contract wants and carries it out at most once: never after its
// deadline or the end of ctx. Every call is kept with its answer (Calls).
func (e executor) Execute(ctx context.Context, c platform.Command) platform.Result {
	h := e.h
	h.mu.Lock()
	c.Params = maps.Clone(c.Params) // the core's own, which it may change
	call := &Call{Command: c}
	h.calls = append(h.calls, call)
	sent, hangs, result := h.execute(ctx, c)
	call.Sent = sent
	if !hangs {
		call.Outcome, call.Detail = result.Outcome, result.Detail
	}
	release, lost := h.release, h.lost
	h.changed()
	h.mu.Unlock()
	if !hangs {
		return result
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	select {
	case <-release:
	case <-lost:
		result = platform.Result{Outcome: platform.OutcomeUnknown, Detail: "the connection was lost before the answer"}
	case <-ctx.Done():
		result = platform.Result{Outcome: platform.OutcomeUnknown, Detail: "the house did not answer in time"}
	}
	h.mu.Lock()
	defer h.mu.Unlock()
	call.Outcome, call.Detail = result.Outcome, result.Detail
	h.changed()
	return result
}

// execute carries out c; h.mu is held. It tells whether the house has the command, and
// whether its answer, result, has to wait.
func (h *House) execute(ctx context.Context, c platform.Command) (sent, hangs bool, result platform.Result) {
	refused := func(why string) (bool, bool, platform.Result) {
		return false, false, platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: why}
	}
	switch {
	case ctx.Err() != nil || !time.Now().Before(c.Deadline):
		return false, false, platform.Result{Outcome: platform.OutcomeNotSent, Detail: "the time of the command is over"}
	case h.away():
		return false, false, platform.Result{Outcome: platform.OutcomeNotSent, Detail: "the house is away"}
	}
	if err := platform.CheckCommand(c, vocabulary{}, time.Now()); err != nil {
		return refused(err.Error())
	}
	if h.seen[c.ID] {
		return refused("a command with this ID was sent already")
	}
	d := h.device(c.Target.ID)
	if d == nil || d.Identity != c.Target.Identity || d.Category != c.Target.Category {
		return refused("the target is another device")
	}
	apply, err := effect(d, c)
	if err != nil {
		return refused(err.Error())
	}
	// From here on the command is sent: the house has it.
	h.seen[c.ID] = true
	fault := h.fault
	h.fault = ""
	if d.unavailable || fault == FaultFail {
		return true, false, platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "the device does not answer"}
	}
	apply()
	h.reportState(d)
	return true, fault == FaultHang, platform.Result{Outcome: platform.OutcomeDone}
}

// Calls are all commands the core handed to the house, in order, also those it refused.
func (h *House) Calls() []Call {
	h.mu.Lock()
	defer h.mu.Unlock()
	out := make([]Call, len(h.calls))
	for i, call := range h.calls {
		out[i] = *call
		out[i].Command.Params = maps.Clone(call.Command.Params)
	}
	return out
}

// Commands are the commands the house was sent, in order, also those that failed.
func (h *House) Commands() []platform.Command {
	var out []platform.Command
	for _, call := range h.Calls() {
		if call.Sent {
			out = append(out, call.Command)
		}
	}
	return out
}

// number is the whole number c gives for the parameter name, within min and max.
func number(c platform.Command, name string, low, high float64) (float64, error) {
	v, ok := c.Params[name]
	if !ok || v.Kind != platform.KindNumber || v.Number != math.Trunc(v.Number) {
		return 0, fmt.Errorf("parameter %s is missing or no whole number", name)
	}
	if v.Number < low || v.Number > high {
		return 0, fmt.Errorf("parameter %s is out of range", name)
	}
	return v.Number, nil
}

// only refuses parameters other than names.
func only(c platform.Command, names ...string) error {
	for name := range c.Params {
		if !slices.Contains(names, name) {
			return fmt.Errorf("unexpected parameter %q", name)
		}
	}
	return nil
}

// words are the states the actions without parameters lead to.
var words = map[string]map[string]string{
	light: {"turn_on": "on", "turn_off": "off"},
	lock:  {"lock": "locked", "unlock": "unlocked"},
	gate:  {"open": "open", "close": "closed"},
	cover: {"open": "open", "close": "closed"},
	media: {"turn_on": "idle", "turn_off": "off", "play": "playing", "pause": "paused"},
}

// effect is what c does to d, or an error if the house does not take its parameters.
func effect(d *device, c platform.Command) (func(), error) {
	if c.Action == "read" {
		return nil, errors.New("a read is no command")
	}
	if word, ok := words[d.Category][c.Action]; ok {
		return func() { d.become(word) }, only(c)
	}
	switch c.Action {
	case "stop":
		return func() {}, only(c) // the blind moves at once: it stands still already
	case "set":
		return lamp(d, c)
	case "set_position":
		n, err := number(c, "position", 0, full)
		return func() { d.move(n) }, errors.Join(err, only(c, "position"))
	case "set_volume":
		n, err := number(c, "volume", 0, full)
		return func() { d.set("volume", n, percent) }, errors.Join(err, only(c, "volume"))
	case "set_temperature":
		n, err := number(c, "temperature", minSetpoint*perDegree, maxSetpoint*perDegree)
		return func() { d.set("setpoint", n/perDegree, celsius) }, errors.Join(err, only(c, "temperature"))
	case "set_mode":
		mode := c.Params["mode"].Text
		if !slices.Contains(capabilities[climate]["set_mode"].Modes, mode) {
			return nil, errors.New("unknown mode")
		}
		return func() { d.state = mode }, only(c, "mode")
	}
	return nil, fmt.Errorf("no such action: %s", c.Action)
}

// become gives d the state word, with the position that goes with it.
func (d *device) become(word string) {
	d.state = word
	switch word {
	case "open":
		d.set("position", full, percent)
	case "closed":
		d.set("position", 0, percent)
	case "off":
		if d.Category == light {
			d.unset("brightness", "color_temp_kelvin")
			d.texts = nil
		}
	}
}

// move puts the blind to position.
func (d *device) move(position float64) {
	d.state = "open"
	if position == 0 {
		d.state = "closed"
	}
	d.set("position", position, percent)
}

// lamp sets the brightness and the color temperature of a lamp; brightness 0 is off.
func lamp(d *device, c platform.Command) (func(), error) {
	if err := only(c, "brightness", "color_temp_kelvin"); err != nil {
		return nil, err
	}
	if len(c.Params) == 0 {
		return nil, errors.New("nothing to set")
	}
	values := map[string]quantity{}
	for name, r := range map[string]struct {
		low, high float64
		unit      string
	}{"brightness": {0, full, percent}, "color_temp_kelvin": {minKelvin, maxKelvin, kelvin}} {
		if _, ok := c.Params[name]; !ok {
			continue
		}
		n, err := number(c, name, r.low, r.high)
		if err != nil {
			return nil, err
		}
		values[name] = quantity{n, r.unit}
	}
	return func() {
		if b, ok := values["brightness"]; ok && b.value == 0 {
			d.become("off")
			return
		}
		d.state = "on"
		for name, q := range values {
			d.set(name, q.value, q.unit)
		}
		mode := "brightness"
		if _, ok := d.numbers["color_temp_kelvin"]; ok {
			mode = "color_temp"
		}
		d.texts = map[string]string{"color_mode": mode}
	}, nil
}
