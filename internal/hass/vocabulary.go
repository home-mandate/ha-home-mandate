// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"slices"
	"strings"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// domainCategory maps entity domains to categories (SPEC-v0 section 5, column Home
// Assistant). cover is handled separately; everything else is "other".
var domainCategory = map[string]string{
	"light":               "light",
	"switch":              "switch",
	"climate":             "climate",
	"lock":                "lock",
	"alarm_control_panel": "alarm",
	"camera":              "camera",
	"media_player":        "media",
	"sensor":              "sensor",
	"binary_sensor":       "sensor",
	"scene":               "scene",
	"script":              "script",
}

// coverClasses are the device classes of a cover that cannot close an entrance of the
// house: awnings and blinds, curtains, dampers (in a duct), shades and shutters, and
// windows, which close a window, never a way in. Only they are the category cover, exactly
// as Home Assistant writes them. Every other cover is the critical category gate: garage
// doors, gates and doors, a cover without a class, which Home Assistant gives cover groups
// and many template covers, and every class Home Assistant may add or an integration may
// invent, or a misspelt one, as nobody can tell what it closes (#276).
var coverClasses = map[string]bool{
	"awning": true, "blind": true, "curtain": true, "damper": true, "shade": true, "shutter": true, "window": true,
}

// Category returns the category of an entity from its domain and, for a cover, the class
// its entry of the entity registry gives it (RegistryClass.Class): "" for a cover without
// one or without a registry entry. The class of the state attributes never counts, as
// whatever writes states can set it (#276).
func Category(entityID, deviceClass string) string {
	domain, _, _ := strings.Cut(entityID, ".")
	if domain == "cover" {
		if coverClasses[deviceClass] {
			return "cover"
		}
		return "gate"
	}
	if c, ok := domainCategory[domain]; ok {
		return c
	}
	return "other"
}

// nameOf is the name of an entity in state s as the directory has it: its friendly_name,
// fit to be a name (shown); empty if it has none.
func nameOf(s State) string {
	name, _ := s.Attributes["friendly_name"].(string)
	return shown(name)
}

// FloorPrefix marks the floors of Home Assistant among the areas (Home Assistant
// profile): area and floor IDs come from separate registries and can be equal.
const FloorPrefix = "floor:"

// hashLength is the number of hex digits of the hash that ends a reshaped area ID.
const hashLength = 16

// FloorArea is the area identifier of a floor: floor: followed by its ID, reshaped by
// areaIdentifier if that is no area identifier.
func FloorArea(floorID string) string {
	id, _ := areaIdentifier(FloorPrefix, floorID)
	return id
}

// areaIdentifier returns prefix and raw as an area identifier. If prefix+raw is none (too
// long, or with characters other than printable ASCII), it keeps the printable ASCII
// beginning of raw that fits and ends in "~" and a hash of the whole of raw, so that it
// is the same in every fetch and differs from that of every other raw ID; reshaped is
// true then. Nothing is lost: an area is never left out for its ID.
func areaIdentifier(prefix, raw string) (id string, reshaped bool) {
	id = prefix + raw
	if identifier(id, platform.MaxAreaLength) {
		return id, false
	}
	keep := 0
	for keep < len(raw) && raw[keep] >= 0x21 && raw[keep] <= 0x7e {
		keep++
	}
	keep = min(keep, platform.MaxAreaLength-len(prefix)-1-hashLength)
	sum := sha256.Sum256([]byte(raw))
	return prefix + raw[:keep] + "~" + hex.EncodeToString(sum[:])[:hashLength], true
}

// identifier reports whether s is 1 to limit printable ASCII characters without space,
// as platform.Check wants IDs, identities and areas.
func identifier(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// shown is s fit to be a name of the directory: valid UTF-8 of at most
// platform.MaxNameBytes, cut at a character boundary.
func shown(s string) string {
	s = strings.ToValidUTF8(s, "\uFFFD")
	if len(s) <= platform.MaxNameBytes {
		return s
	}
	cut := platform.MaxNameBytes
	for !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut]
}

// ErrMalformedEvent: a state_changed event without the entity_id and new_state Home
// Assistant always sends, or whose new_state is for another entity.
var ErrMalformedEvent = errors.New("hass: malformed state_changed event")

// DecodeStateChanged returns the entity and its new state from the data of a
// state_changed event; state is nil for a removed entity. new_state must be present,
// null for a removed entity.
func DecodeStateChanged(data json.RawMessage) (entityID string, state *State, err error) {
	var d struct {
		EntityID string `json:"entity_id"`
		// NewState is null for a removed entity and never missing.
		NewState json.RawMessage `json:"new_state"`
	}
	if json.Unmarshal(data, &d) != nil || d.NewState == nil || json.Unmarshal(d.NewState, &state) != nil ||
		state != nil && state.EntityID != d.EntityID {
		return "", nil, ErrMalformedEvent
	}
	return d.EntityID, state, nil
}

// directoryOf maps what a fetch read to the directory: every entity that has a state
// and is not disabled is a resource, of the category its domain and its class in classes
// (the registry class of every cover, Category) give it. It also returns the category of
// every resource and the disabled entities, which tell later state events apart, and how
// many area and floor IDs it had to reshape.
func directoryOf(states []State, entities []EntityEntry, classes map[string]string, devices []Device, areaList []Area, floorList []Floor) (
	areas []platform.Area, resources []platform.Resource, known map[string]string, disabled map[string]bool, reshaped int) {
	deviceArea := make(map[string]string, len(devices))
	for _, d := range devices {
		deviceArea[d.ID] = d.AreaID
	}
	entry := make(map[string]EntityEntry, len(entities))
	disabled = map[string]bool{}
	for _, e := range entities {
		entry[e.EntityID] = e
		if e.DisabledBy != "" {
			disabled[e.EntityID] = true
		}
	}
	dir := newAreaDirectory(areaList, floorList)
	known = make(map[string]string, len(states))
	resources = make([]platform.Resource, 0, len(states))
	for _, s := range states {
		if disabled[s.EntityID] {
			continue
		}
		e, registered := entry[s.EntityID]
		// Without a usable registry ID the entity ID is the identity: such an entity
		// cannot be renamed.
		identity := e.ID
		if !registered || !identifier(identity, platform.MaxIDLength) {
			identity = ""
		}
		area := e.AreaID
		if area == "" && e.DeviceID != "" {
			area = deviceArea[e.DeviceID]
		}
		known[s.EntityID] = Category(s.EntityID, classes[s.EntityID])
		resources = append(resources, platform.Resource{ID: s.EntityID, Identity: identity, Name: nameOf(s),
			Category: known[s.EntityID], Areas: dir.of(area)})
	}
	return dir.list(), resources, known, disabled, len(dir.reshaped)
}

// areaDirectory holds the areas and floors of Home Assistant as areas of the directory.
type areaDirectory struct {
	areas map[string]platform.Area
	// source is what each area came from: "area:" or "floor:" and the raw ID.
	source map[string]string
	// clashes are areas whose ID another source already has. They go into the list as
	// well, so that platform.Check refuses the snapshot: which one is meant cannot be told.
	clashes []platform.Area
	clashed map[string]bool
	// reshaped are the sources whose ID areaIdentifier had to reshape.
	reshaped map[string]bool
}

// newAreaDirectory returns the areas and floors. Every area and floor counts: an ID that
// is no area identifier is reshaped (areaIdentifier), an area named twice counts once. A
// floor the floor registry does not list still counts: its ID decides, and it is named by
// it. An area and a floor (or two reshaped IDs) that end up with the same ID are both
// kept, so that the snapshot is refused.
func newAreaDirectory(areaList []Area, floorList []Floor) *areaDirectory {
	floorName := make(map[string]string, len(floorList))
	for _, f := range floorList {
		if f.FloorID != "" {
			floorName[f.FloorID] = f.Name
		}
	}
	d := &areaDirectory{areas: make(map[string]platform.Area, len(areaList)), source: map[string]string{},
		clashed: map[string]bool{}, reshaped: map[string]bool{}}
	for _, a := range areaList {
		if a.AreaID != "" {
			d.add("area:", "", a.AreaID, a.Name)
		}
	}
	floors := map[string]string{}
	for _, a := range areaList {
		if a.AreaID == "" || a.FloorID == "" {
			continue
		}
		id, _ := areaIdentifier("", a.AreaID)
		area := d.areas[id]
		if area.Parent != "" || d.source[id] != "area:"+a.AreaID {
			continue
		}
		floor, seen := floors[a.FloorID]
		if !seen {
			name, ok := floorName[a.FloorID]
			if !ok {
				name = a.FloorID
			}
			floor = d.add("floor:", FloorPrefix, a.FloorID, name)
			floors[a.FloorID] = floor
		}
		area.Parent = floor
		d.areas[id] = area
	}
	return d
}

// add adds the area or floor raw (kind "area:" or "floor:") under its area identifier
// and returns that.
func (d *areaDirectory) add(kind, prefix, raw, name string) string {
	id, reshaped := areaIdentifier(prefix, raw)
	if reshaped {
		d.reshaped[kind+raw] = true
	}
	area := platform.Area{ID: id, Name: shown(name), Floor: kind == "floor:"}
	switch from, ok := d.source[id]; {
	case !ok:
		d.areas[id], d.source[id] = area, kind+raw
	case from != kind+raw && !d.clashed[kind+raw]:
		d.clashed[kind+raw] = true
		d.clashes = append(d.clashes, area)
	}
	return id
}

// of returns the set of areas of an entity in area: the area and its floor. An area
// the area registry does not list is still the entity's area, named by its ID.
func (d *areaDirectory) of(area string) []string {
	if area == "" {
		return nil
	}
	id := d.add("area:", "", area, area)
	a := d.areas[id]
	if a.Parent != "" && d.source[id] == "area:"+area {
		return []string{id, a.Parent}
	}
	return []string{id}
}

// list returns the areas sorted by ID, with the clashes.
func (d *areaDirectory) list() []platform.Area {
	out := make([]platform.Area, 0, len(d.areas)+len(d.clashes))
	for _, a := range d.areas {
		out = append(out, a)
	}
	out = append(out, d.clashes...)
	slices.SortFunc(out, func(a, b platform.Area) int { return strings.Compare(a.ID, b.ID) })
	return out
}
