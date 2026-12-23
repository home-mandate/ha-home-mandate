// SPDX-License-Identifier: AGPL-3.0-or-later

// Package catalog is the resource directory as the PEP sees it: category and areas of
// every device in the vocabulary of SPEC-v0 section 5. The PEP takes both from here,
// never from the agent.
//
// The directory comes from an adapter as a platform.Host (host.go): snapshots and updates
// of resources and areas, checked with platform.Check, and the adapter's status. The
// states of the entities still come from Home Assistant directly (StateSink, HandleEvent)
// until they move to the platform as well (#238). A device is a resource that has a state.
// Until the first snapshot is taken the catalog is empty, so every request is denied.
package catalog

import (
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Area is an area with its name, for the UI: a room, a floor or another area of the
// platform.
type Area struct {
	ID   string
	Name string
	// Floor is true for a floor.
	Floor bool
	// FloorID is the area ID of the floor an area that is no floor lies on; empty if none.
	FloorID string
}

// Room is the area in a set of areas that is no floor, as Home Assistant marks floors
// (hass.FloorPrefix); empty if there is none.
func Room(areas []string) string {
	for _, a := range areas {
		if !strings.HasPrefix(a, hass.FloorPrefix) {
			return a
		}
	}
	return ""
}

// Device is an entity as the PEP sees it.
type Device struct {
	EntityID string
	Category string
	// Areas is the set of areas (SPEC-v0 section 3.4): its room, then its floor; nil if
	// it has none.
	Areas []string
	// Critical is true if the household marked the entity as critical: every action on
	// it except read then needs a confirmation or allow_critical (SPEC-v0 section 4).
	Critical bool
	// Formers are former IDs of a renamed entity that a human has not resolved yet: rules
	// on them keep applying to it, the stricter evaluation wins.
	Formers    []string
	State      string
	Attributes map[string]any
}

// Catalog is the household's devices: the directory from the adapter with the states
// from Home Assistant, kept current by events.
type Catalog struct {
	log *slog.Logger

	mu sync.RWMutex
	// has: a snapshot was taken. dir are its resources by ID, areas its areas sorted by
	// ID, floors the IDs of its floors, rev its revision and loaded its start.
	has    bool
	dir    map[string]platform.Resource
	areas  []Area
	floors map[string]bool
	rev    uint64
	loaded time.Time
	// sent is the last snapshot taken, as the adapter sent it: the base of the next
	// update; base is false once an update or a snapshot was refused, so that only a
	// snapshot makes the catalog current again (needFull).
	sent     platform.Snapshot
	base     bool
	needFull bool
	// rejected are the resources the last snapshot left out, logged when they change.
	rejected []platform.Rejection
	// connected and behind are the adapter's last status: while behind is beyond rev,
	// a change is not in the snapshot yet, or events may be missing from it, and nothing
	// is decided on it. A new catalog has no confirmed connection.
	connected bool
	behind    uint64

	// states are the states of the entities, devices the resources that have one.
	states  map[string]hass.State
	devices map[string]Device
	// marks are the entities the household marked as critical; nil: none.
	marks interface{ Critical(entityID string) bool }
	// While a fetch reads, state changes are also kept here and applied on top of the
	// states it read (staged), so that an older read never overwrites a newer event.
	refreshing bool
	pending    []stateChange
	staged     []hass.State
	hasStaged  bool
	// renames are the renames found since the last snapshot was reported.
	renames []Rename
	// aliases keeps renames until a human resolves them; nil: renames are only reported.
	aliases   Aliases
	onRefresh func([]Rename)

	now func() time.Time
}

// MaxAge is the age of the snapshot beyond which the catalog is not ready: the adapter
// reads the directory only now and then, and events cannot tell that none was missed.
const MaxAge = 30 * time.Minute

// Rename is an entity ID that Home Assistant changed. Rules and marks name entities by
// ID, so they no longer apply to the renamed entity (decision H-E1: report, never rewrite).
type Rename struct {
	Old string
	New string
	// Identity is the identity of the resource (platform.Resource) the rename was found
	// by: the registry ID of Home Assistant.
	Identity string
}

// maxRenames bounds the renames kept between two reports.
const maxRenames = 1000

// OnRefresh sets fn to run after every snapshot or update taken, with the renames it
// brought (possibly none: the directory may have changed in other ways). fn runs on the
// adapter's goroutine and may block it; call OnRefresh before the adapter runs. For the
// Home Assistant adapter fn runs while its fetch lock is held (inside
// hass.Directory.Refresh): it must not call Refresh or Run of the adapter, which would
// deadlock. Status updates and events do not wait for that lock.
func (c *Catalog) OnRefresh(fn func(renames []Rename)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onRefresh = fn
}

// New returns an empty catalog; an adapter fills it (Directory). It is not ready before
// the adapter reports a connection whose subscriptions are confirmed.
func New(log *slog.Logger) *Catalog {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Catalog{log: log, devices: map[string]Device{}, states: map[string]hass.State{}, now: time.Now}
}

// Ready reports whether decisions can be made on the catalog: a snapshot was taken and
// none refused since, it covers every change the adapter reported, it is at most MaxAge
// old, the adapter is connected, and no rename is about to be forgotten.
func (c *Catalog) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.has && !c.needFull && c.connected && c.rev >= c.behind && c.now().Sub(c.loaded) <= MaxAge &&
		(c.aliases == nil || !c.aliases.Overflowing())
}

// Lookup returns a copy of the device with entityID.
func (c *Catalog) Lookup(entityID string) (Device, bool) {
	c.mu.RLock()
	defer c.mu.RUnlock()
	d, ok := c.devices[entityID]
	if !ok {
		return Device{}, false
	}
	return c.marked(clone(d)), true
}

// Aliases are the renames a human has not resolved yet (Renames).
type Aliases interface {
	Hold(Rename) bool
	Observe([]platform.Resource) []Rename
	Formers(entityID string) []string
	// Overflowing: more renames wait to be stored than can be held.
	Overflowing() bool
}

// SetAliases sets where renames are kept until a human resolves them.
func (c *Catalog) SetAliases(a Aliases) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.aliases = a
}

// SetMarks tells the catalog which entities the household marked as critical; without
// it no entity is.
func (c *Catalog) SetMarks(marks interface{ Critical(entityID string) bool }) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.marks = marks
}

// marked sets Critical from the marks of the household and Formers from the unresolved
// renames; the caller holds the lock.
func (c *Catalog) marked(d Device) Device {
	d.Critical = c.marks != nil && c.marks.Critical(d.EntityID)
	if c.aliases != nil {
		d.Formers = c.aliases.Formers(d.EntityID)
	}
	return d
}

// All returns copies of all devices, sorted by entity ID.
func (c *Catalog) All() []Device {
	c.mu.RLock()
	defer c.mu.RUnlock()
	out := make([]Device, 0, len(c.devices))
	for _, id := range slices.Sorted(maps.Keys(c.devices)) {
		out = append(out, c.marked(clone(c.devices[id])))
	}
	return out
}

// Areas returns the areas, sorted by ID.
func (c *Catalog) Areas() []Area {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return slices.Clone(c.areas)
}

// Name is the device's friendly_name from Home Assistant, untrusted; empty if it has none.
func (d Device) Name() string {
	name, _ := d.Attributes["friendly_name"].(string)
	return name
}

func clone(d Device) Device {
	d.Attributes = maps.Clone(d.Attributes)
	d.Areas = slices.Clone(d.Areas)
	return d
}

type stateChange struct {
	entityID string
	state    *hass.State // nil: removed
}

// maxPending bounds the events kept during one fetch.
const maxPending = 10000

// Fetching is called before the adapter's fetch reads anything (hass.StateSink): state
// changes from now on are applied on top of the states it read. If the fetch fails,
// Fetched is never called: refreshing stays set and events keep being collected until the
// next Fetching starts over, at most maxPending of them.
func (c *Catalog) Fetching() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.refreshing, c.pending, c.staged, c.hasStaged = true, nil, nil, false
}

// Fetched takes the states the fetch read (hass.StateSink); the snapshot of the same fetch
// that follows puts them in force.
func (c *Catalog) Fetched(states []hass.State) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.staged, c.hasStaged = states, true
}

// takeStatesLocked puts the staged states in force with the changes during their fetch
// on top; false if too many changes came to keep them all. The caller holds the lock.
func (c *Catalog) takeStatesLocked() bool {
	staged, has, overflow := c.staged, c.hasStaged, len(c.pending) >= maxPending
	pending := c.pending
	c.refreshing, c.pending, c.staged, c.hasStaged = false, nil, nil, false
	if !has {
		return true
	}
	if overflow {
		return false
	}
	c.states = make(map[string]hass.State, len(staged))
	for _, s := range staged {
		c.states[s.EntityID] = s
	}
	for _, ch := range pending {
		c.setStateLocked(ch)
	}
	return true
}

// HandleEvent applies a state_changed event; events of other types and malformed ones
// are left to the adapter, which counts them as changes of the directory. It runs on the
// Home Assistant read loop and never blocks.
func (c *Catalog) HandleEvent(e hass.Event) {
	if e.EventType != hass.EventStateChanged {
		return
	}
	id, state, err := hass.DecodeStateChanged(e.Data)
	if err != nil {
		return
	}
	ch := stateChange{entityID: id, state: state}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshing && len(c.pending) < maxPending {
		c.pending = append(c.pending, ch)
	}
	c.setStateLocked(ch)
	c.deviceLocked(id)
}

// setStateLocked keeps a state change; the caller holds the lock.
func (c *Catalog) setStateLocked(ch stateChange) {
	if ch.state == nil {
		delete(c.states, ch.entityID)
		return
	}
	c.states[ch.entityID] = *ch.state
}

// deviceLocked brings the device of id in line with its resource and state; the caller
// holds the lock.
func (c *Catalog) deviceLocked(id string) {
	r, isResource := c.dir[id]
	s, hasState := c.states[id]
	if !isResource || !hasState {
		delete(c.devices, id)
		return
	}
	c.devices[id] = Device{EntityID: id, Category: r.Category, Areas: c.roomFirst(r.Areas), State: s.State,
		Attributes: maps.Clone(s.Attributes)}
}

// roomFirst returns areas with the areas that are no floor first, then the floors, each
// sorted; nil if there are none.
func (c *Catalog) roomFirst(areas []string) []string {
	if len(areas) == 0 {
		return nil
	}
	out := make([]string, 0, len(areas))
	for _, floor := range []bool{false, true} {
		for _, a := range areas {
			if c.floors[a] == floor {
				out = append(out, a)
			}
		}
	}
	return out
}

// holdLocked takes a rename into effect at once, before the new ID can be decided on:
// rules on the old ID keep applying and the critical mark moves along. Both are stored
// after the snapshot (OnRefresh). The caller holds the lock.
func (c *Catalog) holdLocked(rn Rename) {
	if h, ok := c.marks.(interface {
		Hold(oldID, newID string) bool
	}); ok && h.Hold(rn.Old, rn.New) {
		c.log.Warn("critical mark held for the renamed entity", "old", rn.Old, "new", rn.New)
	}
	if c.aliases != nil {
		c.aliases.Hold(rn)
	}
	if slices.ContainsFunc(c.renames, func(x Rename) bool { return x.Old == rn.Old && x.New == rn.New }) {
		return
	}
	if len(c.renames) >= maxRenames {
		c.log.Error("rename not reported: too many renames since the last refresh", "old", rn.Old, "new", rn.New)
		return
	}
	c.renames = append(c.renames, rn)
}
