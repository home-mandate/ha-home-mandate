// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"cmp"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The resource IDs, rooms, floors, groups and states the fuzz target draws from: few, so
// that operations meet the same resources again. A rename keeps the domain, and the domain
// decides the category.
var (
	fuzzDomains = []string{"light", "switch", "cover", "lock", "sensor", "climate"}
	fuzzNames   = []string{"a", "b", "c", "d"}
	fuzzAreas   = []string{"", "a0", "a1", "a2", "a3"}
	fuzzFloors  = []string{"", "floor:f0", "floor:" + strings.Repeat("f", 58)} // the longest ID an area may have
	fuzzGroups  = []string{"", "d0", "d1", "d2"}
	fuzzValues  = []string{"on", "off", "unavailable", "21.5", ""}
	fuzzCovers  = []string{"gate", "cover"} // the categories a cover may change between
)

// The operations of FuzzEvents; the first byte of each picks one, the bytes after it are
// its parameters. They are those of the Home Assistant adapter's FuzzEvents, so that a seed
// of one is a scenario of the other.
const (
	opSetState = iota
	opRemoveState
	opNewThing
	opRename
	opMoveThing
	opMoveGroup
	opDisable
	opFloor
	opReconnect
	opUnreadable
	opMismatch
	opDuringRefresh
	fuzzOps
)

// maxFuzzOps bounds the operations of one input, so that every input runs quickly.
const maxFuzzOps = 100

func fuzzID(b byte) string {
	return fuzzDomains[int(b)%len(fuzzDomains)] + "." + fuzzNames[int(b)/len(fuzzDomains)%len(fuzzNames)]
}

// fuzzCategory is the category of a resource that no registration says another of.
func fuzzCategory(id string) string {
	domain, _, _ := strings.Cut(id, ".")
	if domain == "cover" {
		return "gate"
	}
	return domain
}

// fuzzState is a state of id: value, and with extra readings or caps, some of which its
// category may not have.
func fuzzState(id, value string, extra byte) platform.State {
	st := on(id, value)
	switch value {
	case "unavailable":
		st = platform.State{ID: id}
	case "":
		st.Readings["state"] = platform.Reading{Quality: platform.QualityUnknown}
	}
	set := func(name string, r platform.Reading) { st = with(st, name, r) }
	switch extra % 7 {
	case 2:
		set("class", text("garage"))
	case 3:
		set("brightness", percent(float64(extra)/255*100))
	case 4:
		set("position", platform.Reading{Quality: platform.QualityUnknown})
		st.Caps = map[string]platform.ActionCap{}
		for i, action := range []string{"open", "close", "stop", "set"} {
			if extra>>i&1 != 0 {
				st.Caps[action] = platform.ActionCap{}
			}
		}
	case 5:
		st.Caps = map[string]platform.ActionCap{"set": {Modes: []string{"hs", "onoff"}}, "turn_on": {}}
	case 6:
		set("class", text("window"))
		set("brightness", platform.Reading{Quality: platform.QualityUnknown, Unit: "%"})
	}
	return st
}

// thing is a registered resource of the model: in room, or where its group is.
type thing struct {
	id, identity, room, group, category string
	off                                 bool // switched off: not in the directory
}

// fuzzHouse is a model platform and the catalog that follows it by the messages of its
// adapter, as the running gateway does: after a change of the directory, a lost event or a
// reconnect the adapter fetches.
type fuzzHouse struct {
	t      *testing.T
	in     []byte
	src    *testPlatform
	things []thing
	groups map[string]string // the room of each group
	names  map[string]string // the names of the resources
	r      *rig
	c      *Catalog
	nextID int
	burst  bool
}

func (h *fuzzHouse) next() byte {
	if len(h.in) == 0 {
		return 0
	}
	b := h.in[0]
	h.in = h.in[1:]
	return b
}

func newFuzzHouse(t *testing.T, in []byte) *fuzzHouse {
	h := &fuzzHouse{t: t, in: in,
		src: &testPlatform{
			states: []platform.State{on("light.a", "on"), on("switch.a", "off"), with(on("cover.a", "closed"), "class", text("garage")),
				on("lock.a", "locked"), on("sensor.b", "21.5"), on("switch.b", "on")},
			areas: []platform.Area{{ID: "a0", Name: "Kitchen", Parent: fuzzFloors[1]}, {ID: "a1", Name: "Hall", Parent: fuzzFloors[2]},
				{ID: "a2", Name: "Garden"}, {ID: fuzzFloors[1], Name: "Ground", Floor: true}, {ID: fuzzFloors[2], Name: "Long", Floor: true}},
		},
		things: []thing{
			{id: "light.a", identity: "r-light.a", room: "a0", category: "light"},
			{id: "lock.a", identity: "r-lock.a", group: "d0", category: "lock"},
			{id: "cover.a", identity: "r-cover.a", group: "d1", room: "a1", category: "gate"},
			{id: "switch.b", identity: "r-switch.b", category: "switch", off: true},
			{id: "sensor.b", identity: "r-sensor.b", group: "d2", category: "sensor"},
		},
		groups: map[string]string{"d0": "a1", "d1": "a2"},
		names:  map[string]string{"light.a": "A"},
	}
	h.publish()
	h.r = connected(t, h.src)
	h.c = h.r.c
	h.c.SetAliases(newTestAliases())
	h.c.SetMarks(holdingMarks{"lock.a": true})
	h.refresh()
	return h
}

// publish makes the model what the adapter's next read finds: the things that are not
// switched off, and a resource without an identity for every other state.
func (h *fuzzHouse) publish() {
	var out []platform.Resource
	known := map[string]bool{}
	for _, th := range h.things {
		known[th.id] = true
		if th.off {
			continue
		}
		r := platform.Resource{ID: th.id, Identity: th.identity, Name: h.names[th.id], Category: th.category}
		if room := cmp.Or(th.room, h.groups[th.group]); room != "" {
			r.Areas = []string{room}
		}
		out = append(out, r)
	}
	for _, s := range h.src.states {
		if !known[s.ID] {
			out = append(out, platform.Resource{ID: s.ID, Name: h.names[s.ID], Category: fuzzCategory(s.ID)})
		}
	}
	h.src.resources = out
}

// The messages of the adapter, after publish.
func (h *fuzzHouse) changed()                { h.publish(); h.r.dir.changed() }
func (h *fuzzHouse) lost()                   { h.publish(); h.r.dir.lost() }
func (h *fuzzHouse) state(st platform.State) { h.publish(); h.r.dir.state(st) }
func (h *fuzzHouse) gone(id string)          { h.publish(); h.r.dir.gone(id) }

// refresh fetches as the adapter does when asked to and expects it to succeed.
func (h *fuzzHouse) refresh() {
	h.t.Helper()
	if err := h.r.refresh(); err != nil {
		h.t.Fatalf("refresh: %v", err)
	}
	if !h.c.Ready() {
		h.t.Fatal("not ready after a refresh")
	}
	h.check()
}

// settle checks the catalog, then performs the fetch the adapter asked for, and checks that
// the catalog then offers exactly what a fresh sync offers.
func (h *fuzzHouse) settle() {
	h.t.Helper()
	h.check()
	h.refresh()
	diff, err := freshSyncDiff(h.t, h.r, h.src)
	if err != nil || diff != "" {
		h.t.Fatalf("after the fetch: diff %q, err %v", diff, err)
	}
}

// check: whenever the catalog is ready, it offers what a fresh full sync of the model
// offers, except devices whose resource the directory has not seen yet (the adapter asked
// for their fetch), and Lookup finds exactly the listed devices.
func (h *fuzzHouse) check() {
	h.t.Helper()
	if !h.c.Ready() {
		return
	}
	diff, err := unseenDiff(h.t, h.r, h.src)
	if err != nil {
		h.t.Fatal(err)
	}
	if diff != "" {
		h.t.Fatalf("ready catalog differs from a fresh sync:\n%s", diff)
	}
	listed := map[string]bool{}
	for _, d := range h.c.All() {
		listed[d.EntityID] = true
		if got, ok := h.c.Lookup(d.EntityID); !ok || !reflect.DeepEqual(got, d) {
			h.t.Fatalf("Lookup(%s) = %+v, %v; All lists %+v", d.EntityID, got, ok, d)
		}
	}
	for b := range len(fuzzDomains) * len(fuzzNames) {
		if id := fuzzID(byte(b)); !listed[id] {
			if d, ok := h.c.Lookup(id); ok {
				h.t.Fatalf("Lookup(%s) = %+v, but All does not list it", id, d)
			}
		}
	}
}

// directoryChange changes the directory and tells of it, and then the states and their
// events (nil if none follow). The adapter fetches before the states follow (early) or
// after.
func (h *fuzzHouse) directoryChange(early bool, change, states func()) {
	h.t.Helper()
	change()
	h.changed()
	if h.c.Ready() {
		h.t.Fatal("ready with a change of the directory pending")
	}
	if early {
		h.refresh()
	}
	if states != nil {
		states()
		h.check()
	}
	h.settle()
}

// pick is the index of a thing, -1 if there is none.
func (h *fuzzHouse) pick(b byte) int {
	if len(h.things) == 0 {
		return -1
	}
	return int(b) % len(h.things)
}

func (h *fuzzHouse) registered(id string) bool {
	return slices.ContainsFunc(h.things, func(th thing) bool { return th.id == id })
}

func (h *fuzzHouse) used(id string) bool {
	_, has := stateOf(h.src.states, id)
	return has || h.registered(id)
}

// setState also changes the name of the resource, which comes with the next fetch.
func (h *fuzzHouse) setState() {
	id, value, extra := fuzzID(h.next()), fuzzValues[int(h.next())%len(fuzzValues)], h.next()
	h.names[id] = fuzzName(extra)
	s := fuzzState(id, value, extra)
	h.src.states = withState(h.src.states, s)
	h.state(s)
}

func fuzzName(extra byte) string {
	if extra%7 != 1 {
		return ""
	}
	return fmt.Sprintf("Device %d", extra)
}

func (h *fuzzHouse) removeState() {
	id := fuzzID(h.next())
	h.src.states = withoutState(h.src.states, id)
	h.gone(id)
}

func (h *fuzzHouse) newThing() {
	id, where, how := fuzzID(h.next()), h.next(), h.next()
	if h.registered(id) {
		return
	}
	h.nextID++
	s := fuzzState(id, fuzzValues[int(how)%len(fuzzValues)], how)
	h.directoryChange(how&0x80 != 0, func() {
		h.things = append(h.things, thing{id: id, identity: fmt.Sprintf("r%d", h.nextID), category: fuzzCategory(id),
			room: fuzzAreas[int(where)%len(fuzzAreas)], group: fuzzGroups[int(where)/len(fuzzAreas)%len(fuzzGroups)]})
	}, func() {
		h.names[id] = fuzzName(how)
		h.src.states = withState(h.src.states, s)
		h.state(s)
	})
}

// renamedID is the ID thing i gets with the name of b; false if another resource has it.
func (h *fuzzHouse) renamedID(i int, b byte) (string, bool) {
	domain, _, _ := strings.Cut(h.things[i].id, ".")
	id := domain + "." + fuzzNames[int(b)%len(fuzzNames)]
	return id, !h.used(id)
}

// moveState gives the state of old and its name the ID id.
func (h *fuzzHouse) moveState(old, id string) (platform.State, bool) {
	s, ok := stateOf(h.src.states, old)
	if ok {
		s.ID = id
		h.src.states = withState(withoutState(h.src.states, old), s)
		h.names[id], h.names[old] = h.names[old], ""
	}
	return s, ok
}

func (h *fuzzHouse) rename() {
	i, name, how := h.pick(h.next()), h.next(), h.next()
	if i < 0 {
		return
	}
	old := h.things[i].id
	id, free := h.renamedID(i, name)
	if !free {
		return
	}
	h.directoryChange(how&0x80 != 0, func() { h.things[i].id = id }, func() {
		if s, ok := h.moveState(old, id); ok {
			h.gone(old)
			h.state(s)
		}
	})
}

func (h *fuzzHouse) moveThing() {
	i, to := h.pick(h.next()), h.next()
	if i < 0 {
		return
	}
	th := &h.things[i]
	h.directoryChange(false, func() {
		if to&0x80 != 0 {
			th.group = fuzzGroups[int(to)%len(fuzzGroups)]
		} else {
			th.room = fuzzAreas[int(to)%len(fuzzAreas)]
		}
		if to&0x40 != 0 && strings.HasPrefix(th.id, "cover.") {
			th.category = fuzzCovers[int(to)%len(fuzzCovers)]
		}
	}, nil)
}

func (h *fuzzHouse) moveGroup() {
	group, to := fuzzGroups[1+int(h.next())%(len(fuzzGroups)-1)], fuzzAreas[int(h.next())%len(fuzzAreas)]
	h.directoryChange(false, func() { h.groups[group] = to }, nil)
}

// disable switches a thing off or on again: it leaves the directory or comes back. Its
// state goes and comes with it, or (how&1 clear) not yet.
func (h *fuzzHouse) disable() {
	i, how := h.pick(h.next()), h.next()
	if i < 0 {
		return
	}
	id, off := h.things[i].id, !h.things[i].off
	h.directoryChange(how&2 != 0, func() { h.things[i].off = off }, func() {
		_, has := stateOf(h.src.states, id)
		switch {
		case how&1 == 0:
		case off && has:
			h.src.states = withoutState(h.src.states, id)
			h.gone(id)
		case !off && !has:
			h.src.states = withState(h.src.states, on(id, "on"))
			h.state(on(id, "on"))
		}
	})
}

// changeArea replaces the areas by a copy in which fn changed the area id.
func (h *fuzzHouse) changeArea(id string, fn func(*platform.Area)) {
	h.src.areas = slices.Clone(h.src.areas)
	for i := range h.src.areas {
		if h.src.areas[i].ID == id {
			fn(&h.src.areas[i])
		}
	}
}

// removeArea reports whether there was one; resources and rooms may still name it.
func (h *fuzzHouse) removeArea(id string) bool {
	before := len(h.src.areas)
	h.src.areas = slices.DeleteFunc(slices.Clone(h.src.areas), func(a platform.Area) bool { return a.ID == id })
	return len(h.src.areas) < before
}

func (h *fuzzHouse) floor() {
	kind, b := h.next(), h.next()
	room := fuzzAreas[1+int(b)%(len(fuzzAreas)-1)]
	floor := fuzzFloors[1+int(b)%(len(fuzzFloors)-1)]
	h.directoryChange(false, func() {
		switch kind % 5 {
		case 0: // a room moves to another floor or none
			h.changeArea(room, func(a *platform.Area) { a.Parent = fuzzFloors[int(b)/len(fuzzAreas)%len(fuzzFloors)] })
		case 1: // a floor is renamed, or created
			h.removeArea(floor)
			h.src.areas = append(h.src.areas, platform.Area{ID: floor, Name: fmt.Sprintf("Floor %d", b), Floor: true})
		case 2:
			h.removeArea(floor)
		case 3: // a room is renamed
			h.changeArea(room, func(a *platform.Area) { a.Name = fmt.Sprintf("Area %d", b) })
		default: // a room is created or removed
			if !h.removeArea(room) {
				h.src.areas = append(h.src.areas, platform.Area{ID: room, Name: room, Parent: floor})
			}
		}
	}, nil)
}

// reconnect changes the platform while the connection is lost, without messages, then
// reconnects as an adapter does, with a fetch.
func (h *fuzzHouse) reconnect() {
	h.r.dir.disconnected()
	for range h.next() % 4 {
		h.changeUnseen()
	}
	h.publish()
	h.r.dir.reconnected()
	if h.c.Ready() {
		h.t.Fatal("ready after a reconnect")
	}
	h.refresh()
}

func (h *fuzzHouse) changeUnseen() {
	switch b := h.next(); b % 4 {
	case 0:
		id := fuzzID(h.next())
		h.names[id] = ""
		h.src.states = withState(h.src.states, fuzzState(id, fuzzValues[int(h.next())%len(fuzzValues)], 0))
	case 1:
		h.src.states = withoutState(h.src.states, fuzzID(h.next()))
	case 2: // a rename that Renames.Observe finds by the identity
		i, name := h.pick(h.next()), h.next()
		if i < 0 {
			return
		}
		if id, free := h.renamedID(i, name); free {
			h.moveState(h.things[i].id, id)
			h.things[i].id = id
		}
	default:
		if i := h.pick(h.next()); i >= 0 {
			h.things[i].room = fuzzAreas[int(b)/4%len(fuzzAreas)]
		}
	}
}

// unreadable delivers a lost event: the catalog is not ready until the fetch it causes; or
// a status that says nothing new, which changes nothing; or a change of the directory that
// changed nothing.
func (h *fuzzHouse) unreadable() {
	kind := h.next() % 11
	h.next()
	switch kind {
	case 6, 7, 8:
		ready := h.c.Ready()
		h.r.dir.tell(func() {})
		if h.c.Ready() != ready {
			h.t.Fatal("a status that says nothing new changed the catalog")
		}
		h.check()
	case 9:
		h.directoryChange(false, func() {}, nil)
	default:
		h.loseEvent()
	}
}

func (h *fuzzHouse) loseEvent() {
	h.lost()
	if h.c.Ready() {
		h.t.Fatal("ready after a lost event")
	}
	h.refresh()
}

// duringRefresh changes states, and maybe the directory, while a refresh reads, and maybe
// loses the connection then: a state changes without its event. With flags 0xFF, once per
// input, it delivers events of more resources than the adapter keeps in that time instead.
func (h *fuzzHouse) duringRefresh() {
	b, flags := h.next(), h.next()
	count, invalidate := b%4, b&4 != 0
	burst := flags == 0xFF && !h.burst
	moved := !burst && flags&1 != 0
	err := h.r.refreshDuring(func() {
		for range count {
			if h.next()&1 == 0 {
				h.setState()
			} else {
				h.removeState()
			}
			h.check()
		}
		if moved {
			h.moveUnheard(h.pick(h.next()), fuzzAreas[int(flags>>1)%len(fuzzAreas)])
		}
		if invalidate { // the connection is lost: a change without its event
			h.r.dir.disconnected()
			id := fuzzID(h.next())
			h.names[id] = ""
			h.src.states = withState(h.src.states, fuzzState(id, fuzzValues[int(h.next())%len(fuzzValues)], 0))
			h.publish()
			h.r.dir.reconnected()
		}
		if burst {
			h.burst = true
			// Resources that come and go again: the platform has none of them afterwards.
			for i := range maxKept + 1 {
				h.r.dir.state(on(fmt.Sprintf("sensor.burst_%d", i), "1"))
			}
		}
	})
	switch {
	case err != nil:
		h.t.Fatalf("refresh: %v", err)
	case moved && h.c.Ready():
		h.t.Fatal("ready although the directory changed during the refresh")
	case invalidate && h.c.Ready():
		h.t.Fatal("ready although the connection was lost during the refresh")
	case invalidate && h.c.Readable():
		h.t.Fatal("readable although the connection was lost during the refresh")
	case h.c.Ready() && !h.c.Readable():
		h.t.Fatal("ready but not readable")
	case burst && h.c.Ready():
		h.t.Fatal("ready although more resources changed during the refresh than the adapter keeps")
	}
	h.check()
	if !h.c.Ready() || burst {
		h.refresh() // the fetch the adapter was asked for
	}
}

// moveUnheard puts thing i into room; the fetch that runs has not heard of it.
func (h *fuzzHouse) moveUnheard(i int, room string) {
	if i >= 0 {
		h.things[i].room = room
	}
	h.changed()
}

// step runs the next operation.
func (h *fuzzHouse) step() {
	switch h.next() % fuzzOps {
	case opSetState:
		h.setState()
		h.settle()
	case opRemoveState:
		h.removeState()
		h.settle()
	case opNewThing:
		h.newThing()
	case opRename:
		h.rename()
	case opMoveThing:
		h.moveThing()
	case opMoveGroup:
		h.moveGroup()
	case opDisable:
		h.disable()
	case opFloor:
		h.floor()
	case opReconnect:
		h.reconnect()
	case opUnreadable:
		h.unreadable()
	case opMismatch:
		h.next()
		h.next()
		h.next()
		h.loseEvent()
	default:
		h.duringRefresh()
	}
}

// FuzzEvents: whatever sequence of state changes, new and deleted resources, renames, area
// and floor changes, resources switched off and on, reconnects, lost events and events
// during a refresh an adapter tells of, the catalog never panics, and whenever it is ready
// it offers what a fresh full sync of the same platform offers; Lookup finds exactly the
// devices it lists. The model drives it as an adapter does: a fetch after every change,
// reconnect and lost event. The same operations on Home Assistant's own events run in
// internal/hass (FuzzEvents).
func FuzzEvents(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{opSetState, 0, 1, 1, opSetState, 7, 3, 3, opRemoveState, 1, opRemoveState, 9},
		{opNewThing, 13, 7, 0, opNewThing, 14, 2, 0x81, opSetState, 13, 0, 2},
		{opRename, 0, 1, 0, opRename, 1, 2, 0x80, opRename, 0, 0, 0},
		{opMoveThing, 0, 3, opMoveThing, 1, 0x82, opMoveGroup, 0, 4, opMoveGroup, 2, 1, opMoveThing, 2, 0x41},
		{opDisable, 0, 1, opDisable, 3, 3, opDisable, 0, 2},
		{opFloor, 0, 1, opFloor, 1, 2, opFloor, 2, 1, opFloor, 3, 0, opFloor, 4, 3},
		{opReconnect, 3, 0, 1, 2, 2, 1, 1, 3, 2, opReconnect, 1, 1, 0},
		{opUnreadable, 0, 0, opUnreadable, 2, 1, opUnreadable, 5, 0, opUnreadable, 8, 0, opUnreadable, 9, 0},
		{opMismatch, 0, 1, 1, opMismatch, 2, 2, 0},
		{opDuringRefresh, 3, 0, 0, 0, 1, 1, 1, 2, 1, 3, opDuringRefresh, 1, 3, 0, 1, 2, 0},
		{opDuringRefresh, 1, 0xFF, 0, 6, 0, 0},
		{opDuringRefresh, 6, 0, 0, 0, 1, 1, opDuringRefresh, 5, 1, 1, 1, 0, 0, 2, opUnreadable, 10, 3, opUnreadable, 5, 0},
		{opRename, 3, 1, 0, opDuringRefresh, 2, 1, 1, 3, 0, 0, 0, 0, 0, opReconnect, 2, 2, 1, 2, 0, 3, 0},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		h := newFuzzHouse(t, in)
		for n := 0; len(h.in) > 0 && n < maxFuzzOps; n++ {
			h.step()
		}
	})
}
