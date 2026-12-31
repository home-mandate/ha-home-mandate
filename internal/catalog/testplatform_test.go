// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// testPlatform is a scriptable platform: what an adapter reads of it. A resource names the
// room it is in; read adds the floor. Its slices are replaced, never changed in place: a
// fetch may still hold the old ones.
type testPlatform struct {
	mu        sync.Mutex
	resources []platform.Resource
	areas     []platform.Area
	states    []platform.State
	err       error
	reads     int
	// during runs once in a read, after the states were read and before the directory is:
	// what it changes is newer than the states of that read.
	during func()
}

func (p *testPlatform) set(fn func(*testPlatform)) {
	p.mu.Lock()
	defer p.mu.Unlock()
	fn(p)
}

func (p *testPlatform) readCount() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.reads
}

// read returns the platform as a snapshot without a revision.
func (p *testPlatform) read() (platform.Snapshot, error) {
	p.mu.Lock()
	p.reads++
	states, during := p.states, p.during
	p.during = nil
	p.mu.Unlock()
	if during != nil {
		during()
	}
	p.mu.Lock()
	defer p.mu.Unlock()
	return platform.Snapshot{Areas: listed(p.areas, p.resources), Resources: onFloors(p.resources, p.areas), States: states}, p.err
}

// listed are areas and those that only a resource or a room names, under their ID.
func listed(areas []platform.Area, resources []platform.Resource) []platform.Area {
	out := slices.Clone(areas)
	add := func(id string, floor bool) {
		if id != "" && !slices.ContainsFunc(out, func(a platform.Area) bool { return a.ID == id }) {
			out = append(out, platform.Area{ID: id, Name: id, Floor: floor})
		}
	}
	for _, r := range resources {
		for _, room := range r.Areas {
			add(room, false)
		}
	}
	for _, a := range areas {
		add(a.Parent, true)
	}
	return out
}

// onFloors are resources with the floors of their rooms, the floors first: the order of an
// adapter says nothing.
func onFloors(resources []platform.Resource, areas []platform.Area) []platform.Resource {
	parent := map[string]string{}
	for _, a := range areas {
		parent[a.ID] = a.Parent
	}
	out := slices.Clone(resources)
	for i, r := range out {
		out[i].Areas = nil
		for _, room := range r.Areas {
			if floor := parent[room]; floor != "" {
				out[i].Areas = append(out[i].Areas, floor)
			}
			out[i].Areas = append(out[i].Areas, room)
		}
	}
	return out
}

// maxKept is how many resources the test adapter keeps the state events of during a fetch.
const maxKept = 100

// testAdapter reports a testPlatform as an adapter without revisions of its own does: it
// counts the changes it learns of, tells the core of each with a status, and reads
// everything again when asked to (fetch). State events go to the core at once; while a fetch
// runs they are kept as well, and are newer than what it reads.
type testAdapter struct {
	src     *testPlatform
	refresh chan struct{}

	fetchMu sync.Mutex // one fetch at a time
	// sendMu keeps what the host gets in the order of the changes; it is taken before mu.
	sendMu    sync.Mutex
	mu        sync.Mutex
	host      platform.DirectoryHost
	connected bool
	changes   uint64
	missed    uint64
	sent      map[string]bool // resources of the last snapshot
	reading   bool            // a fetch runs
	sending   bool            // its snapshot is on the way: state events wait behind it
	kept      map[string]*platform.State
	overflow  bool
}

func newTestAdapter(src *testPlatform) *testAdapter {
	return &testAdapter{src: src, refresh: make(chan struct{}, 1), sent: map[string]bool{}}
}

func (a *testAdapter) attach(h platform.DirectoryHost) { a.tell(func() { a.host = h }) }

// tell changes what the adapter knows and sends the status.
func (a *testAdapter) tell(fn func()) {
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	a.mu.Lock()
	fn()
	st, h := a.statusLocked(), a.host
	a.mu.Unlock()
	if h != nil {
		h.Status(st)
	}
}

func (a *testAdapter) statusLocked() platform.Status {
	return platform.Status{Connected: a.connected, Behind: a.changes, Missed: a.missed}
}

func (a *testAdapter) loss() { a.changes++; a.missed = a.changes }

// changed: the directory changed, in what the next fetch reads.
func (a *testAdapter) changed() {
	a.tell(func() { a.changes++ })
	a.request()
}

// lost: an event was lost or could not be read; it may stand for any change.
func (a *testAdapter) lost() {
	a.tell(a.loss)
	a.request()
}

func (a *testAdapter) disconnected() { a.tell(func() { a.loss(); a.connected = false }) }

func (a *testAdapter) reconnected() {
	a.tell(func() { a.loss(); a.connected = true })
	a.request()
}

// request asks run for a fetch; it never blocks.
func (a *testAdapter) request() {
	select {
	case a.refresh <- struct{}{}:
	default:
	}
}

// state is the event of a new state of a resource, gone the one of a state that is no more.
func (a *testAdapter) state(st platform.State) { a.stateEvent(st.ID, &st) }
func (a *testAdapter) gone(id string)          { a.stateEvent(id, nil) }

func (a *testAdapter) stateEvent(id string, st *platform.State) {
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	a.mu.Lock()
	lost := a.reading && a.keepLocked(id, st)
	if lost {
		a.loss()
	}
	known, sending, status, h := a.sent[id], a.sending, a.statusLocked(), a.host
	a.mu.Unlock()
	if lost {
		h.Status(status)
	}
	if lost || !known { // a resource the core does not know yet comes with the next fetch
		a.request()
	}
	if known && !sending {
		sendStates(h, stateUpdate(id, st))
	}
}

// sendStates sends u, which no test means to be refused as a whole: that would leave the
// catalog without the state, and the test without the case it is about.
func sendStates(h platform.DirectoryHost, u platform.StateUpdate) {
	if ack := h.States(u); ack.NeedFull {
		panic(fmt.Sprintf("the core refuses %+v", u))
	}
}

func stateUpdate(id string, st *platform.State) platform.StateUpdate {
	if st == nil {
		return platform.StateUpdate{Gone: []string{id}}
	}
	return platform.StateUpdate{States: []platform.State{*st}}
}

// keepLocked keeps the latest event of id and reports whether one is lost: beyond maxKept,
// and a removal a later state replaces, whose ID another resource may have taken.
func (a *testAdapter) keepLocked(id string, st *platform.State) bool {
	prev, had := a.kept[id]
	if !had && len(a.kept) >= maxKept {
		first := !a.overflow
		a.overflow = true
		return first
	}
	a.kept[id] = st
	return had && prev == nil && st != nil
}

// fetch reads the platform and sends the snapshot, with the states of the events since the
// read began on top, and then those that came while it was on its way.
func (a *testAdapter) fetch() error {
	a.fetchMu.Lock()
	defer a.fetchMu.Unlock()
	a.mu.Lock()
	rev, h := a.changes, a.host
	a.reading, a.kept, a.overflow = true, map[string]*platform.State{}, false
	a.mu.Unlock()
	started := time.Now()
	s, err := a.src.read()
	s.Rev, s.Started = rev, started
	if err != nil {
		a.mu.Lock()
		a.reading = false
		a.mu.Unlock()
		return err
	}
	a.sendMu.Lock()
	a.mu.Lock()
	a.sent = map[string]bool{}
	for _, r := range s.Resources {
		a.sent[r.ID] = true
	}
	s.States = a.newestLocked(s.States)
	a.sending, a.kept, a.overflow = true, map[string]*platform.State{}, false
	a.mu.Unlock()
	a.sendMu.Unlock()
	ack := h.Directory(s)
	a.sendMu.Lock()
	defer a.sendMu.Unlock()
	a.mu.Lock()
	kept := a.kept
	a.reading, a.sending = false, false
	a.mu.Unlock()
	for _, id := range slices.Sorted(maps.Keys(kept)) {
		if a.sent[id] {
			sendStates(h, stateUpdate(id, kept[id]))
		}
	}
	if ack.NeedFull {
		return fmt.Errorf("the core asks for a whole snapshot: %v", ack.Rejected)
	}
	return nil
}

// newestLocked are the states read of the resources sent, with the kept ones on top.
func (a *testAdapter) newestLocked(read []platform.State) []platform.State {
	for id, st := range a.kept {
		read = withoutState(read, id)
		if st != nil {
			read = withState(read, *st)
		}
	}
	return slices.DeleteFunc(slices.Clone(read), func(s platform.State) bool { return !a.sent[s.ID] })
}

// run fetches on request, a little after it, until ctx ends.
func (a *testAdapter) run(ctx context.Context, h platform.DirectoryHost, debounce time.Duration) {
	a.attach(h)
	a.request()
	for {
		select {
		case <-ctx.Done():
			return
		case <-a.refresh:
		}
		time.Sleep(debounce) // a burst of changes is one fetch
		select {
		case <-a.refresh:
		default:
		}
		if a.fetch() != nil {
			a.request()
		}
	}
}

// rig is a catalog the test adapter fills from src, as an adapter does in the gateway:
// every message passes through JSON (fake.JSON). The adapter fetches only when the test
// says so (refresh).
type rig struct {
	src *testPlatform
	dir *testAdapter
	c   *Catalog
}

// newRig returns the rig of a new catalog, without a confirmed connection.
func newRig(tb testing.TB, src *testPlatform) *rig {
	r := &rig{src: src, dir: newTestAdapter(src), c: New(nil)}
	r.dir.attach(fake.JSON(tb, fake.DirectoryOnly(r.c)))
	return r
}

// connected is newRig with its first connection.
func connected(tb testing.TB, src *testPlatform) *rig {
	r := newRig(tb, src)
	r.dir.reconnected()
	return r
}

// loaded is connected and refreshed.
func loaded(t *testing.T, src *testPlatform) *rig {
	t.Helper()
	r := connected(t, src)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) refresh() error { return r.dir.fetch() }

// refreshDuring is refresh with during run while it reads: the states are read, the
// directory is not yet.
func (r *rig) refreshDuring(during func()) error {
	r.src.set(func(p *testPlatform) { p.during = during })
	return r.refresh()
}

// run runs the adapter until the test ends.
func (r *rig) run(t *testing.T, debounce time.Duration) {
	t.Helper()
	r.dir = newTestAdapter(r.src)
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		r.dir.run(ctx, fake.JSON(t, fake.DirectoryOnly(r.c)), debounce)
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// text is a reported text reading, percent a reported number in percent.
func text(s string) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: s}, Quality: platform.QualityReported}
}

func percent(n float64) platform.Reading {
	return platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: n}, Quality: platform.QualityReported, Unit: "%"}
}

// on is an available state of id with the state s.
func on(id, s string) platform.State {
	return platform.State{ID: id, Available: true, Readings: map[string]platform.Reading{"state": text(s)}}
}

// with is st with the reading name.
func with(st platform.State, name string, r platform.Reading) platform.State {
	readings := map[string]platform.Reading{name: r}
	for n, old := range st.Readings {
		if n != name {
			readings[n] = old
		}
	}
	st.Readings = readings
	return st
}

// stateText is the state of d as people know it.
func stateText(d Device) string {
	r := d.Readings["state"]
	switch {
	case !d.Available:
		return "unavailable"
	case r.Quality == platform.QualityUnknown:
		return "unknown"
	}
	return r.Value.Text
}

// withState returns a copy of states in which s replaces the state of its resource or is
// added.
func withState(states []platform.State, s platform.State) []platform.State {
	out := slices.Clone(states)
	for i := range out {
		if out[i].ID == s.ID {
			out[i] = s
			return out
		}
	}
	return append(out, s)
}

// withoutState returns a copy of states without the state of id.
func withoutState(states []platform.State, id string) []platform.State {
	return slices.DeleteFunc(slices.Clone(states), func(s platform.State) bool { return s.ID == id })
}

// stateOf returns the state of id in states.
func stateOf(states []platform.State, id string) (platform.State, bool) {
	i := slices.IndexFunc(states, func(s platform.State) bool { return s.ID == id })
	if i < 0 {
		return platform.State{}, false
	}
	return states[i], true
}

// withResource returns a copy of resources in which fn changed the resource id.
func withResource(resources []platform.Resource, id string, fn func(*platform.Resource)) []platform.Resource {
	out := slices.Clone(resources)
	for i := range out {
		if out[i].ID == id {
			fn(&out[i])
		}
	}
	return out
}

// withoutResource returns a copy of resources without id.
func withoutResource(resources []platform.Resource, id string) []platform.Resource {
	return slices.DeleteFunc(slices.Clone(resources), func(r platform.Resource) bool { return r.ID == id })
}

// rename is renamed on src.
func rename(src *testPlatform, old, id string) {
	src.set(func(p *testPlatform) { renamed(p, old, id) })
}
