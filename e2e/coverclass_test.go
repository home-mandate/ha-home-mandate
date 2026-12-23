// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"maps"
	"strings"
	"testing"
	"time"
)

// The class of a cover comes from Home Assistant's entity registry, never from its state
// (#276): a device_class of blind posted to the state of the demo garage door, as anything
// that writes states can, leaves it a gate, in list_devices and in decisions. The agent
// may open covers, not gates, so it may not open the garage door.
func TestForgedCoverClassStaysAGate(t *testing.T) {
	const garage, forgedName = "cover.garage_door", "E2E forged garage"
	original, state := haAttributes(t, garage), haState(t, garage)
	if original["device_class"] != "garage" || state != "closed" {
		t.Fatalf("%s is %q with %v before the test, want closed of the class garage (demo default)", garage, state, original)
	}
	s := session(t, newAgent(t, "Forged cover class", func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-covers", "resource": map[string]any{"category": "cover"}, "actions": []any{"open", "close"}, "decision": "allow"},
		}
	}))
	ready(t, s)
	category := func() string {
		t.Helper()
		list, errText := call(t, s, "list_devices", map[string]any{"search": "garage", "limit": 50})
		if errText != "" {
			t.Fatal(errText)
		}
		devices, _ := list["devices"].([]any)
		for _, d := range devices {
			if dev, _ := d.(map[string]any); dev["entity_id"] == garage {
				name, _ := dev["name"].(string)
				c, _ := dev["category"].(string)
				return name + "/" + c
			}
		}
		return "missing: " + string(mustJSON(t, list))
	}
	if got := category(); !strings.HasSuffix(got, "/gate") {
		t.Fatalf("before: %s, want the gate", got)
	}

	forged := maps.Clone(original)
	forged["device_class"], forged["friendly_name"] = "blind", forgedName
	postHAState(t, garage, state, forged)
	t.Cleanup(func() { postHAState(t, garage, state, original) })
	// The new name makes the gateway fetch: once list_devices shows it, the snapshot has
	// the forged state as well as the state event before it.
	var got string
	eventually(t, "the forged state in the directory", 30*time.Second, func() bool {
		got = category()
		return strings.HasPrefix(got, forgedName+"/")
	})
	if got != forgedName+"/gate" {
		t.Errorf("after the forged class: %s, want the gate", got)
	}
	if _, errText := call(t, s, "perform_action", map[string]any{"entity_id": garage, "action": "open"}); !strings.HasPrefix(errText, "denied") {
		t.Errorf("open the forged garage door = %q, want denied", errText)
	}
	if now := haState(t, garage); now != state {
		t.Errorf("the garage door is %q, want %q", now, state)
	}
}
