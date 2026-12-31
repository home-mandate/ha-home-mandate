// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"slices"
	"strings"
	"testing"
	"unicode"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// oldSuggestCritical is SuggestCritical as it was on main 7ecc359, on the class and
// the name as attributes, copied unchanged but for its name and the device: the oracle of #238
// step 2b.
func oldSuggestCritical(entityID, category string, attrs map[string]any) bool {
	if !suggestCategories[category] {
		return false
	}
	if class, _ := attrs["device_class"].(string); suggestClasses[class] {
		return true
	}
	name, _ := attrs["friendly_name"].(string)
	for _, text := range []string{name, entityID} {
		for _, word := range strings.FieldsFunc(strings.ToLower(text), func(r rune) bool { return !unicode.IsLetter(r) }) {
			if suggestWords[word] ||
				slices.ContainsFunc(gateEnds, func(end string) bool { return strings.HasSuffix(word, end) }) ||
				slices.ContainsFunc(suggestParts, func(part string) bool { return strings.Contains(word, part) }) {
				return true
			}
		}
	}
	return false
}

// SuggestCritical on a device proposes what it proposed on the attributes, for every
// class, name and state. An attribute that is no text is no reading (the adapter's part).
func TestSuggestCriticalAsBefore(t *testing.T) {
	classes := []any{nil, "window", "door", "garage", "", 5.0, true, []any{"window"}, "WINDOW"}
	names := []any{nil, "Haustür", "Kaffee", "Gartentor", 7.0, ""}
	categories := map[string][]string{"switch.relay": {"switch"}, "cover.bath": {"cover", "gate"}, "script.open_door": {"script"},
		"light.door": {"light"}, "number.gate_x": {"other"}, "person.tor": {"other"}}
	for id, of := range categories {
		for _, class := range classes {
			for _, name := range names {
				attrs := map[string]any{"device_class": class, "friendly_name": name}
				shown, _ := name.(string)
				d := Device{EntityID: id, Name: shown, Available: true, Readings: map[string]platform.Reading{"state": text("on")}}
				if class, ok := class.(string); ok {
					d.Readings["class"] = text(class)
				}
				for _, d.Category = range of {
					for _, d.Available = range []bool{true, false} {
						if got, want := SuggestCritical(d), oldSuggestCritical(id, d.Category, attrs); got != want {
							t.Errorf("%s %s %v %v: SuggestCritical = %v, before %v", id, d.Category, class, name, got, want)
						}
					}
				}
			}
		}
	}
}
