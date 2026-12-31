// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"encoding/json"
	"strings"
	"testing"
)

// Identifiers by SPEC-v0 section 3.4 (#238 step 4b): an entity_id is 1 to 255, an area 1
// to 64 printable ASCII characters without space.

// idOf is an identifier of n characters that begins with prefix, filled with characters
// JSON, logs and texts must escape or keep apart.
func idOf(prefix string, n int) string {
	fill := `"\<>&%/~!` + "`"
	var b strings.Builder
	b.WriteString(prefix)
	for i := 0; b.Len() < n; i++ {
		b.WriteByte(fill[i%len(fill)])
	}
	return b.String()[:n]
}

// Entity IDs outside the pattern.
func badEntityIDs() map[string]string {
	return map[string]string{
		"empty": "", "256 characters": idOf("switch.", 256), "space": "switch.a b", "non-ASCII": "switch.küche",
		"control character": "switch.a\x01", "DEL": "switch.a\x7f", "tab": "switch.a\tb",
	}
}

// Every entity ID of the pattern is looked up as it is: one the catalog has is read and
// acted on, one it does not have is not_found as before. One outside the pattern is
// not_found too, without an audit entry, as it is no identifier an entry could hold.
func TestEntityIDsOfTheSpecification(t *testing.T) {
	h := newHarness(t, readAll)
	s := h.session()
	for _, id := range []string{"x", idOf("s", 64), idOf("s", 65), idOf("switch.", 255), "Kitchen_Light", "1/2/3", "0x00000000000004D2/1"} {
		h.catalog.put(testDevice{EntityID: id, Category: "switch", State: "on"})
		out, errText := h.call(s, "get_state", map[string]any{"entity_id": id})
		if errText != "" || out["entity_id"] != id || out["state"] != "on" {
			t.Errorf("get_state %q (%d): %v, %q", id, len(id), out, errText)
		}
		if got := path(h.lastEntry(), "request", "resource", "entity_id"); got != id {
			t.Errorf("audit entry of %q names %v", id, got)
		}
		if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": id, "action": "turn_off"}); errText != "denied: no_match" {
			t.Errorf("perform_action %q with a mandate to read only: %q, want denied: no_match", id, errText)
		}
	}
	for _, id := range []string{"kitchen_light", idOf("light.", 255), "light.x"} {
		if _, errText := h.call(s, "get_state", map[string]any{"entity_id": id}); errText != "not_found" {
			t.Errorf("get_state unknown %q: %q, want not_found", id, errText)
		}
	}
	for name, id := range badEntityIDs() {
		before := len(h.entries())
		for tool, args := range map[string]map[string]any{
			"get_state":      {"entity_id": id},
			"perform_action": {"entity_id": id, "action": "turn_on"},
		} {
			if _, errText := h.call(s, tool, args); errText != "not_found" {
				t.Errorf("%s %s: %q, want not_found", tool, name, errText)
			}
		}
		if after := len(h.entries()); after != before {
			t.Errorf("%s: %d audit entries added, want none", name, after-before)
		}
	}
	// The other arguments are checked first, as before.
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "switch.a b", "action": "Turn On"}); !strings.HasPrefix(errText, "invalid_params") {
		t.Errorf("bad action and bad entity: %q, want invalid_params", errText)
	}
}

// The audit log holds an entity ID with quotes, backslashes and markup as it is, escaped by
// JSON, line by line.
func TestWideEntityIDsKeepTheAuditLogIntact(t *testing.T) {
	h := newHarness(t, readAll)
	id := idOf(`switch."\n`, 255)
	h.catalog.put(testDevice{EntityID: id, Category: "switch", State: "on"})
	if _, errText := h.call(h.session(), "get_state", map[string]any{"entity_id": id}); errText != "" {
		t.Fatal(errText)
	}
	lines := strings.Split(strings.TrimSpace(h.auditLog()), "\n")
	var e map[string]any
	if err := json.Unmarshal([]byte(lines[len(lines)-1]), &e); err != nil || path(e, "request", "resource", "entity_id") != id {
		t.Errorf("last line %q: %v", lines[len(lines)-1], err)
	}
}

// The cursor takes every entity ID of the pattern; one outside it is invalid_params as
// before. An area filter outside its pattern matches nothing: an empty page, as for an
// area nobody has.
func TestListFiltersByTheIDPatterns(t *testing.T) {
	h := newHarness(t, readAll)
	s := h.session()
	area := idOf("a", 64)
	h.catalog.put(testDevice{EntityID: "switch.wide", Category: "switch", State: "on", Areas: []string{area}})
	for _, tool := range []string{"list_devices", "list_my_permissions"} {
		for _, cursor := range []string{"x", idOf("switch.", 255)} {
			if _, errText := h.call(s, tool, map[string]any{"cursor": cursor}); errText != "" {
				t.Errorf("%s cursor of %d: %q", tool, len(cursor), errText)
			}
		}
		for name, cursor := range badEntityIDs() {
			if cursor == "" {
				continue // no cursor: the first page
			}
			if _, errText := h.call(s, tool, map[string]any{"cursor": cursor}); !strings.HasPrefix(errText, "invalid_params") {
				t.Errorf("%s cursor %s: %q, want invalid_params", tool, name, errText)
			}
		}
		out, errText := h.call(s, tool, map[string]any{"area": area})
		if errText != "" || out["total"] != 1.0 {
			t.Errorf("%s area of 64: %v, %q", tool, out, errText)
		}
		for name, a := range map[string]string{"65 characters": idOf("a", 65), "300 characters": idOf("a", 300), "space": "living room",
			"non-ASCII": "küche", "control character": "kitchen\x00", "unknown": "attic"} {
			out, errText := h.call(s, tool, map[string]any{"area": a})
			if errText != "" || out["total"] != 0.0 {
				t.Errorf("%s area %s: %v, %q, want an empty page", tool, name, out, errText)
			}
		}
	}
}
