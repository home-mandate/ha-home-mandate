// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// DirectorySource is what the directory reads from Home Assistant; Client is one.
type DirectorySource interface {
	GetStates(ctx context.Context) ([]State, error)
	ListEntities(ctx context.Context) ([]EntityEntry, error)
	ListDevices(ctx context.Context) ([]Device, error)
	ListAreas(ctx context.Context) ([]Area, error)
	ListFloors(ctx context.Context) ([]Floor, error)
}

// StateSink takes the states a fetch of the directory read. The states of entities stay
// on the Home Assistant path for now (#238): Fetching runs before a fetch reads anything,
// so that state changes from then on can be put on top of what it read, and Fetched
// right before the snapshot of the same fetch is sent. A fetch that fails sends neither.
type StateSink interface {
	Fetching()
	Fetched([]State)
}

// DirectoryConfig configures NewDirectory.
type DirectoryConfig struct {
	Source DirectorySource
	// States takes the states every fetch read; nil: nobody.
	States StateSink
	// Debounce is the wait after a request, so that a burst of registry events causes
	// one fetch; it is also the first wait before a failed fetch is tried again.
	Debounce time.Duration
	Logger   *slog.Logger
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
)

// ErrNeedFull: the host refused the snapshot or asked for another one.
var ErrNeedFull = errors.New("hass: the core asks for a whole snapshot")

// errNoHost: Refresh before Attach or Run.
var errNoHost = errors.New("hass: no host attached to the directory")

// Directory is the Home Assistant adapter of the directory (platform.Adapter): it reads
// the states and the four registries, sends them to the core as a whole snapshot, and
// tells the core with a status when what it sent is outdated. Home Assistant has no
// revisions; the adapter counts the changes it learns of (registry events, a lost or new
// connection, state events that add or remove an entity or change its category, and
// malformed state events) and fetches again after each.
type Directory struct {
	src      DirectorySource
	sink     StateSink
	log      *slog.Logger
	debounce time.Duration
	refresh  chan struct{}
	now      func() time.Time
	resync   time.Duration

	// fetchMu lets one fetch run at a time. statusMu orders the statuses sent, so the
	// host never sees an older one after a newer; it is taken before mu.
	fetchMu  sync.Mutex
	statusMu sync.Mutex
	mu       sync.Mutex
	host     platform.Host
	// connected is set by Reconnected and cleared by Disconnected; false until the
	// subscriptions of the first connection are confirmed.
	connected bool
	// changes counts the changes learnt of: the Rev of a fetch is its value when the
	// fetch starts, so a snapshot covers every change counted before.
	changes uint64
	// known is the category of every resource of the last fetch, kept current by state
	// events; disabled are the disabled entities of the last fetch.
	known    map[string]string
	disabled map[string]bool
	// during are the categories state events gave entities while a fetch reads ("" for a
	// removed entity); nil while none does. The fetch's own read may be older.
	during map[string]string
}

var _ platform.Adapter = (*Directory)(nil)

// NewDirectory returns the adapter; Run or Attach connects it to the core.
func NewDirectory(cfg DirectoryConfig) *Directory {
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	return &Directory{src: cfg.Source, sink: cfg.States, log: log, debounce: cfg.Debounce, refresh: make(chan struct{}, 1),
		now: time.Now, resync: directoryResync}
}

// Attach makes h the host of the directory and sends it the status. Run does this; call
// it directly only to drive Refresh in step, as tests do.
func (d *Directory) Attach(h platform.Host) {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	d.host = h
	st := d.statusLocked()
	d.mu.Unlock()
	h.Status(st)
}

func (d *Directory) statusLocked() platform.Status {
	return platform.Status{Connected: d.connected, Behind: d.changes}
}

// learn runs fn under the lock; if it reports a change, the count grows and the host
// gets the new status, in the order of the changes. It runs on Home Assistant's read loop
// and never waits for a fetch.
func (d *Directory) learn(fn func() bool) bool {
	d.statusMu.Lock()
	defer d.statusMu.Unlock()
	d.mu.Lock()
	changed := fn()
	if changed {
		d.changes++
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
	d.learn(func() bool {
		d.connected = false
		return true
	})
}

// Reconnected is called once the subscriptions of a new connection, also the first,
// are confirmed: a fetch that started before may lack the changes made until then, so
// it counts as a change, and a fetch is requested.
func (d *Directory) Reconnected() {
	d.learn(func() bool {
		d.connected = true
		return true
	})
	d.RequestRefresh()
}

// HandleEvent counts registry events and the state events that may change a decision on
// the directory, and requests a fetch after each, also after a state event that adds or
// removes an entity. It runs on Home Assistant's read loop and never blocks on a fetch.
func (d *Directory) HandleEvent(e Event) {
	switch {
	case strings.HasSuffix(e.EventType, "_registry_updated"):
		d.learn(func() bool { return true })
	case e.EventType == EventStateChanged:
		id, state, err := DecodeStateChanged(e.Data)
		if err != nil {
			// It may stand for a change: unknown, so the snapshot may be stale until a fetch.
			d.log.Warn("ignored malformed state_changed event, refreshing")
			d.learn(func() bool { return true })
			break
		}
		fetch := false
		d.learn(func() bool {
			count, again := d.stateChangesLocked(id, state)
			fetch = count || again
			return count
		})
		if !fetch {
			return
		}
	default:
		return
	}
	d.RequestRefresh()
}

// stateChangesLocked tells what a state event means for the directory. count: an entity
// of the adapter's view changes its category, so the catalog would decide on the old one
// until the next snapshot. fetch: the event adds an entity the view does not have, or
// removes one it has; the catalog decides on neither until a snapshot (an entity it has no
// resource for is no device, a removed state removes the device), so the directory only
// needs another fetch. A removed entity stays in the view: if it comes back with another
// category before the next fetch, that counts. The caller holds mu.
func (d *Directory) stateChangesLocked(id string, state *State) (count, fetch bool) {
	if d.disabled[id] {
		return false, false
	}
	before, had := d.known[id]
	if state == nil {
		if d.during != nil {
			d.during[id] = ""
		}
		return false, had
	}
	category := categoryOf(*state)
	if d.during != nil {
		d.during[id] = category
	}
	if !had {
		return false, true
	}
	d.known[id] = category
	return before != category, false
}

// takeLocked makes what a fetch read the adapter's view, with the categories that state
// events during the fetch gave entities of the read on top: the read may be older than
// they are. It reports stale if one of them differs from the read, so that the snapshot
// does not count as current (an event that was counted could otherwise be undone by one
// that the older read hides), and fetch if an event meanwhile added an entity the read
// does not have or removed one it has. The view is updated before the host answers; a snapshot the host
// refuses is fetched again. The caller holds mu.
func (d *Directory) takeLocked(known map[string]string, disabled map[string]bool) (stale, fetch bool) {
	for id, category := range d.during {
		if disabled[id] {
			continue
		}
		read, has := known[id]
		switch {
		case category == "" || !has:
			fetch = fetch || has || category != ""
		case read != category:
			known[id] = category
			stale = true
		}
	}
	d.known, d.disabled, d.during = known, disabled, nil
	return stale, fetch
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
func (d *Directory) Refresh(ctx context.Context) error {
	d.fetchMu.Lock()
	defer d.fetchMu.Unlock()
	d.mu.Lock()
	h, rev := d.host, d.changes
	if h != nil {
		d.during = map[string]string{}
	}
	d.mu.Unlock()
	if h == nil {
		return errNoHost
	}
	defer func() {
		d.mu.Lock()
		d.during = nil
		d.mu.Unlock()
	}()
	started := d.now()
	if d.sink != nil {
		d.sink.Fetching()
	}
	states, err := d.src.GetStates(ctx)
	if err != nil {
		return fmt.Errorf("hass: states: %w", err)
	}
	entities, err := d.src.ListEntities(ctx)
	if err != nil {
		return fmt.Errorf("hass: entity registry: %w", err)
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
	areas, resources, known, disabled, reshaped := directoryOf(states, entities, devices, areaList, floorList)
	if reshaped > 0 {
		d.log.Warn("area or floor IDs that are no area identifiers reshaped", "count", reshaped)
	}
	again := false
	d.learn(func() bool {
		stale, fetch := d.takeLocked(known, disabled)
		again = stale || fetch
		return stale
	})
	if again {
		d.RequestRefresh()
	}
	if d.sink != nil {
		d.sink.Fetched(states)
	}
	if ack := h.Directory(platform.Snapshot{Rev: rev, Started: started, Areas: areas, Resources: resources}); ack.NeedFull {
		return ErrNeedFull
	}
	return nil
}

// Run attaches h, fetches once, and then fetches on request until ctx ends, and once
// every resync. It waits the debounce after a request, and retries a fetch that failed or
// that the host did not take, waiting twice as long after every failure (retryDelay). A
// request during that time is served by the next attempt, after the current delay.
func (d *Directory) Run(ctx context.Context, h platform.Host) error {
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
