// SPDX-License-Identifier: AGPL-3.0-or-later

// Package catalog maps Home Assistant entities to the vocabulary of SPEC-v0 section 5:
// category and areas of every device. The PEP takes both from here, never from the agent.
// Until the first successful refresh the catalog is empty, so every request is denied.
package catalog

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// Source is what the catalog reads from Home Assistant.
type Source interface {
	GetStates(ctx context.Context) ([]hass.State, error)
	ListEntities(ctx context.Context) ([]hass.EntityEntry, error)
	ListDevices(ctx context.Context) ([]hass.Device, error)
	ListAreas(ctx context.Context) ([]hass.Area, error)
	ListFloors(ctx context.Context) ([]hass.Floor, error)
}

// Area is an area with its name, for the UI: an area of Home Assistant or a floor, whose
// ID is FloorArea of the floor ID.
type Area struct {
	ID   string
	Name string
	// Floor is true for a floor.
	Floor bool
	// FloorID is the area ID of the floor an area of Home Assistant is on; empty if none.
	FloorID string
}

// floorPrefix marks the floors of Home Assistant among the areas (Home Assistant profile):
// area and floor IDs come from separate registries and can be equal.
const floorPrefix = "floor:"

// maxAreaLength is the length limit of an area identifier (SPEC-v0 section 3.4).
const maxAreaLength = 64

// floorHashLength is the number of hex digits of the hash suffix of a shortened floor ID.
const floorHashLength = 16

// Room is the area of Home Assistant in a set of areas, the one that is no floor; empty
// if there is none.
func Room(areas []string) string {
	for _, a := range areas {
		if !strings.HasPrefix(a, floorPrefix) {
			return a
		}
	}
	return ""
}

// FloorArea is the area identifier of a floor: floor: followed by its ID. A floor ID too
// long for the 64 characters of an area keeps its beginning and ends in a hash of the
// whole ID, so that it is the same in every refresh and differs from every other floor.
func FloorArea(floorID string) string {
	id := floorPrefix + floorID
	if len(id) <= maxAreaLength {
		return id
	}
	sum := sha256.Sum256([]byte(floorID))
	keep := maxAreaLength - len(floorPrefix) - 1 - floorHashLength
	return floorPrefix + floorID[:keep] + "~" + hex.EncodeToString(sum[:])[:floorHashLength]
}

// Device is an entity as the PEP sees it.
type Device struct {
	EntityID string
	Category string
	// Areas is the set of areas (SPEC-v0 section 3.4): the area of the entity, otherwise of
	// its device, and then its floor; nil if it has none.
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

// Catalog is a snapshot of the household's devices, kept current by events.
type Catalog struct {
	src Source
	log *slog.Logger

	mu         sync.RWMutex
	ready      bool
	devices    map[string]Device
	entityArea map[string][]string // entity → areas from the registries
	areas      []Area              // sorted by ID
	disabled   map[string]bool
	// marks are the entities the household marked as critical; nil: none.
	marks interface{ Critical(entityID string) bool }
	// While a refresh fetches, state changes are also kept here and applied on top of
	// the new snapshot, so that an older snapshot never overwrites a newer event.
	refreshing bool
	pending    []stateChange
	// renames are the entity IDs Home Assistant renamed since the last refresh by Run.
	renames []Rename
	// aliases keeps renames until a human resolves them; nil: renames are only reported.
	aliases   Aliases
	onRefresh func([]Rename)

	refresh chan struct{}
	// changes counts registry changes and invalidations, synced is the count the snapshot
	// covers: while they differ, a change is not in the snapshot yet, or events may be
	// missing from it, and nothing is decided on it.
	changes, synced uint64
	// loaded is when the snapshot's refresh started.
	loaded time.Time
	now    func() time.Time
	resync time.Duration

	// disconnected is set from a lost connection (Disconnected) until the next one's
	// subscriptions are confirmed (Reconnected): no refresh makes the catalog ready then.
	// A new catalog starts so, until its first connection is confirmed.
	disconnected bool
}

const (
	// MaxAge is the age of the snapshot beyond which the catalog is not ready: the
	// registries are read only by a refresh, and events cannot tell that none was missed.
	MaxAge = 30 * time.Minute
	// resyncEvery is how often Run refreshes without a request, so that a failed refresh
	// or two still leave the snapshot younger than MaxAge.
	resyncEvery = 10 * time.Minute
	// maxRetryDelay bounds the wait between attempts of a refresh that keeps failing.
	maxRetryDelay = 5 * time.Second
)

// Rename is an entity ID that Home Assistant changed. Rules and marks name entities by
// ID, so they no longer apply to the renamed entity (decision H-E1: report, never rewrite).
type Rename struct {
	Old string
	New string
	// Registry is the registry ID of Home Assistant the rename was found by; empty for
	// one from the rename event.
	Registry string
}

// maxRenames bounds the renames kept between two refreshes.
const maxRenames = 1000

// OnRefresh sets fn to run after every successful refresh by Run, with the renames that
// refresh covers (possibly none: the directory may have changed in other ways). fn runs
// on Run's goroutine and may block it; call OnRefresh before Run.
func (c *Catalog) OnRefresh(fn func(renames []Rename)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.onRefresh = fn
}

// New returns an empty catalog; call Refresh or Run to load it. It is not ready before
// the subscriptions of its first connection are confirmed (Reconnected): a refresh that
// starts earlier, e.g. on a registry event that arrives while other subscriptions are
// still being made, may miss what follows.
func New(src Source, log *slog.Logger) *Catalog {
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Catalog{src: src, log: log, devices: map[string]Device{}, refresh: make(chan struct{}, 1), now: time.Now, resync: resyncEvery,
		disconnected: true}
}

// Ready reports whether decisions can be made on the snapshot: it was loaded, covers
// every registry change and Invalidate so far, is at most MaxAge old, and the connection
// to Home Assistant is confirmed (Reconnected, and not Disconnected since).
func (c *Catalog) Ready() bool {
	c.mu.RLock()
	defer c.mu.RUnlock()
	// Renames that can no longer be held would be forgotten: nothing is decided then.
	return c.ready && !c.disconnected && c.synced == c.changes && c.now().Sub(c.loaded) <= MaxAge &&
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
	Observe([]hass.EntityEntry) []Rename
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

// Areas returns the areas of Home Assistant, sorted by ID.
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

// maxPending bounds the events kept during one refresh.
const maxPending = 10000

// Invalidate marks the catalog as not ready, e.g. after the connection to Home
// Assistant was lost and events may be missing. It counts like a registry change: only a
// refresh that starts after it makes the catalog ready again, not one already fetching.
// It requests no refresh; the caller does once Home Assistant can answer.
func (c *Catalog) Invalidate() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.changes++
}

// Disconnected is called when the connection to Home Assistant is lost: it invalidates
// the catalog, and until Reconnected no refresh makes it ready, also one that starts in
// between (a retry, or the periodic one) and reads Home Assistant while events are
// missing.
func (c *Catalog) Disconnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.disconnected = true
	c.changes++
}

// Reconnected is called once the subscriptions of a new connection, also the first, are
// confirmed: a refresh that started before (a retry, or the periodic one) may lack the
// changes made until then, so it does not make the catalog ready, and a new refresh is
// requested. It ends Disconnected together with the invalidation, so that no refresh that
// started before makes the catalog ready in between.
func (c *Catalog) Reconnected() {
	c.mu.Lock()
	c.disconnected = false
	c.changes++ // as Invalidate
	c.mu.Unlock()
	c.RequestRefresh()
}

// Refresh reloads states and registries. On failure the last snapshot stays, and so does
// a pending registry change.
func (c *Catalog) Refresh(ctx context.Context) error {
	c.mu.Lock()
	c.refreshing, c.pending = true, nil
	changes, started := c.changes, c.now()
	c.mu.Unlock()
	defer func() {
		c.mu.Lock()
		c.refreshing, c.pending = false, nil
		c.mu.Unlock()
	}()
	states, err := c.src.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("catalog: states: %w", err)
	}
	entities, err := c.src.ListEntities(ctx)
	if err != nil {
		return fmt.Errorf("catalog: entity registry: %w", err)
	}
	devices, err := c.src.ListDevices(ctx)
	if err != nil {
		return fmt.Errorf("catalog: device registry: %w", err)
	}
	areaList, err := c.src.ListAreas(ctx)
	if err != nil {
		return fmt.Errorf("catalog: area registry: %w", err)
	}
	floorList, err := c.src.ListFloors(ctx)
	if err != nil {
		return fmt.Errorf("catalog: floor registry: %w", err)
	}
	areas, floorOf := areaDirectory(areaList, floorList)

	deviceArea := make(map[string]string, len(devices))
	for _, d := range devices {
		deviceArea[d.ID] = d.AreaID
	}
	entityArea := make(map[string][]string, len(entities))
	disabled := map[string]bool{}
	for _, e := range entities {
		if e.DisabledBy != "" {
			disabled[e.EntityID] = true
		}
		area := e.AreaID
		if area == "" {
			area = deviceArea[e.DeviceID]
		}
		if area == "" {
			continue
		}
		entityArea[e.EntityID] = []string{area}
		if floor := floorOf[area]; floor != "" {
			entityArea[e.EntityID] = append(entityArea[e.EntityID], floor)
		}
	}
	snapshot := make(map[string]Device, len(states))
	for _, s := range states {
		if disabled[s.EntityID] {
			continue
		}
		snapshot[s.EntityID] = device(s, entityArea[s.EntityID])
	}

	c.mu.Lock()
	defer c.mu.Unlock()
	if len(c.pending) >= maxPending {
		return fmt.Errorf("catalog: too many changes during refresh")
	}
	// Renames while the events were missed (an outage, a restart) are found by the
	// registry IDs, and take effect before the new IDs become visible.
	if c.aliases != nil {
		for _, rn := range c.aliases.Observe(entities) {
			c.holdLocked(rn)
		}
	}
	c.devices, c.entityArea, c.disabled, c.areas = snapshot, entityArea, disabled, areas
	for _, ch := range c.pending {
		c.applyLocked(ch)
	}
	// A registry change or Invalidate after the start may be missing: it waits for the
	// next refresh.
	c.ready, c.synced, c.loaded = true, changes, started
	return nil
}

// areaDirectory returns the areas and floors for the UI, sorted by ID, and the floor area
// of every area that has a floor. A floor the floor registry does not list still counts:
// its ID decides, and it is named by it.
func areaDirectory(areaList []hass.Area, floorList []hass.Floor) ([]Area, map[string]string) {
	floorName := make(map[string]string, len(floorList))
	for _, f := range floorList {
		if f.FloorID != "" {
			floorName[f.FloorID] = f.Name
		}
	}
	floors := map[string]Area{}
	floorOf := map[string]string{}
	areas := make([]Area, 0, len(areaList))
	for _, a := range areaList {
		if a.AreaID == "" {
			continue
		}
		area := Area{ID: a.AreaID, Name: a.Name}
		if a.FloorID != "" {
			area.FloorID = FloorArea(a.FloorID)
			floorOf[a.AreaID] = area.FloorID
			name, ok := floorName[a.FloorID]
			if !ok {
				name = a.FloorID
			}
			floors[area.FloorID] = Area{ID: area.FloorID, Name: name, Floor: true}
		}
		areas = append(areas, area)
	}
	for _, f := range floors {
		areas = append(areas, f)
	}
	slices.SortFunc(areas, func(a, b Area) int { return strings.Compare(a.ID, b.ID) })
	return areas, floorOf
}

func device(s hass.State, areas []string) Device {
	deviceClass, _ := s.Attributes["device_class"].(string)
	return Device{EntityID: s.EntityID, Category: Category(s.EntityID, deviceClass), Areas: slices.Clone(areas),
		State: s.State, Attributes: maps.Clone(s.Attributes)}
}

// HandleEvent applies a state_changed event or schedules a refresh after a registry
// change; until that refresh succeeds the catalog is not ready. It runs on the Home
// Assistant read loop and never blocks.
func (c *Catalog) HandleEvent(e hass.Event) {
	if strings.HasSuffix(e.EventType, "_registry_updated") {
		c.mu.Lock()
		c.changes++
		c.mu.Unlock()
		if e.EventType == "entity_registry_updated" {
			c.noteRename(e.Data)
		}
		c.RequestRefresh()
		return
	}
	if e.EventType != hass.EventStateChanged {
		return
	}
	var data struct {
		EntityID string `json:"entity_id"`
		// NewState is null for a removed entity and never missing.
		NewState json.RawMessage `json:"new_state"`
	}
	var newState *hass.State
	if json.Unmarshal(e.Data, &data) != nil || data.NewState == nil ||
		json.Unmarshal(data.NewState, &newState) != nil || newState != nil && newState.EntityID != data.EntityID {
		// A malformed event, one without new_state included, may stand for a change: it is
		// unknown, so the snapshot may be stale until a refresh.
		c.log.Warn("ignored malformed state_changed event, refreshing")
		c.Invalidate()
		c.RequestRefresh()
		return
	}
	ch := stateChange{entityID: data.EntityID, state: newState}
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.refreshing && len(c.pending) < maxPending {
		c.pending = append(c.pending, ch)
	}
	c.applyLocked(ch)
}

// noteRename keeps a rename from an entity_registry_updated event; anything else in the
// event is ignored, the refresh reads the registries anew.
func (c *Catalog) noteRename(data json.RawMessage) {
	var d struct {
		Action      string `json:"action"`
		EntityID    any    `json:"entity_id"`
		OldEntityID any    `json:"old_entity_id"`
	}
	if json.Unmarshal(data, &d) != nil || d.Action != "update" {
		return
	}
	newID, ok1 := d.EntityID.(string)
	oldID, ok2 := d.OldEntityID.(string)
	if !ok1 || !ok2 || !opaque(newID) || !opaque(oldID) || newID == oldID {
		return
	}
	c.mu.Lock()
	defer c.mu.Unlock()
	c.holdLocked(Rename{Old: oldID, New: newID})
}

// holdLocked takes a rename into effect at once, before the new ID can be decided on:
// rules on the old ID keep applying and the critical mark moves along. Run stores both
// after the refresh. The caller holds the lock.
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

func (c *Catalog) applyLocked(ch stateChange) {
	if c.disabled[ch.entityID] {
		return
	}
	if ch.state == nil {
		delete(c.devices, ch.entityID)
		return
	}
	c.devices[ch.entityID] = device(*ch.state, c.entityArea[ch.entityID])
}

// RequestRefresh schedules a refresh by Run; it never blocks.
func (c *Catalog) RequestRefresh() {
	select {
	case c.refresh <- struct{}{}:
	default: // one is already pending
	}
}

// Run performs requested refreshes until ctx ends, and one every resyncEvery. It waits
// debounce after a request so that a burst of registry events causes one refresh, and
// retries a failed refresh, waiting twice as long after every failure up to
// maxRetryDelay.
func (c *Catalog) Run(ctx context.Context, debounce time.Duration) {
	delay := debounce
	for {
		if !c.wait(ctx, delay) {
			return
		}
		select { // requests that arrived during the wait are covered by this refresh
		case <-c.refresh:
		default:
		}
		if err := c.Refresh(ctx); err != nil {
			// The renames stay and are reported after the refresh that succeeds.
			if ctx.Err() == nil {
				c.log.Warn("catalog refresh failed, retrying", "error", err)
				c.RequestRefresh()
				delay = min(2*delay, max(maxRetryDelay, debounce))
			}
			continue
		}
		delay = debounce
		c.mu.Lock()
		renames, fn := c.renames, c.onRefresh
		c.renames = nil
		c.mu.Unlock()
		if fn != nil {
			fn(renames)
		}
	}
}

// wait waits for a requested refresh and then delay, or for the periodic one; false once
// ctx ends.
func (c *Catalog) wait(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(c.resync):
		return true
	case <-c.refresh:
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}
