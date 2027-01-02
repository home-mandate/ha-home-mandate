// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"fmt"
	"log/slog"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/adaptertest"
)

const password = "open-the-bus"

// vocabulary are the categories and actions of the tests, a part of those the gateway knows.
type vocabulary map[string][]string

func (v vocabulary) Category(category string) bool { _, ok := v[category]; return ok }

func (v vocabulary) Action(category, action string) bool {
	for _, a := range v[category] {
		if a == action {
			return true
		}
	}
	return false
}

var known = vocabulary{"light": {"read", "turn_on", "turn_off", "set"}, "sensor": {"read"}, "lock": {"read", "lock", "unlock"}, "other": {"read"}}

func TestTheExampleKeepsTheContract(t *testing.T) {
	adaptertest.Run(t, adaptertest.Config{Vocabulary: known, New: newPlatform})
}

func newPlatform(testing.TB) adaptertest.Platform {
	b := NewBus(password)
	changes, reachable := 0, true
	return adaptertest.Platform{
		Adapter:    New(b, password, slog.New(slog.DiscardHandler)),
		Disconnect: func() { b.setAway(true) },
		Reconnect:  func() { b.setAway(false) },
		ChangeDirectory: func() {
			changes++
			b.change(setupChanged, func() { b.find(Thermo).name = fmt.Sprintf("Thermometer %d", changes) })
		},
		ChangeState: func() { reachable = !reachable; b.SetReachable(Lamp, reachable) },
		Command: platform.Command{Target: platform.Target{ID: Lamp, Identity: LampSerial, Category: "light"}, Action: "set",
			Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}},
		Commands:     b.written,
		HoldCommands: func() func() { return b.hold(&b.quiet) },
		Silent:       func() func() { return b.hold(&b.silent) },
	}
}

// The hooks of the tests. A real adapter has them in the stand-in for its platform.

func (b *Bus) setAway(away bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.away = away
	if away {
		b.drop()
	}
}

func (b *Bus) written() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.writes
}

// hold sets what, which makes the bus keep answers back, until release is called.
func (b *Bus) hold(what *bool) (release func()) {
	b.mu.Lock()
	defer b.mu.Unlock()
	*what = true
	return func() {
		b.mu.Lock()
		defer b.mu.Unlock()
		*what = false
		for _, m := range b.kept {
			b.send(m)
		}
		b.kept = nil
	}
}
