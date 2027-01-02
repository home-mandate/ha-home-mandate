// SPDX-License-Identifier: AGPL-3.0-or-later

// Package catalog is the resource directory as the PEP sees it: category and areas of
// every device in the vocabulary of SPEC-v0 section 5. The PEP takes both from here,
// never from the agent.
//
// The directory comes from an adapter as a platform.Host (host.go): snapshots and updates
// of resources and areas, checked with platform.Check, the states of the resources in the
// snapshots and in state updates, checked with platform.CheckStates, and the adapter's
// status. A device is a resource that has a state. Until the first snapshot is taken the
// catalog is empty, so every request is denied.
package catalog

import (
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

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

// Room is the area in a set of areas that is no floor of the last snapshot; empty if
// there is none.
func (c *Catalog) Room(areas []string) string {
	c.mu.RLock()
	defer c.mu.RUnlock()
	for _, a := range areas {
		if !c.floors[a] {
			return a
		}
	}
	return ""
}

// Device is an entity as the PEP sees it: a resource of the directory with its state.
type Device struct {
	EntityID string
	// Name is the platform's name for it (platform.Resource), untrusted; empty if it has
	// none.
	Name     string
	Category string
	// Identity is the resource's identity in the directory (platform.Resource); empty if
	// the platform has none. A command carries the identity its decision used: the core
	// compares it right before the call, the adapter when it sends, and both refuse if the
	// ID meanwhile names another device.
	Identity string
	// Areas is the set of areas (SPEC-v0 section 3.4): its room, then its floor; nil if
	// it has none.
	Areas []string
	// Critical is true if the household marked the entity as critical: every action on
	// it except read then needs a confirmation or allow_critical (SPEC-v0 section 4).
	Critical bool
	// Formers are former IDs of a renamed entity that a human has not resolved yet: rules
	// on them keep applying to it, the stricter evaluation wins.
	Formers []string
	// Available is false while the platform cannot reach the device; Readings and Caps
	// are those of its state (platform.State), checked.
	Available bool
	Readings  map[string]platform.Reading
	Caps      map[string]platform.ActionCap
}

// Catalog is the household's devices: the directory from the adapter with the states of
// its resources.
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
	// stateRejections are the codes of the rejections of the last state update of each
	// resource of dir that had any, sorted, so that a state rejected the same way again is
	// not warned of again; pruned by every snapshot.
	stateRejections map[string][]string
	// connected and behind are the adapter's last status: while behind is beyond rev,
	// a change is not in the snapshot yet, or events may be missing from it, and nothing
	// is decided on it. A new catalog has no confirmed connection.
	connected bool
	behind    uint64
	// behindSince is when behind went beyond rev; zero while it is not. fresh is the
	// revision of the newest connection or of the newest loss (platform.Status.Missed),
	// whichever is higher: events may be missing from a snapshot before it, so the last
	// directory is neither decided on nor read until a snapshot with that revision is taken.
	behindSince time.Time
	fresh       uint64
	// since is when the adapter told of its newest connection: a directory read before it is
	// neither decided on nor read, whatever revisions the adapter names.
	since time.Time
	// whole: a snapshot begun on the newest connection and not before fresh was taken. Until
	// then an update is refused: it would keep the states of before the connection or the loss.
	whole bool
	// removed: a state update removed a resource's state since the last snapshot. Its ID
	// may come back as another entity (a rename onto it) whose states would go to the old
	// resource: while behind, the last directory is not read until a snapshot is taken.
	removed bool

	// states are the checked states of the resources, devices the resources that have
	// one.
	states  map[string]platform.State
	devices map[string]Device
	// marks are the entities the household marked as critical; nil: none.
	marks interface{ Critical(entityID string) bool }
	// renames are the renames found since the last snapshot was reported.
	renames []Rename
	// aliases keeps renames until a human resolves them; nil: renames are only reported.
	aliases   Aliases
	onRefresh func([]Rename)

	now func() time.Time
}

// MaxAge is the age of the snapshot beyond which the catalog is not ready, as the contract
// tells the adapters.
const MaxAge = platform.MaxDirectoryAge

// StaleReadMax is how long the last directory is still read after it fell behind a
// change, while the adapter fetches a new one (Readable).
const StaleReadMax = time.Minute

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
	return &Catalog{log: log, devices: map[string]Device{}, states: map[string]platform.State{}, stateRejections: map[string][]string{}, now: time.Now}
}

// Ready reports whether decisions can be made on the catalog: a snapshot was taken and
// none refused since, it covers every change the adapter reported and every one it may have
// missed, it is at most MaxAge old, the adapter is connected, and no rename is about to be
// forgotten.
func (c *Catalog) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	return c.has && !c.needFull && c.connected && !c.loaded.Before(c.since) && c.rev >= max(c.behind, c.fresh) && c.now().Sub(c.loaded) <= MaxAge &&
		(c.aliases == nil || !c.aliases.Overflowing())
}

// Readable reports whether the catalog can be read, though nothing may be decided on it
// for an action: as Ready, but the directory may lie behind a change the adapter knows of,
// for at most StaleReadMax, so that agents can list and read devices while a registry
// change is fetched (#285). A snapshot from before the newest connection, or from before
// the adapter lost events (platform.Status.Missed), is never read: its states may be old.
// Nor is one behind a change whose resource lost its state since: another entity may have
// taken its ID (a rename onto it), and its states would go to the old resource.
func (c *Catalog) Readable() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	now := c.now()
	return c.has && !c.needFull && c.connected && !c.loaded.Before(c.since) && c.rev >= c.fresh && now.Sub(c.loaded) <= MaxAge &&
		(c.rev >= c.behind || !c.removed && now.Sub(c.behindSince) <= StaleReadMax) &&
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

// clone returns a copy of d that shares no map or slice with it.
func clone(d Device) Device {
	d.Areas = slices.Clone(d.Areas)
	d.Readings = maps.Clone(d.Readings)
	d.Caps = cloneCaps(d.Caps)
	return d
}

// cloneCaps returns a copy of caps that shares no map or slice with it; nil stays nil,
// and so do nil lists.
func cloneCaps(caps map[string]platform.ActionCap) map[string]platform.ActionCap {
	if caps == nil {
		return nil
	}
	out := make(map[string]platform.ActionCap, len(caps))
	for a, c := range caps {
		out[a] = platform.ActionCap{Modes: slices.Clone(c.Modes), Params: slices.Clone(c.Params)}
	}
	return out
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
	c.devices[id] = clone(Device{EntityID: id, Name: r.Name, Category: r.Category, Identity: r.Identity, Areas: c.roomFirst(r.Areas),
		Available: s.Available, Readings: s.Readings, Caps: s.Caps})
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
		c.log.Warn("critical mark held for the renamed device", "old", rn.Old, "new", rn.New)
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
