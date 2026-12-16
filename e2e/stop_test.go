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
// requests an agent has sent, and a slow device holds up no other request.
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

	var results []<-chan toolResult
	for range requests {
		results = append(results, callAsync(t, s, "perform_action", map[string]any{"entity_id": slowLock, "action": "lock"}))
	}
	time.Sleep(500 * time.Millisecond) // the first calls are with Home Assistant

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
	for i, r := range results {
		if res := awaitResult(t, r); res.errText != "" && res.errText != "denied: emergency_stop" {
			t.Errorf("request %d: %q", i, res.errText)
		}
	}
	if out := cli(t, "", "emergency-stop", "status"); !strings.Contains(out, "on") {
		t.Errorf("status = %q", out)
	}
}
