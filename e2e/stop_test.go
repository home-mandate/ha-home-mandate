// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"strings"
	"testing"
	"time"
)

// slowLock is a lock of Home Assistant's demo integration. It takes two seconds to lock, as
// a motor does, and Home Assistant answers the call only then. It is locked already, so the
// test changes nothing.
const slowLock = "lock.openable_lock"

// The emergency stop takes effect at once while devices are still at work, however many
// requests an agent has sent, and a slow device holds up no other request. One command
// per device runs at a time and an agent may have one more waiting: the others are
// refused at once with device_busy, and nothing is sent for them.
func TestEmergencyStopWhileDevicesAreAtWork(t *testing.T) {
	const requests = 10
	token := newAgent(t, "Slow lock", func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-slow", "resource": map[string]any{"entity_id": slowLock},
			"actions": []any{"lock", "read"}, "decision": "allow"}}, d["rules"].([]any)...)
	})
	s := session(t, token)
	ready(t, s)
	stopped := false
	t.Cleanup(func() {
		if stopped {
			cli(t, "", "emergency-stop", "off")
		}
	})

	calls := watchCalls(t, slowLock)
	var results []<-chan toolResult
	for range requests {
		results = append(results, callAsync(t, s, "perform_action", map[string]any{"entity_id": slowLock, "action": "lock"}))
	}
	nextCall(t, calls, "the first lock") // the first calls are with Home Assistant

	start := time.Now()
	if _, errText := call(t, s, "get_state", map[string]any{"entity_id": slowLock}); errText != "" {
		t.Errorf("get_state while the lock is at work: %q", errText)
	}
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("get_state waited %s for the lock", took.Round(10*time.Millisecond))
	}

	start = time.Now()
	stopped = true
	cli(t, "", "emergency-stop", "on")
	if took := time.Since(start); took > 1500*time.Millisecond {
		t.Errorf("the emergency stop waited %s for the lock", took.Round(10*time.Millisecond))
	}
	if _, errText := call(t, s, "perform_action", map[string]any{"entity_id": slowLock, "action": "lock"}); errText != "denied: emergency_stop" {
		t.Errorf("request after the stop: %q", errText)
	}
	busy := 0
	for i, r := range results {
		switch res := awaitResult(t, r); res.errText {
		case "", "denied: emergency_stop":
		case "failed: device_busy":
			busy++
		default:
			t.Errorf("request %d: %q", i, res.errText)
		}
	}
	if busy > requests-2 {
		t.Errorf("%d of %d requests device_busy; one runs and one may wait", busy, requests)
	}
	if out := cli(t, "", "emergency-stop", "status"); !strings.Contains(out, "on") {
		t.Errorf("status = %q", out)
	}
}
