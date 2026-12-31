// SPDX-License-Identifier: AGPL-3.0-or-later

// Package recorded holds what a real adapter sends and does, for tests of either side of
// the platform contract: a small house as the Home Assistant adapter reports it, and the
// service calls it makes of the commands of the gateway on that house.
//
// The tests of the adapter prove that it still reports and does exactly this; the tests of
// the gateway start from it without the adapter. Together they check what one test checked
// that imported both.
package recorded

import (
	_ "embed"
	"encoding/json"
	"maps"

	"github.com/home-mandate/ha-home-mandate/platform"
)

var (
	//go:embed house.json
	houseJSON []byte
	//go:embed calls.json
	callsJSON []byte
)

// House is the house as the adapter reports it: one device of every category with what it
// can do, more locks, and a switch named Secret. Resources and states are sorted by ID; Rev
// and Started are not set. Each call returns a copy of its own.
func House() platform.Snapshot {
	var s platform.Snapshot
	decode(houseJSON, &s)
	return s
}

// Call is a command on a device of House and what the adapter made of it.
type Call struct {
	Target platform.Target           `json:"target"`
	Action string                    `json:"action"`
	Params map[string]platform.Value `json:"params,omitempty"`
	// ServiceCall is the service call of the adapter, as JSON.
	ServiceCall json.RawMessage `json:"service_call"`
}

// Calls are the commands recorded. Each call returns a copy of its own.
func Calls() []Call {
	var calls []Call
	decode(callsJSON, &calls)
	return calls
}

// ServiceCall is the service call the adapter makes of c, and false if c is none of Calls:
// the ID and the deadline of a command are not compared.
func ServiceCall(c platform.Command) (json.RawMessage, bool) {
	for _, known := range Calls() {
		if known.Target == c.Target && known.Action == c.Action && maps.Equal(known.Params, c.Params) {
			return known.ServiceCall, true
		}
	}
	return nil, false
}

// decode reads a file of this package, which its tests have read before.
func decode(data []byte, v any) {
	if err := json.Unmarshal(data, v); err != nil {
		panic("recorded: " + err.Error())
	}
}
