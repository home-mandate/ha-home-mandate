// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"maps"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// What the operator sees of the covers (#276): which covers are gates for another reason
// than a gate class, and every cover whose category a fetch changes. Both are logged at
// Info when a fetch is taken, only when they change.

const (
	// maxLoggedGates bounds the covers named in "covers counted as gates"; the count says
	// how many there are.
	maxLoggedGates = 20
	// maxLoggedClass bounds a class in the log, in bytes.
	maxLoggedClass = 64
)

// The reasons a cover is a gate without a gate class.
const (
	reasonNoRegistryEntry = "no_registry_entry" // no entry in the entity registry (YAML, template without unique_id)
	reasonNoClass         = "no_class"          // an entry without a class
	reasonUnknownClass    = "unknown_class"     // a class that is no cover class, followed by ":" and the class
)

// gateClassNames are the classes of a cover that close an entrance: a gate for them
// needs no explaining.
var gateClassNames = map[string]bool{"garage": true, "gate": true, "door": true}

// coverChange is a cover whose category a fetch changed.
type coverChange struct {
	id, from, to, class string
}

// gateReasons returns every cover of resources that is a gate for another reason than a
// gate class, with the reason; entities tell which have a registry entry, classes are
// their registry classes.
func gateReasons(resources []platform.Resource, entities []EntityEntry, classes map[string]string) map[string]string {
	registered := make(map[string]bool, len(entities))
	for _, e := range entities {
		registered[e.EntityID] = true
	}
	out := map[string]string{}
	for _, r := range resources {
		class := classes[r.ID]
		switch {
		case r.Category != "gate" || gateClassNames[class]:
		case !registered[r.ID]:
			out[r.ID] = reasonNoRegistryEntry
		case class == "":
			out[r.ID] = reasonNoClass
		default:
			out[r.ID] = reasonUnknownClass + ":" + loggable(class)
		}
	}
	return out
}

// coverChangesLocked returns the covers of resources whose category differs from the one
// the last snapshot sent; classes are their registry classes. The caller holds mu, before
// buildLocked replaces what was sent.
func (d *Directory) coverChangesLocked(resources []platform.Resource, classes map[string]string) []coverChange {
	var out []coverChange
	for _, r := range resources {
		before, ok := d.sent[r.ID]
		if ok && before != r.Category && strings.HasPrefix(r.ID, "cover.") {
			out = append(out, coverChange{id: r.ID, from: before, to: r.Category, class: classes[r.ID]})
		}
	}
	return out
}

// gatesLocked makes gates those of the view and reports whether they differ from the
// last fetch taken. The caller holds mu.
func (d *Directory) gatesLocked(gates map[string]string) (map[string]string, bool) {
	changed := !maps.Equal(d.gates, gates)
	d.gates = gates
	return gates, changed
}

// logCovers logs the covers whose category changed and, if changed, the covers that are
// gates for another reason than a gate class: their count and the first maxLoggedGates
// by ID, each as ID=reason.
func (d *Directory) logCovers(changes []coverChange, gates map[string]string, changed bool) {
	for _, c := range changes {
		d.log.Info("cover category changed", "entity_id", c.id, "from", c.from, "to", c.to, "class", loggable(c.class))
	}
	if !changed {
		return
	}
	ids := slices.Sorted(maps.Keys(gates))
	named := make([]string, 0, min(len(ids), maxLoggedGates))
	for _, id := range ids[:min(len(ids), maxLoggedGates)] {
		named = append(named, id+"="+gates[id])
	}
	d.log.Info("covers counted as gates", "count", len(ids), "covers", strings.Join(named, " "))
}

// loggable is a class from Home Assistant fit for the log: a name (shown) without
// control or format characters or line and paragraph separators, each replaced by
// U+FFFD, at most maxLoggedClass bytes, cut at a character boundary.
func loggable(class string) string {
	s := strings.Map(func(r rune) rune {
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			return utf8.RuneError
		}
		return r
	}, shown(class))
	if len(s) <= maxLoggedClass {
		return s
	}
	cut := maxLoggedClass
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}
