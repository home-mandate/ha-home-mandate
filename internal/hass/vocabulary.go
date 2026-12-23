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

// gateClasses are the device classes of a cover that may close an entrance of the
// house: garage doors, gates, doors, and none at all, which Home Assistant gives cover
// groups and many template covers. They are the critical category gate; every other
// class (blinds, shades, shutters, curtains, awnings, windows, ...) is cover.
var gateClasses = map[string]bool{"garage": true, "gate": true, "door": true, "": true}

// Category returns the category of an entity from its domain and device_class.
func Category(entityID, deviceClass string) string {
	domain, _, _ := strings.Cut(entityID, ".")
	if domain == "cover" {
		if gateClasses[deviceClass] {
			return "gate"
		}
		return "cover"
	}
	if c, ok := domainCategory[domain]; ok {
		return c
	}
	return "other"
}

// categoryOf is the category of an entity in state s.
func categoryOf(s State) string {
	deviceClass, _ := s.Attributes["device_class"].(string)
	return Category(s.EntityID, deviceClass)
}

// FloorPrefix marks the floors of Home Assistant among the areas (Home Assistant
// profile): area and floor IDs come from separate registries and can be equal.
const FloorPrefix = "floor:"

// floorHashLength is the number of hex digits of the hash suffix of a shortened floor ID.
const floorHashLength = 16

// FloorArea is the area identifier of a floor: floor: followed by its ID. A floor ID too
// long for the 64 characters of an area keeps its beginning and ends in a hash of the
// whole ID, so that it is the same in every refresh and differs from every other floor.
func FloorArea(floorID string) string {
	id := FloorPrefix + floorID
	if len(id) <= platform.MaxAreaLength {
		return id
	}
	sum := sha256.Sum256([]byte(floorID))
	keep := platform.MaxAreaLength - len(FloorPrefix) - 1 - floorHashLength
	return FloorPrefix + floorID[:keep] + "~" + hex.EncodeToString(sum[:])[:floorHashLength]
}

// entityIdentity is the identity of an entity that has no usable registry ID: it stays
// as long as the entity ID does. One too long for an identity is hashed.
func entityIdentity(entityID string) string {
	const prefix = "entity:"
	if len(prefix)+len(entityID) <= platform.MaxIDLength {
		return prefix + entityID
	}
	sum := sha256.Sum256([]byte(entityID))
	return "entity~" + hex.EncodeToString(sum[:])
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
// and is not disabled is a resource. It also returns the category of every resource and
// the disabled entities, which tell later state events apart.
func directoryOf(states []State, entities []EntityEntry, devices []Device, areaList []Area, floorList []Floor) (
	areas []platform.Area, resources []platform.Resource, known map[string]string, disabled map[string]bool) {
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
		identity := e.ID
		if !registered || !identifier(identity, platform.MaxIDLength) {
			identity = entityIdentity(s.EntityID)
		}
		area := e.AreaID
		if area == "" && e.DeviceID != "" {
			area = deviceArea[e.DeviceID]
		}
		name, _ := s.Attributes["friendly_name"].(string)
		known[s.EntityID] = categoryOf(s)
		resources = append(resources, platform.Resource{ID: s.EntityID, Identity: identity, Name: shown(name),
			Category: known[s.EntityID], Areas: dir.of(area)})
	}
	return dir.list(), resources, known, disabled
}

// areaDirectory holds the areas and floors of Home Assistant as areas of the directory.
type areaDirectory struct {
	areas map[string]platform.Area
}

// newAreaDirectory returns the areas and floors. An area or floor whose ID is no area
// identifier is left out, and so is a floor whose ID an area has; an area named twice
// counts once. A floor the floor registry does not list still counts: its ID decides,
// and it is named by it.
func newAreaDirectory(areaList []Area, floorList []Floor) areaDirectory {
	floorName := make(map[string]string, len(floorList))
	for _, f := range floorList {
		if f.FloorID != "" {
			floorName[f.FloorID] = f.Name
		}
	}
	d := areaDirectory{areas: make(map[string]platform.Area, len(areaList))}
	for _, a := range areaList {
		if _, twice := d.areas[a.AreaID]; !twice && identifier(a.AreaID, platform.MaxAreaLength) {
			d.areas[a.AreaID] = platform.Area{ID: a.AreaID, Name: shown(a.Name)}
		}
	}
	floors := map[string]platform.Area{}
	for _, a := range areaList {
		area, ok := d.areas[a.AreaID]
		if !ok || a.FloorID == "" || area.Parent != "" {
			continue
		}
		id := FloorArea(a.FloorID)
		if _, clash := d.areas[id]; clash || !identifier(id, platform.MaxAreaLength) {
			continue
		}
		name, ok := floorName[a.FloorID]
		if !ok {
			name = a.FloorID
		}
		floors[id] = platform.Area{ID: id, Name: shown(name), Floor: true}
		area.Parent = id
		d.areas[a.AreaID] = area
	}
	for id, f := range floors {
		d.areas[id] = f
	}
	return d
}

// of returns the set of areas of an entity in area: the area and its floor. An area
// the area registry does not list is still the entity's area, named by its ID; one that
// is no area identifier is left out.
func (d areaDirectory) of(area string) []string {
	if area == "" || !identifier(area, platform.MaxAreaLength) {
		return nil
	}
	a, ok := d.areas[area]
	switch {
	case !ok:
		d.areas[area] = platform.Area{ID: area, Name: area}
		return []string{area}
	case a.Floor:
		return []string{area}
	case a.Parent != "":
		return []string{area, a.Parent}
	}
	return []string{area}
}

// list returns the areas sorted by ID.
func (d areaDirectory) list() []platform.Area {
	out := make([]platform.Area, 0, len(d.areas))
	for _, a := range d.areas {
		out = append(out, a)
	}
	slices.SortFunc(out, func(a, b platform.Area) int { return strings.Compare(a.ID, b.ID) })
	return out
}
