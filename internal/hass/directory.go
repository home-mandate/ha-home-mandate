// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// DirectorySource is what the directory reads from Home Assistant; Client is one.
type DirectorySource interface {
	GetStates(ctx context.Context) ([]State, error)
	ListEntities(ctx context.Context) ([]EntityEntry, error)
	// EntityClasses returns the registry classes of the entities; one without a registry
	// entry has none.
	EntityClasses(ctx context.Context, entityIDs []string) (map[string]RegistryClass, error)
	ListDevices(ctx context.Context) ([]Device, error)
	ListAreas(ctx context.Context) ([]Area, error)
	ListFloors(ctx context.Context) ([]Floor, error)
}

// DirectoryConfig configures NewDirectory.
type DirectoryConfig struct {
	Source DirectorySource
	// TemperatureUnit returns Home Assistant's temperature unit, "" while it is not known;
	// the temperatures of the states carry it. nil: none.
	TemperatureUnit func() string
	// Debounce is the wait after a request, so that a burst of registry events causes
	// one fetch; it is also the first wait before a failed fetch is tried again.
	Debounce time.Duration
	// Running reports whether Home Assistant has finished starting. Its WebSocket API
	// answers while integrations still load, so the first fetch of every connection
	// waits until it has (awaitStart). nil: Home Assistant counts as started.
	Running func(ctx context.Context) (bool, error)
	Logger  *slog.Logger
}

const (
	// directoryResync is how often Run fetches without a request, so that a failed fetch
	// or two still leave the core's snapshot younger than its maximum age (30 minutes).
	directoryResync = 10 * time.Minute
	// maxRetryDelay bounds the wait between attempts of a fetch that keeps failing.
	maxRetryDelay = 5 * time.Second
	// maxRefusedDelay bounds the wait between attempts while the host keeps refusing the
	// snapshots: fetching the same again quickly would not help, and each refusal is
	// logged.
	maxRefusedDelay = time.Minute
	// maxPending bounds the entities whose state events one fetch keeps.
	maxPending = 10000
	// startWait bounds how long the first fetch of a connection waits for Home Assistant
	// to finish starting; after it, the directory is taken as it is (awaitStart).
	startWait = 5 * time.Minute
	// startPoll is how often a fetch that waits asks Home Assistant whether it has started.
	startPoll = time.Second
	// startAskTimeout bounds one such question, so that a silent Home Assistant fails the
	// fetch, which Run retries, instead of holding it.
	startAskTimeout = 10 * time.Second
)

// errNoConnection: a fetch before the first connection was confirmed (Reconnected); Run
// tries again.
var errNoConnection = errors.New("hass: no confirmed connection to home assistant yet")

// The phases of a fetch for the state events (Refresh).
const (
	phaseIdle    = iota // no fetch: a state event goes to the host at once
	phaseReading        // the fetch reads: at once, and kept to be put on top of the read
	phaseSending        // the snapshot is built and goes to the host: kept, sent after it
)

// ErrNeedFull: the host refused the snapshot or asked for another one.
var ErrNeedFull = errors.New("hass: the core asks for a whole snapshot")

// errNoHost: Refresh before Attach or Run.
var errNoHost = errors.New("hass: no host attached to the directory")

// Directory is the part of the adapter that reports the directory: it reads
// the states, the four registries and the registry classes of the covers, sends them to
// the core as a whole snapshot with the states of its resources, sends every later state
// of a resource as a state update, and tells the core with a status when what it sent is
// outdated. Home Assistant has no revisions; the adapter counts the changes it learns of
// (registry events, a lost or new connection, malformed state events, and more state events
// during a fetch than it keeps) and fetches again after each, and after a state event that
// adds or removes an entity or renames one. A state event never changes a category: that
// comes from the domain and the entity registry only (Category).
type Directory struct {
	src      DirectorySource
	unit     func() string
	log      *slog.Logger
	debounce time.Duration
	refresh  chan struct{}
	now      func() time.Time
	resync   time.Duration
	running  func(ctx context.Context) (bool, error)
	// startWait and startPoll are the constants of the same name; tests shorten them.
	startWait, startPoll time.Duration

	// fetchMu lets one fetch run at a time. statusMu orders the statuses sent, so the
	// host never sees an older one after a newer; it is taken before mu.
	fetchMu  sync.Mutex
	statusMu sync.Mutex
	mu       sync.Mutex
	host     platform.DirectoryHost
	// connected is set by Reconnected and cleared by Disconnected; false until the
	// subscriptions of the first connection are confirmed.
	connected bool
	// answers: the connection reports what people answer (platform.Status.NoAnswers).
	answers bool
	// conn counts the connections (Reconnected), since is when the last one was
	// confirmed, and startedConn is the connection on which Home Assistant was seen
	// started: until it is conn, a fetch waits (awaitStart).
	conn, startedConn uint64
	since             time.Time
	// changes counts the changes learnt of: the Rev of a fetch is its value when the
	// fetch starts, so a snapshot covers every change counted before.
	changes uint64
	// known are the resources of the last fetch; an entity removed since stays until the
	// next fetch. disabled are the disabled entities of the last fetch.
	known    map[string]bool
	disabled map[string]bool
	// classes is the registry class of every cover of the last fetch that has one. State
	// events map a cover with it, never with the class of their attributes, so they cannot
	// change its category; a new class comes with entity_registry_updated and a fetch.
	classes map[string]string
	// during tells of every entity with a state event while a fetch reads whether it has a
	// state (false: removed); nil while none reads. The fetch's own read may be older.
	during map[string]bool
	// gates are the covers of the last fetch taken that are gates for another reason than
	// a gate class, with the reason (gateReasons); logged when they change.
	gates map[string]string
	// names are the names of the resources of the last fetch, kept current by state
	// events: a new one asks for a fetch, as the name is part of the directory.
	names map[string]string
	// sent is the category of every resource of the last snapshot sent: the states of
	// these go to the host. identities are their identities, empty for one without.
	sent       map[string]string
	identities map[string]string
	// caps are the caps of the last state of each resource sent to the host, what the core
	// decided on: the executor takes the modes of an action from them (Modes). A state
	// event that removes the state removes its caps.
	caps map[string]map[string]platform.ActionCap
	// phase is where a fetch is (phase…); kept are the state events of the fetch, the
	// latest per entity (nil: removed), at most maxPending entities; overflow is set once
	// one more came.
	phase    int
	kept     map[string]*State
	overflow bool
	// missed is the count of the newest change whose events may be lost
	// (platform.Status.Missed).
	missed uint64
}

// NewDirectory returns the adapter; Run or Attach connects it to the core.
func NewDirectory(cfg DirectoryConfig) *Directory {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	unit := cfg.TemperatureUnit
	if unit == nil {
		unit = func() string { return "" }
	}
	return &Directory{src: cfg.Source, unit: unit, log: log, debounce: cfg.Debounce, refresh: make(chan struct{}, 1),
		now: time.Now, resync: directoryResync, running: cfg.Running, startWait: startWait, startPoll: startPoll}
}

// Attach makes h the host of the directory and sends it the status. Run does this; call
// it directly only to drive Refresh in step, as tests do.
func (d *Directory) Attach(h platform.DirectoryHost) {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	d.host = h
	st := d.statusLocked()
	d.mu.Unlock()
	h.Status(st)
}

func (d *Directory) statusLocked() platform.Status {
	return platform.Status{Connected: d.connected, Behind: d.changes, Missed: d.missed, NoAnswers: d.connected && !d.answers}
}

// learn runs fn under the lock; if it reports a change, the count grows and the host
// gets the new status, in the order of the changes. It runs on Home Assistant's read loop
// and never waits for a fetch.
func (d *Directory) learn(fn func() bool) bool {
	return d.learnChange(fn, false)
}

// learnLoss is learn for a change whose events may be lost: no snapshot before it is
// read (platform.Status.Missed).
func (d *Directory) learnLoss(fn func() bool) bool {
	return d.learnChange(fn, true)
}

func (d *Directory) learnChange(fn func() bool, lost bool) bool {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	changed := fn()
	if changed {
		d.changes++
		if lost {
			d.missed = d.changes
		}
	}
	st, h := d.statusLocked(), d.host
	d.mu.Unlock()
	if changed && h != nil {
		h.Status(st)
	}
	return changed
}

// Disconnected is called when the connection to Home Assistant is lost: events may be
// missing from now on. Until Reconnected, no snapshot is current.
func (d *Directory) Disconnected() {
	d.learnLoss(func() bool {
		d.connected = false
		return true
	})
}

// Reconnected is called once the subscriptions of a new connection, also the first,
// are confirmed: a fetch that started before may lack the changes made until then, so
// it counts as a change, and a fetch is requested. Home Assistant may have restarted
// meanwhile: the fetch waits until it has started again (awaitStart). answers says whether
// the connection reports what people answer on their phones.
//
// ctx is the connection's and ends before Disconnected is called for it. Once it has
// ended, Reconnected does nothing and returns false: the two may come from different
// goroutines, and a connection that is lost must not end up as the current one.
func (d *Directory) Reconnected(ctx context.Context, answers bool) bool {
	up := d.learnLoss(func() bool {
		if ctx.Err() != nil {
			return false
		}
		d.connected, d.answers = true, answers
		d.conn++
		d.since = d.now()
		return true
	})
	if up {
		d.RequestRefresh()
	}
	return up
}

// HandleEvent counts registry events and the state events that may change a decision on
// the directory, and requests a fetch after each, also after a state event that adds,
// removes or renames an entity. A state event of a resource sends its new state to the
// host (stateEvent). It runs on Home Assistant's read loop and never blocks on a fetch.
func (d *Directory) HandleEvent(e Event) {
	switch {
	case strings.HasSuffix(e.EventType, "_registry_updated"):
		d.learn(func() bool { return true })
	case e.EventType == EventStateChanged:
		id, state, err := DecodeStateChanged(e.Data)
		if err != nil {
			// It may stand for a change: unknown, so the snapshot may be stale until a fetch.
			// The error is a fixed text: nothing of the event reaches the log.
			d.log.Warn("ignored malformed state_changed event, refreshing", "error", err)
			d.learnLoss(func() bool { return true })
			break
		}
		if !d.stateEvent(id, state) {
			return
		}
	default:
		return
	}
	d.RequestRefresh()
}

// stateEvent takes the state event of id (state nil: removed) and reports whether it
// needs a fetch. A change of the directory it brings is counted as learn counts, and the
// new state of a resource of the last snapshot goes to the host, in the order of the
// events: the status first, then the state. While the snapshot of a fetch goes to the
// host, the state is kept instead and sent right after it (Refresh, finish).
func (d *Directory) stateEvent(id string, state *State) bool {
	unit := d.unit()
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	fetch := d.stateChangesLocked(id, state)
	count := d.keepLocked(id, state)
	if count { // events lost: beyond maxPending, or a removal replaced by a state
		d.changes++
		d.missed = d.changes
	}
	update, send := d.updateLocked(id, state, unit)
	st, h := d.statusLocked(), d.host
	d.mu.Unlock()
	if h != nil && count {
		h.Status(st)
	}
	if h != nil && send && d.sendStates(h, update) {
		fetch = true
	}
	return count || fetch
}

// sendStates sends u to h and reports whether h refused it as a whole (NeedFull): the
// states it holds may be stale then, which counts as a change, and a fetch must follow.
// The caller holds statusMu, not mu, so that the status goes out in the order of the
// changes.
func (d *Directory) sendStates(h platform.DirectoryHost, u platform.StateUpdate) bool {
	ack := h.States(u)
	if !ack.NeedFull {
		if len(ack.Rejected) > 0 {
			d.log.Debug("states or parts of them left out by the host", "rejected", len(ack.Rejected))
		}
		return false
	}
	d.log.Warn("state update refused by the host, refreshing", "rejected", len(ack.Rejected))
	d.mu.Lock()
	d.changes++
	st := d.statusLocked()
	d.mu.Unlock()
	h.Status(st)
	return true
}

// keepLocked keeps the state event of id while a fetch runs, the latest per entity, and
// reports whether events are lost. One for an entity more than maxPending cannot be kept:
// the snapshot cannot be current then, and the first such event of a fetch reports a loss
// (overflow). A state after a removal of the same entity is kept in place of the removal,
// which is lost then: another entity may have taken the ID. The caller holds mu.
func (d *Directory) keepLocked(id string, state *State) (lost bool) {
	if d.phase == phaseIdle {
		return false
	}
	if _, ok := d.kept[id]; !ok && len(d.kept) >= maxPending {
		if d.overflow {
			return false
		}
		d.overflow = true
		d.log.Warn("too many state changes during a fetch, fetching again", "kept", maxPending)
		return true
	}
	prev, had := d.kept[id]
	d.kept[id] = state
	if had && prev == nil && state != nil {
		return true
	}
	return false
}

// updateLocked returns the state update of a state event of id, and false if none goes to
// the host now: the snapshot of a fetch is on its way, or id is no resource of the last
// snapshot. The caller holds mu.
func (d *Directory) updateLocked(id string, state *State, unit string) (platform.StateUpdate, bool) {
	category, ok := d.sent[id]
	if d.phase == phaseSending || !ok {
		return platform.StateUpdate{}, false
	}
	if state == nil {
		d.goneLocked(id)
		return platform.StateUpdate{Gone: []string{id}}, true
	}
	return platform.StateUpdate{States: []platform.State{d.sentStateLocked(id, *state, category, unit)}}, true
}

// goneLocked forgets the caps of the resource id whose state is gone, so that Modes
// answers nothing for it. Its category and identity stay until the next fetch (Resource),
// as the resource does: a state event that brings it back goes to the host at once, with
// its caps. The caller holds mu.
func (d *Directory) goneLocked(id string) {
	delete(d.caps, id)
}

// sentStateLocked is the state s of the resource id for the host, its caps kept for Modes. The caller
// holds mu.
func (d *Directory) sentStateLocked(id string, s State, category, unit string) platform.State {
	st := StateOf(s, category, d.classes[id], unit)
	if d.caps == nil {
		d.caps = map[string]map[string]platform.ActionCap{}
	}
	d.caps[id] = st.Caps
	return st
}

// stateChangesLocked reports whether a state event needs a fetch: it adds an entity the
// view does not have, removes one it has, or gives one another name. The catalog decides
// on neither of the first two until a snapshot (an entity it has no resource for is no
// device, a removed state removes the device), and the name is only shown, so none of them
// counts as a change. A state event cannot change a category, so it never counts. A
// removed entity stays in the view until the next fetch. The caller holds mu.
func (d *Directory) stateChangesLocked(id string, state *State) (fetch bool) {
	if d.disabled[id] {
		return false
	}
	had := d.known[id]
	if d.during != nil {
		d.during[id] = state != nil
	}
	if state == nil || !had {
		return state != nil || had
	}
	name := nameOf(*state)
	renamed := name != d.names[id]
	d.names[id] = name
	return renamed
}

// takeLocked makes what a fetch read the adapter's view. It reports fetch if a state event
// during the fetch added an entity the read does not have or removed one it has: the read
// may be older. The view is updated before the host answers; a snapshot the host refuses
// is fetched again. The caller holds mu.
func (d *Directory) takeLocked(known, disabled map[string]bool, classes map[string]string) (fetch bool) {
	for id, present := range d.during {
		if !disabled[id] && present != known[id] {
			fetch = true
		}
	}
	d.known, d.disabled, d.classes, d.during = known, disabled, classes, nil
	return fetch
}

// RequestRefresh schedules a fetch by Run; it never blocks.
func (d *Directory) RequestRefresh() {
	select {
	case d.refresh <- struct{}{}:
	default: // one is already pending
	}
}

// Refresh fetches the states and registries and sends them to the attached host as a
// snapshot. On failure nothing is sent. ErrNeedFull: the host did not take it. Fetches
// run one at a time: the host's Directory runs with the fetch lock held and must not
// call Refresh or Run.
//
// The state events during a fetch, in the order of their windows:
//   - while it reads, each goes to the host at once, as without a fetch, and is kept: the
//     read may be older than it is, so the kept states are put on top of the read when
//     the snapshot is built;
//   - from then on until the host's Directory has returned, each is only kept: sent
//     earlier, the snapshot that follows would undo it with an older state. They go to
//     the host as one state update right after the snapshot, before any later event
//     (finish holds statusMu, as stateEvent does).
//
// Too many entities with events to keep make the snapshot not current (keepLocked); a
// fetch that fails sends the events of its reading only once.
func (d *Directory) Refresh(ctx context.Context) error {
	d.fetchMu.Lock()
	defer d.fetchMu.Unlock()
	if err := d.awaitStart(ctx); err != nil {
		return err
	}
	d.mu.Lock()
	h, rev := d.host, d.changes
	if h != nil {
		d.during = map[string]bool{}
		d.phase, d.kept, d.overflow = phaseReading, map[string]*State{}, false
	}
	d.mu.Unlock()
	if h == nil {
		return errNoHost
	}
	defer d.finish(h)
	started := d.now()
	states, err := d.src.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("hass: states: %w", err)
	}
	entities, err := d.src.ListEntities(ctx)
	if err != nil {
		return fmt.Errorf("hass: entity registry: %w", err)
	}
	classes, err := d.classesOf(ctx, states, entities)
	if err != nil {
		return fmt.Errorf("hass: entity registry classes: %w", err)
	}
	devices, err := d.src.ListDevices(ctx)
	if err != nil {
		return fmt.Errorf("hass: device registry: %w", err)
	}
	areaList, err := d.src.ListAreas(ctx)
	if err != nil {
		return fmt.Errorf("hass: area registry: %w", err)
	}
	floorList, err := d.src.ListFloors(ctx)
	if err != nil {
		return fmt.Errorf("hass: floor registry: %w", err)
	}
	areas, resources, known, disabled, reshaped := directoryOf(states, entities, classes, devices, areaList, floorList)
	if reshaped > 0 {
		d.log.Warn("area or floor IDs that are no area identifiers reshaped", "count", reshaped)
	}
	unit := d.unit()
	// statusMu as well, so that no state event's update is on its way meanwhile.
	d.statusMu.Lock()
	d.mu.Lock()
	fetch := d.takeLocked(known, disabled, classes)
	changed := d.coverChangesLocked(resources, classes)
	snapshotStates, renamed := d.buildLocked(states, resources, unit)
	gates, gatesChanged := d.gatesLocked(gateReasons(resources, entities, classes))
	d.mu.Unlock()
	d.statusMu.Unlock()
	d.logCovers(changed, gates, gatesChanged)
	if fetch || renamed {
		d.RequestRefresh()
	}
	s := platform.Snapshot{Rev: rev, Started: started, Areas: areas, Resources: resources, States: snapshotStates}
	if ack := h.Directory(s); ack.NeedFull {
		return ErrNeedFull
	}
	return nil
}

// awaitStart returns once Home Assistant has finished starting, asking it every
// startPoll, once per connection: a fetch while integrations still load would take a part
// of the directory, and a device not loaded yet would be not_found to an agent. Meanwhile
// the core's snapshot stays behind the connection, so agents hear ha_unavailable. After
// startWait since the connection was confirmed the directory is taken as it is, with a
// warning: a household whose start never ends still gets its devices. Before the first
// connection is confirmed, and when a question fails or takes longer than
// startAskTimeout, the fetch fails, and Run retries it; Home Assistant that never answers
// get_config is never taken for started (the gateway decides nothing without its
// configuration either). The caller holds fetchMu, so further fetches wait meanwhile;
// state events and statuses do not.
func (d *Directory) awaitStart(ctx context.Context) error {
	if d.running == nil {
		return nil
	}
	waiting := false
	for {
		d.mu.Lock()
		conn, started, since := d.conn, d.startedConn == d.conn, d.since
		d.mu.Unlock()
		if conn == 0 {
			return errNoConnection
		}
		if started {
			return nil
		}
		askCtx, cancel := context.WithTimeout(ctx, startAskTimeout)
		ok, err := d.running(askCtx)
		cancel()
		if err != nil {
			return fmt.Errorf("hass: whether home assistant has started: %w", err)
		}
		if !ok && d.now().Sub(since) >= d.startWait {
			d.log.Warn("home assistant has not finished starting; taking its directory as it is", "waited", d.startWait.String())
			ok = true
		}
		if ok {
			if waiting {
				d.log.Info("home assistant has started")
			}
			d.mu.Lock()
			// Only for the connection asked on: after a new one, Home Assistant is asked again.
			d.startedConn = max(d.startedConn, conn)
			d.mu.Unlock()
			continue
		}
		if !waiting {
			d.log.Info("waiting for home assistant to finish starting")
			waiting = true
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(d.startPoll):
		}
	}
}

// classesOf reads the registry class of every cover of a fetch: registered, not
// disabled, with a state. It returns the class of each that has one; without such covers,
// it asks nothing.
func (d *Directory) classesOf(ctx context.Context, states []State, entities []EntityEntry) (map[string]string, error) {
	hasState := make(map[string]bool, len(states))
	for _, s := range states {
		hasState[s.EntityID] = true
	}
	var covers []string
	for _, e := range entities {
		if strings.HasPrefix(e.EntityID, "cover.") && e.DisabledBy == "" && hasState[e.EntityID] {
			covers = append(covers, e.EntityID)
		}
	}
	slices.Sort(covers)
	covers = slices.Compact(covers)
	classes := map[string]string{}
	if len(covers) == 0 {
		return classes, nil
	}
	entries, err := d.src.EntityClasses(ctx, covers)
	if err != nil {
		return nil, err
	}
	for id, e := range entries {
		if class := e.Class(); class != "" {
			classes[id] = class
		}
	}
	return classes, nil
}

// buildLocked returns the states of the resources a fetch read, with the states kept
// since it began on top, and starts keeping the events anew until the snapshot is sent
// (phaseSending). The resources become those whose states go to the host, their names the
// names of the view. renamed: a kept state names a resource otherwise than the read, which
// is older; the snapshot keeps the read's name, and another fetch brings the new one. The
// caller holds mu.
func (d *Directory) buildLocked(read []State, resources []platform.Resource, unit string) (states []platform.State, renamed bool) {
	byID := make(map[string]State, len(read))
	for _, s := range read {
		byID[s.EntityID] = s
	}
	for id, s := range d.kept {
		if s == nil {
			// Removed after the read: the read is older, so the entity has no state any
			// more, and the snapshot must not bring back the one the read had.
			delete(byID, id)
			continue
		}
		byID[id] = *s
	}
	states = make([]platform.State, 0, len(resources))
	d.sent = make(map[string]string, len(resources))
	d.identities = make(map[string]string, len(resources))
	d.names = make(map[string]string, len(resources))
	d.caps = make(map[string]map[string]platform.ActionCap, len(resources))
	for _, r := range resources {
		d.sent[r.ID], d.identities[r.ID], d.names[r.ID] = r.Category, r.Identity, r.Name
		s, ok := byID[r.ID]
		if !ok {
			continue
		}
		if _, kept := d.kept[r.ID]; kept && nameOf(s) != r.Name {
			renamed = true
		}
		states = append(states, d.sentStateLocked(r.ID, s, r.Category, unit))
	}
	d.phase, d.kept, d.overflow = phaseSending, map[string]*State{}, false
	return states, renamed
}

// Resource returns the category and the identity of the resource id as the last fetch
// had it, and whether it had it: what the executor compares the target of a command with
// (exec.go). An entity removed since stays until the next fetch, as it does for the
// states.
func (d *Directory) Resource(id string) (category, identity string, ok bool) {
	d.mu.Lock()
	defer d.mu.Unlock()
	category, ok = d.sent[id]
	return category, d.identities[id], ok
}

// Modes returns the modes of action in the caps of the last state of the resource id sent
// to the host; nil if it had none, they do not say, or its state is gone since. The
// executor maps a mode of the vocabulary with them (exec.go).
func (d *Directory) Modes(id, action string) []string {
	d.mu.Lock()
	defer d.mu.Unlock()
	return slices.Clone(d.caps[id][action].Modes)
}

// finish ends a fetch: the events kept since its snapshot was built go to the host as
// one state update, and state events go to the host at once again.
func (d *Directory) finish(h platform.DirectoryHost) {
	unit := d.unit()
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	var u platform.StateUpdate
	if d.phase == phaseSending {
		u = d.keptUpdateLocked(unit)
	}
	d.phase, d.kept, d.overflow, d.during = phaseIdle, nil, false, nil
	d.mu.Unlock()
	if (len(u.States) > 0 || len(u.Gone) > 0) && d.sendStates(h, u) {
		d.RequestRefresh()
	}
}

// keptUpdateLocked returns the kept states of resources of the last snapshot as one state
// update, sorted by ID. The caller holds mu.
func (d *Directory) keptUpdateLocked(unit string) platform.StateUpdate {
	var u platform.StateUpdate
	for _, id := range slices.Sorted(maps.Keys(d.kept)) {
		category, ok := d.sent[id]
		switch s := d.kept[id]; {
		case !ok:
		case s == nil:
			d.goneLocked(id)
			u.Gone = append(u.Gone, id)
		default:
			u.States = append(u.States, d.sentStateLocked(id, *s, category, unit))
		}
	}
	return u
}

// Run attaches h, fetches once, and then fetches on request until ctx ends, and once
// every resync. It waits the debounce after a request, and retries a fetch that failed or
// that the host did not take, waiting twice as long after every failure (retryDelay). A
// request during that time is served by the next attempt, after the current delay.
func (d *Directory) Run(ctx context.Context, h platform.DirectoryHost) error {
	d.Attach(h)
	d.RequestRefresh()
	delay := d.debounce
	for {
		if !d.wait(ctx, delay) {
			return ctx.Err()
		}
		select { // requests that arrived during the wait are covered by this fetch
		case <-d.refresh:
		default:
		}
		if err := d.Refresh(ctx); err != nil {
			if ctx.Err() == nil {
				d.log.Warn("directory refresh failed, retrying", "error", err)
				d.RequestRefresh()
				delay = retryDelay(delay, d.debounce, err)
			}
			continue
		}
		delay = d.debounce
	}
}

// retryDelay is the wait before the next attempt after one that took delay failed with
// err: twice as long, up to maxRefusedDelay if the host refused the snapshot
// (ErrNeedFull) and up to maxRetryDelay if the fetch failed, but never shorter than the
// debounce.
func retryDelay(delay, debounce time.Duration, err error) time.Duration {
	limit := maxRetryDelay
	if errors.Is(err, ErrNeedFull) {
		limit = maxRefusedDelay
	}
	return max(min(2*delay, limit), debounce)
}

// wait waits for a requested fetch and then delay, or for the periodic one; false once
// ctx ends.
func (d *Directory) wait(ctx context.Context, delay time.Duration) bool {
	select {
	case <-ctx.Done():
		return false
	case <-time.After(d.resync):
		return true
	case <-d.refresh:
	}
	select {
	case <-ctx.Done():
		return false
	case <-time.After(delay):
		return true
	}
}
