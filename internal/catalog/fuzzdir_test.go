// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"slices"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// What FuzzDirectory draws from: few values, so that messages meet the same resources
// again, valid and invalid ones mixed.
var (
	dirIDs        = []string{"light.a", "lock.b", "cover.d", "sensor.c", "bad id"}
	dirIdentities = []string{"i0", "i1", "i2", "i3", ""}
	dirCategories = []string{"light", "lock", "gate", "sensor", "toaster"}
	dirAreaIDs    = []string{"a1", "f1", "a2", "nowhere"}
	dirValues     = []string{"on", "off", "21.5"}
)

// The messages of FuzzDirectory; the first byte of each picks one.
const (
	dirOpSnapshot = iota
	dirOpUpdate
	dirOpStatus
	dirOpState
	dirOps
)

// dirModel is what the catalog must hold: the adapter's last status and the last
// snapshot it took, as sent, with the states of the state updates since.
type dirModel struct {
	t            *testing.T
	in           []byte
	start        time.Time
	clock, since time.Time // the time now; when the newest connection was made
	connected    bool
	behind       uint64
	// freshRev is the revision of the newest connection: no snapshot before it is read.
	freshRev uint64
	// removed: a state update removed the state of a resource of the snapshot taken.
	removed bool
	taken   *platform.Snapshot
	refused bool
	// whole: a snapshot begun on the newest connection and not before freshRev was taken, so
	// that updates may follow.
	whole bool
}

func (m *dirModel) next() byte {
	if len(m.in) == 0 {
		return 0
	}
	b := m.in[0]
	m.in = m.in[1:]
	return b
}

func (m *dirModel) pick(list []string) string { return list[int(m.next())%len(list)] }

func (m *dirModel) resource() platform.Resource {
	r := platform.Resource{ID: m.pick(dirIDs), Identity: m.pick(dirIdentities), Category: m.pick(dirCategories)}
	for mask := m.next(); mask != 0; mask >>= 1 {
		if mask&1 != 0 && len(r.Areas) < len(dirAreaIDs) {
			r.Areas = append(r.Areas, dirAreaIDs[len(r.Areas)])
		}
		if mask&2 != 0 {
			r.Name = "Name"
		}
	}
	return r
}

func (m *dirModel) areas() []platform.Area {
	switch m.next() % 4 {
	case 0:
		return nil
	case 1:
		return []platform.Area{{ID: "a1", Name: "Room", Parent: "f1"}, {ID: "f1", Name: "Floor", Floor: true}}
	case 2:
		return []platform.Area{{ID: "a1"}, {ID: "f1", Floor: true}, {ID: "a2", Parent: "a1"}}
	}
	return []platform.Area{{ID: "a1", Parent: "a2"}, {ID: "a2", Parent: "a1"}} // a cycle: refused
}

func (m *dirModel) resources() []platform.Resource {
	var out []platform.Resource
	for range m.next() % 5 {
		out = append(out, m.resource())
	}
	return out
}

// states returns a state for some of resources, in their order: a resource named twice
// may get two.
func (m *dirModel) states(resources []platform.Resource) []platform.State {
	var out []platform.State
	for _, r := range resources {
		if m.next()%3 != 0 {
			out = append(out, m.state(r.ID))
		}
	}
	return out
}

// state returns a state of id: available or not, now and then with a reading the
// category may not have.
func (m *dirModel) state(id string) platform.State {
	b := m.next()
	st := on(id, m.pick(dirValues))
	st.Available = b&1 == 0
	if b&2 != 0 {
		st.Readings["brightness"] = platform.Reading{Value: platform.Value{Kind: platform.KindNumber, Number: 1}, Quality: platform.QualityReported}
	}
	return st
}

// setState is what a state update with st, or with id gone (st nil), does to the
// model: the state of a resource of the snapshot taken is replaced or removed. A resource
// the catalog left out of that snapshot (platform.Check) gets no state: an update naming
// it removes the state the snapshot sent for it, so that an update that later makes the
// resource valid brings no state the catalog never took.
func (m *dirModel) setState(id string, st *platform.State) {
	if m.taken == nil {
		return
	}
	if !m.accepted(id) {
		st = nil
	}
	s := *m.taken
	s.States = slices.DeleteFunc(slices.Clone(s.States), func(x platform.State) bool { return x.ID == id })
	if st != nil {
		s.States = append(s.States, *st)
	}
	m.taken = &s
}

// accepted reports whether id is a resource the catalog took from the snapshot taken.
func (m *dirModel) accepted(id string) bool {
	if m.taken == nil {
		return false
	}
	checked, _, err := platform.Check(*m.taken, vocabularyV0())
	return err == nil && slices.ContainsFunc(checked.Resources, func(r platform.Resource) bool { return r.ID == id })
}

func (m *dirModel) started() time.Time {
	if m.next()%8 == 0 {
		return time.Time{}
	}
	switch m.next() % 4 {
	case 0:
		return m.start
	case 1:
		return m.clock.Add(time.Hour) // the adapter's clock runs ahead
	}
	return m.clock
}

// take is what the catalog does with s, in the model.
func (m *dirModel) take(s platform.Snapshot) {
	if _, _, err := platform.Check(s, vocabularyV0()); err != nil {
		m.refused = true
		return
	}
	if s.Started.After(m.clock) {
		s.Started = m.clock
	}
	m.taken, m.refused, m.removed = &s, false, false
}

// fresh returns a catalog that was given only the model's status and last snapshot taken,
// with the states of the model.
func (m *dirModel) fresh() *Catalog {
	c := New(nil)
	c.Status(platform.Status{Connected: m.connected, Behind: m.behind})
	if m.taken != nil {
		c.Directory(*m.taken)
	}
	return c
}

// FuzzDirectory: whatever snapshots with states, updates, state updates and statuses an
// adapter sends, valid or not, the catalog never panics, answers as the rules of platform
// say, offers what a fresh catalog given only the last snapshot it took offers, with the
// states of the state updates since, and is ready exactly when that snapshot covers the
// status and every loss, was not begun before the newest connection, and nothing was refused since; it is readable as well, and also behind the status
// while that snapshot is of the newest connection.
func FuzzDirectory(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{dirOpSnapshot, 1, 4, 0, 0, 0, 1, 1, 1, 1, 3, 2, 2, 2, 0, 5},
		{dirOpSnapshot, 1, 2, 0, 0, 0, 1, 1, 1, 1, 0, 2, dirOpUpdate, 0, 0, 1, 2, 2, 2, 1, 3, 1, dirOpStatus, 3, 2},
		{dirOpSnapshot, 3, 1, 0, 0, 0, 1, dirOpUpdate, 9, 1, 1, dirOpSnapshot, 1, 1, 0, 0, 0, 0, dirOpState, 0, 1, dirOpState, 3, 0},
		{dirOpSnapshot, 2, 2, 0, 0, 0, 0, 0, 0, 0, 0, 1, dirOpUpdate, 0, 0, 0, 1, 1, 0, 0, 0},
		{dirOpStatus, 0, 0, dirOpSnapshot, 1, 1, 2, 1, 3, 7, 1, dirOpStatus, 1, 1},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		c := New(nil)
		h := fake.JSON(t, fake.DirectoryOnly(c))
		start := time.Now()
		m := &dirModel{t: t, in: in, start: start, clock: start, since: start, connected: true}
		c.now = func() time.Time { return m.clock }
		h.Status(platform.Status{Connected: true})
		for n := 0; len(m.in) > 0 && n < maxFuzzOps; n++ {
			switch m.next() % dirOps {
			case dirOpSnapshot:
				s := platform.Snapshot{Rev: uint64(m.next() % 4), Started: m.started(), Areas: m.areas(), Resources: m.resources()}
				s.States = m.states(s.Resources)
				ack := h.Directory(s)
				m.take(s)
				m.whole = m.taken != nil && !m.taken.Started.Before(m.since) && m.taken.Rev >= m.freshRev
				if ack.NeedFull != m.refused {
					t.Fatalf("snapshot %+v: ack %+v, want NeedFull %v", s, ack, m.refused)
				}
			case dirOpUpdate:
				u := platform.Update{From: uint64(m.next() % 4), Started: m.started(), Changed: m.resources()}
				u.To = u.From + uint64(m.next()%2)
				if m.next()%2 == 0 && m.taken != nil && len(m.taken.Resources) > 0 {
					u.Removed = []string{m.taken.Resources[0].ID}
				}
				if m.next()%3 == 0 {
					u.SetAreas, u.Areas = true, m.areas()
				}
				ack := h.Changed(u)
				switch next, err := platform.Apply(derefOr(m.taken), u); {
				case m.taken == nil || m.refused || !m.whole || err != nil:
					m.refused = true
				default:
					m.take(next)
				}
				if ack.NeedFull != m.refused {
					t.Fatalf("update %+v: ack %+v, want NeedFull %v", u, ack, m.refused)
				}
			case dirOpStatus:
				b := m.next()
				now, missed := b&1 != 0, uint64(m.next()%6)
				m.freshRev = max(m.freshRev, missed)
				if !now || !m.connected {
					m.freshRev = max(m.freshRev, uint64(b>>1)%5)
				}
				m.clock = m.clock.Add(time.Millisecond)
				if !m.connected && now {
					m.since, m.whole = m.clock, false
				}
				if m.taken == nil || m.taken.Rev < m.freshRev {
					m.whole = false
				}
				m.connected, m.behind = now, uint64(b>>1)%5
				h.Status(platform.Status{Connected: m.connected, Behind: m.behind, Missed: missed})
			default:
				id := m.pick(dirIDs)
				var u platform.StateUpdate
				if m.next()%3 == 0 {
					u.Gone = []string{id}
					m.removed = m.removed || m.accepted(id)
					m.setState(id, nil)
				} else {
					st := m.state(id)
					u.States = []platform.State{st}
					m.setState(id, &st)
				}
				if ack := h.States(u); ack.NeedFull {
					t.Fatalf("state update %+v: ack %+v", u, ack)
				}
			}
			fresh := m.fresh()
			if !sameCatalog(c, fresh) {
				t.Fatalf("catalog %v %v\nfresh %v %v", devicesOf(c), c.Areas(), devicesOf(fresh), fresh.Areas())
			}
			// Of the newest connection, whatever the revisions say.
			usable := m.taken != nil && !m.refused && m.connected && !m.taken.Started.Before(m.since)
			want := usable && m.taken.Rev >= m.behind && m.taken.Rev >= m.freshRev
			if c.Ready() != want {
				t.Fatalf("ready %v, want %v", c.Ready(), want)
			}
			// Readable as Ready, but behind a change (for less than StaleReadMax here).
			readable := usable && m.taken.Rev >= m.freshRev &&
				(m.taken.Rev >= m.behind || !m.removed)
			if c.Readable() != readable {
				t.Fatalf("readable %v, want %v", c.Readable(), readable)
			}
		}
	})
}

// derefOr returns *s, or no snapshot.
func derefOr(s *platform.Snapshot) platform.Snapshot {
	if s == nil {
		return platform.Snapshot{}
	}
	return *s
}
