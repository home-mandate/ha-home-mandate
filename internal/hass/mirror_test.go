// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// mirror is the core as the directory sees it: it keeps what the adapter sends by the rules
// of the platform contract (platform.Check, platform.CheckStates) and knows when that is
// current. Tests compare it with a mirror of a fresh adapter on the same Home Assistant:
// what the adapter told in many steps must be what it tells in one.
type mirror struct {
	tb        testing.TB
	mu        sync.Mutex
	resources map[string]platform.Resource
	states    map[string]platform.State
	areas     []platform.Area
	status    platform.Status
	rev       uint64
	// fresh is the newest change whose events may be lost, the first status after a lost
	// connection included (platform.Status).
	fresh uint64
	taken bool // a snapshot was taken, none refused since
}

// mirrored is a device of the mirror: a resource with its state.
type mirrored struct {
	platform.Resource `json:"resource"`
	platform.State    `json:"state"`
}

func newMirror(tb testing.TB) *mirror {
	return &mirror{tb: tb, resources: map[string]platform.Resource{}, states: map[string]platform.State{}}
}

func (m *mirror) Status(s platform.Status) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.fresh = max(m.fresh, s.Missed)
	if !s.Connected || !m.status.Connected {
		m.fresh = max(m.fresh, s.Behind)
	}
	m.status = s
}

// Directory takes s; the adapter sends nothing the contract refuses.
func (m *mirror) Directory(s platform.Snapshot) platform.Ack {
	valid, rejected, err := platform.Check(s, everything)
	m.mu.Lock()
	defer m.mu.Unlock()
	if err != nil || len(rejected) != 0 {
		m.taken = false
		m.tb.Errorf("snapshot refused: %v, %v", err, rejected)
		return platform.Ack{NeedFull: true, Rejected: rejected}
	}
	m.resources, m.states = map[string]platform.Resource{}, map[string]platform.State{}
	for _, r := range valid.Resources {
		m.resources[r.ID] = r
	}
	for _, st := range valid.States {
		m.states[st.ID] = st
	}
	m.areas, m.rev, m.taken = valid.Areas, valid.Rev, true
	return platform.Ack{}
}

func (m *mirror) Changed(platform.Update) platform.Ack {
	panic("the Home Assistant adapter sends no updates")
}

func (m *mirror) States(u platform.StateUpdate) platform.Ack {
	m.mu.Lock()
	defer m.mu.Unlock()
	valid, rejected, err := platform.CheckStates(u, func(id string) (string, bool) {
		r, ok := m.resources[id]
		return r.Category, ok
	}, everything)
	if err != nil || len(rejected) != 0 {
		m.tb.Errorf("states refused: %v, %v", err, rejected)
		return platform.Ack{NeedFull: err != nil, Rejected: rejected}
	}
	for _, st := range valid.States {
		m.states[st.ID] = st
	}
	for _, id := range valid.Gone {
		delete(m.states, id)
	}
	return platform.Ack{}
}

// Ready tells whether the mirror has every change the adapter knows of.
func (m *mirror) Ready() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.taken && m.status.Connected && m.rev >= m.status.Behind
}

// Readable tells whether no event may be lost since the last snapshot, though it may lie
// behind a change the adapter knows of.
func (m *mirror) Readable() bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.taken && m.status.Connected && m.rev >= m.fresh
}

// Lookup returns the device id: a resource with a state.
func (m *mirror) Lookup(id string) (mirrored, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	r, known := m.resources[id]
	st, has := m.states[id]
	if !known || !has {
		return mirrored{}, false
	}
	return mirrored{r, st}, true
}

// All returns every device, sorted by ID.
func (m *mirror) All() []mirrored {
	var out []mirrored
	for _, id := range m.ids() {
		if d, ok := m.Lookup(id); ok {
			out = append(out, d)
		}
	}
	return out
}

// ids are the IDs of the resources of the last snapshot, sorted, also those without a state.
func (m *mirror) ids() []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.Sorted(maps.Keys(m.resources))
}

func (m *mirror) Areas() []platform.Area {
	m.mu.Lock()
	defer m.mu.Unlock()
	return slices.SortedFunc(slices.Values(m.areas), func(a, b platform.Area) int { return strings.Compare(a.ID, b.ID) })
}

// rig is a mirror the adapter fills from src: every message passes through JSON
// (fake.JSON), and events go to the adapter. It fetches only when the test says so (refresh).
type rig struct {
	tb  testing.TB
	src DirectorySource
	dir *Directory
	c   *mirror
}

// newRig returns the rig of a new mirror, without a confirmed connection.
func newRig(tb testing.TB, src DirectorySource) *rig {
	c := newMirror(tb)
	dir := NewDirectory(DirectoryConfig{Source: src})
	dir.Attach(fake.JSON(tb, fake.DirectoryOnly(c)))
	return &rig{tb: tb, src: src, dir: dir, c: c}
}

// connected is newRig with the subscriptions of its first connection confirmed.
func connected(tb testing.TB, src DirectorySource) *rig {
	r := newRig(tb, src)
	r.dir.Reconnected(context.Background(), true)
	return r
}

// loaded is connected and refreshed.
func loaded(t *testing.T, src DirectorySource) *rig {
	t.Helper()
	r := connected(t, src)
	if err := r.refresh(); err != nil {
		t.Fatal(err)
	}
	return r
}

func (r *rig) refresh() error { return r.dir.Refresh(context.Background()) }

// handle delivers events as the connection does.
func (r *rig) handle(events ...Event) {
	for _, e := range events {
		r.dir.HandleEvent(e)
	}
}

// run runs the adapter until the test ends.
func (r *rig) run(t *testing.T, debounce time.Duration) {
	t.Helper()
	dir := NewDirectory(DirectoryConfig{Source: r.src, Debounce: debounce})
	r.dir = dir
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		_ = dir.Run(ctx, fake.JSON(t, fake.DirectoryOnly(r.c)))
		close(done)
	}()
	t.Cleanup(func() {
		cancel()
		<-done
	})
}

// haEvent is an event of Home Assistant with data as JSON.
func haEvent(t testing.TB, typ string, data any) Event {
	t.Helper()
	raw, err := json.Marshal(data)
	if err != nil {
		t.Fatal(err)
	}
	return Event{EventType: typ, Data: raw}
}

// stateText is the state of d as Home Assistant shows it.
func stateText(d mirrored) string {
	r := d.Readings["state"]
	switch {
	case !d.Available:
		return stateUnavailable
	case r.Quality == platform.QualityUnknown:
		return stateUnknown
	}
	return r.Value.Text
}
