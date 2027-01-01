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
	// FaultHang: the device acts, but the answer does not come until Release or the end of
	// the command, which is then unknown.
	FaultHang Fault = "hang"
)

// ErrUnknownFault refuses a fault that is none of these.
var ErrUnknownFault = errors.New("house: unknown fault")

// executor carries out commands in the house (platform.Executor).
type executor struct{ h *House }

// Execute checks c as the contract wants and carries it out at most once: never after its
// deadline or the end of ctx.
func (e executor) Execute(ctx context.Context, c platform.Command) platform.Result {
	h := e.h
	h.mu.Lock()
	release, result := h.execute(ctx, c)
	h.mu.Unlock()
	if release == nil {
		return result
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	select {
	case <-release:
		return result
	case <-ctx.Done():
		return platform.Result{Outcome: platform.OutcomeUnknown, Detail: "the house did not answer in time"}
	}
}

// execute carries out c; h.mu is held. With a channel the answer is result once it closes.
func (h *House) execute(ctx context.Context, c platform.Command) (release <-chan struct{}, result platform.Result) {
	answer := func(outcome platform.Outcome, detail string) (<-chan struct{}, platform.Result) {
		return nil, platform.Result{Outcome: outcome, Detail: detail}
	}
	switch {
	case ctx.Err() != nil || !time.Now().Before(c.Deadline):
		return answer(platform.OutcomeNotSent, "the time of the command is over")
	case !h.connected:
		return answer(platform.OutcomeNotSent, "the house is away")
	}
	if err := platform.CheckCommand(c, vocabulary{}, time.Now()); err != nil {
		return answer(platform.OutcomeRefusedByAdapter, err.Error())
	}
	if h.seen[c.ID] {
		return answer(platform.OutcomeRefusedByAdapter, "a command with this ID was sent already")
	}
	d := h.device(c.Target.ID)
	if d == nil || d.Identity != c.Target.Identity || d.Category != c.Target.Category {
		return answer(platform.OutcomeRefusedByAdapter, "the target is another device")
	}
	apply, err := effect(d, c)
	if err != nil {
		return answer(platform.OutcomeRefusedByAdapter, err.Error())
	}
	// From here on the command is sent: the house has it.
	c.Params = maps.Clone(c.Params)
	h.seen[c.ID] = true
	h.commands = append(h.commands, c)
	h.changed()
	fault := h.fault
	h.fault = ""
	if d.unavailable || fault == FaultFail {
		return answer(platform.OutcomeRefusedByPlatform, "the device does not answer")
	}
	apply()
	h.reportState(d)
	done := platform.Result{Outcome: platform.OutcomeDone}
	if fault == FaultHang {
		return h.release, done
	}
	return nil, done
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
