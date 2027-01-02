// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"context"
	"errors"
	"math"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Execute carries out one command: it is checked, sent once, and answered with what is
// known then.
func (a *Adapter) Execute(ctx context.Context, c platform.Command) platform.Result {
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	a.mu.Lock()
	l, known := a.line, a.known
	a.mu.Unlock()
	if l == nil || known == nil {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "no connection, or its devices are not read yet"}
	}
	d, ok := known[c.Target.ID]
	if !ok || d.serial != c.Target.Identity || categoryOf(d) != c.Target.Category {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: "not the device the command is for"}
	}
	level, ok := levelOf(d, c)
	if !ok {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: "nothing the bus can do"}
	}
	if ctx.Err() != nil || !time.Now().Before(c.Deadline) {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "its time was over"}
	}
	return resultOf(l.Write(ctx, d, level))
}

// levelOf is the level that carries out c on d, false if the bus cannot do what c says. Of
// its levels brightness gets the nearest: every whole percent has one of its own, which
// reads back as that percent when rounded.
func levelOf(d device, c platform.Command) (int, bool) {
	if d.kind != dimmer {
		return 0, false
	}
	switch {
	case c.Action == "turn_on" && len(c.Params) == 0:
		return fullLevel, true
	case c.Action == "turn_off" && len(c.Params) == 0:
		return 0, true
	case c.Action == "set" && len(c.Params) == 1:
		v := c.Params["brightness"] // without one its kind is ""
		if v.Kind != platform.KindNumber || v.Number != math.Trunc(v.Number) || v.Number < 0 || v.Number > 100 {
			return 0, false
		}
		return int(math.Round(v.Number * fullLevel / 100)), true
	}
	return 0, false
}

// resultOf says what became of a command. What is not certain is unknown.
func resultOf(err error) platform.Result {
	switch {
	case err == nil:
		return platform.Result{Outcome: platform.OutcomeDone}
	case errors.Is(err, errNotSent):
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: err.Error()}
	case errors.Is(err, errRefused):
		return platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: err.Error()}
	}
	return platform.Result{Outcome: platform.OutcomeUnknown, Detail: err.Error()}
}
