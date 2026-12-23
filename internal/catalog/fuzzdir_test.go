// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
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

// dirModel is what the catalog must hold: the states, the adapter's last status and the
// last snapshot it took, as sent.
type dirModel struct {
	t         *testing.T
	in        []byte
	start     time.Time
	states    map[string]string
	connected bool
	behind    uint64
	taken     *platform.Snapshot
	refused   bool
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

func (m *dirModel) started() time.Time {
	if m.next()%8 == 0 {
		return time.Time{}
	}
	return m.start
}

// take is what the catalog does with s, in the model.
func (m *dirModel) take(s platform.Snapshot) {
	if _, _, err := platform.Check(s, vocabularyV0()); err != nil {
		m.refused = true
		return
	}
	m.taken, m.refused = &s, false
}

// fresh returns a catalog that was given only the model's states, status and last
// snapshot taken.
func (m *dirModel) fresh() *Catalog {
	c := New(nil)
	for id, v := range m.states {
		setStates(c, state(id, v, nil))
	}
	c.Status(platform.Status{Connected: m.connected, Behind: m.behind})
	if m.taken != nil {
		c.Directory(*m.taken)
	}
	return c
}

// FuzzDirectory: whatever snapshots, updates and statuses an adapter sends, valid or
// not, and whatever states come between, the catalog never panics, answers as the rules
// of platform say, offers what a fresh catalog given only the last snapshot it took
// offers, and is ready exactly when that snapshot covers the status and nothing was
// refused since.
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
		h := fake.JSON(t, c)
		m := &dirModel{t: t, in: in, start: time.Now(), states: map[string]string{"light.a": "on", "lock.b": "off"}, connected: true}
		for id, v := range m.states {
			setStates(c, state(id, v, nil))
		}
		h.Status(platform.Status{Connected: true})
		for n := 0; len(m.in) > 0 && n < maxFuzzOps; n++ {
			switch m.next() % dirOps {
			case dirOpSnapshot:
				s := platform.Snapshot{Rev: uint64(m.next() % 4), Started: m.started(), Areas: m.areas(), Resources: m.resources()}
				ack := h.Directory(s)
				m.take(s)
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
				case m.taken == nil || m.refused || err != nil:
					m.refused = true
				default:
					m.take(next)
				}
				if ack.NeedFull != m.refused {
					t.Fatalf("update %+v: ack %+v, want NeedFull %v", u, ack, m.refused)
				}
			case dirOpStatus:
				b := m.next()
				m.connected, m.behind = b&1 != 0, uint64(b>>1)%5
				h.Status(platform.Status{Connected: m.connected, Behind: m.behind})
			default:
				id, v := m.pick(dirIDs), m.pick(dirValues)
				if m.next()%3 == 0 {
					delete(m.states, id)
					c.HandleEvent(stateRemoved(t, id))
				} else {
					m.states[id] = v
					c.HandleEvent(stateChanged(t, state(id, v, nil)))
				}
			}
			fresh := m.fresh()
			if !sameCatalog(c, fresh) {
				t.Fatalf("catalog %v %v\nfresh %v %v", devicesOf(c), c.Areas(), devicesOf(fresh), fresh.Areas())
			}
			want := m.taken != nil && !m.refused && m.connected && m.taken.Rev >= m.behind
			if c.Ready() != want {
				t.Fatalf("ready %v, want %v", c.Ready(), want)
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
