// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// The entity IDs, areas, floors, devices and states the fuzz target draws from: few, so
// that operations meet the same entities again. A rename keeps the domain, as in Home
// Assistant.
var (
	fuzzDomains = []string{"light", "switch", "cover", "lock", "sensor", "climate"}
	fuzzNames   = []string{"a", "b", "c", "d"}
	fuzzAreas   = []string{"", "a0", "a1", "a2", "a3"}
	fuzzFloors  = []string{"", "f0", strings.Repeat("f", 70)} // the long one is shortened
	fuzzDevices = []string{"", "d0", "d1", "d2"}
	fuzzValues  = []string{"on", "off", "unavailable", "21.5", ""}
)

// The operations of FuzzEvents; the first byte of each picks one, the bytes after it are
// its parameters.
const (
	opSetState = iota
	opRemoveState
	opNewEntity
	opRename
	opMoveEntity
	opMoveDevice
	opDisable
	opFloor
	opReconnect
	opMalformed
	opMismatch
	opDuringRefresh
	fuzzOps
)

// maxFuzzOps bounds the operations of one input, so that every input runs quickly.
const maxFuzzOps = 100

// adapterKeeps is how many entities the adapter keeps the state events of during a
// fetch (hass.maxPending).
const adapterKeeps = 10000

func fuzzID(b byte) string {
	return fuzzDomains[int(b)%len(fuzzDomains)] + "." + fuzzNames[int(b)/len(fuzzDomains)%len(fuzzNames)]
}

// fuzzAttributes are attributes that make readings and caps of the state, or change the
// name or the category.
func fuzzAttributes(b byte) map[string]any {
	switch b % 7 {
	case 1:
		return map[string]any{"friendly_name": fmt.Sprintf("Device %d", b)}
	case 2:
		return map[string]any{"device_class": "garage"}
	case 3:
		return map[string]any{"brightness": float64(b)} // a number decodes as float64
	case 4:
		return map[string]any{"supported_features": float64(b % 16), "current_position": nil, "assumed_state": true}
	case 5:
		return map[string]any{"supported_color_modes": []any{"hs", "onoff"}, "hvac_modes": []any{}, "temperature": 21.5}
	case 6:
		return map[string]any{"unit_of_measurement": "W", "device_class": "window", "brightness": "high"}
	}
	return nil
}

// hookSource runs during once inside GetStates, after the states were read: what it does
// happens while the refresh fetches, and the snapshot misses it.
type hookSource struct {
	*fakeSource
	during func()
}

func (h *hookSource) GetStates(ctx context.Context) ([]hass.State, error) {
	states, err := h.fakeSource.GetStates(ctx)
	if fn := h.during; fn != nil {
		h.during = nil
		fn()
	}
	return states, err
}

// fuzzHouse is a model Home Assistant and the catalog that follows it by its events, as
// the running gateway does: after a registry event or a reconnect it refreshes.
type fuzzHouse struct {
	t       *testing.T
	in      []byte
	src     *fakeSource
	hooked  *hookSource
	r       *rig
	c       *Catalog
	nextReg int
	burst   bool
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
	src := &fakeSource{
		states: []hass.State{
			state("light.a", "on", map[string]any{"friendly_name": "A"}),
			state("switch.a", "off", nil),
			state("cover.a", "closed", map[string]any{"device_class": "garage"}),
			state("lock.a", "locked", nil),
			state("sensor.b", "21.5", map[string]any{"unit_of_measurement": "°C"}),
			state("switch.b", "on", nil),
		},
		entities: []hass.EntityEntry{
			{ID: "r-light.a", EntityID: "light.a", AreaID: "a0"},
			{ID: "r-lock.a", EntityID: "lock.a", DeviceID: "d0"},
			{ID: "r-cover.a", EntityID: "cover.a", DeviceID: "d1", AreaID: "a1"},
			{ID: "r-switch.b", EntityID: "switch.b", DisabledBy: "user"},
			{ID: "r-sensor.b", EntityID: "sensor.b", DeviceID: "d2"},
		},
		devices: []hass.Device{{ID: "d0", AreaID: "a1"}, {ID: "d1", AreaID: "a2"}, {ID: "d2"}},
		areas: []hass.Area{{AreaID: "a0", Name: "Kitchen", FloorID: fuzzFloors[1]}, {AreaID: "a1", Name: "Hall", FloorID: fuzzFloors[2]},
			{AreaID: "a2", Name: "Garden"}},
		floors: []hass.Floor{{FloorID: fuzzFloors[1], Name: "Ground"}, {FloorID: fuzzFloors[2], Name: "Long"}},
	}
	h := &fuzzHouse{t: t, in: in, src: src, hooked: &hookSource{fakeSource: src}}
	h.r = connected(t, h.hooked)
	h.c = h.r.c
	h.c.SetAliases(newTestAliases())
	h.c.SetMarks(holdingMarks{"lock.a": true})
	h.refresh()
	return h
}

// refresh refreshes as Run does and expects it to succeed.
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

// settle checks the catalog, then performs the fetch the adapter asked for, as Run
// does, and checks that the catalog then offers exactly what a fresh sync offers.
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
// offers, except devices whose entity the directory has not seen yet (the adapter asked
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

func (h *fuzzHouse) handle(events ...hass.Event) {
	h.r.handle(events...)
}

// registryChange changes the registries as Home Assistant does: the registry and its
// event first, then the states and their events. The gateway refreshes after the
// registry event, before the states follow (early) or after.
func (h *fuzzHouse) registryChange(early bool, registry func() []hass.Event, states func() []hass.Event) {
	h.t.Helper()
	h.handle(registry()...)
	if h.c.Ready() {
		h.t.Fatal("ready with a registry change pending")
	}
	if early {
		h.refresh()
	}
	if states != nil {
		// The model changed all states at once: the catalog matches it after the last event.
		h.handle(states()...)
		h.check()
	}
	h.settle()
}

func (h *fuzzHouse) entryIndex(b byte) int {
	if len(h.src.entities) == 0 {
		return -1
	}
	return int(b) % len(h.src.entities)
}

func (h *fuzzHouse) used(id string) bool {
	_, has := stateOf(h.src.states, id)
	return has || slices.ContainsFunc(h.src.entities, func(e hass.EntityEntry) bool { return e.EntityID == id })
}

func (h *fuzzHouse) setState() {
	s := state(fuzzID(h.next()), fuzzValues[int(h.next())%len(fuzzValues)], fuzzAttributes(h.next()))
	h.src.states = withState(h.src.states, s)
	h.handle(stateChanged(h.t, s))
}

func (h *fuzzHouse) removeState() {
	id := fuzzID(h.next())
	h.src.states = withoutState(h.src.states, id)
	h.handle(stateRemoved(h.t, id))
}

func (h *fuzzHouse) newEntity() {
	id, where, how := fuzzID(h.next()), h.next(), h.next()
	if slices.ContainsFunc(h.src.entities, func(e hass.EntityEntry) bool { return e.EntityID == id }) {
		return
	}
	h.nextReg++
	entry := hass.EntityEntry{ID: fmt.Sprintf("r%d", h.nextReg), EntityID: id,
		AreaID: fuzzAreas[int(where)%len(fuzzAreas)], DeviceID: fuzzDevices[int(where)/len(fuzzAreas)%len(fuzzDevices)]}
	s := state(id, fuzzValues[int(how)%len(fuzzValues)], fuzzAttributes(how))
	h.registryChange(how&0x80 != 0, func() []hass.Event {
		h.src.entities = append(slices.Clone(h.src.entities), entry)
		return []hass.Event{event(h.t, "entity_registry_updated", map[string]any{"action": "create", "entity_id": id})}
	}, func() []hass.Event {
		h.src.states = withState(h.src.states, s)
		return []hass.Event{stateChanged(h.t, s)}
	})
}

func (h *fuzzHouse) rename() {
	i, name, how := h.entryIndex(h.next()), h.next(), h.next()
	if i < 0 {
		return
	}
	old := h.src.entities[i].EntityID
	domain, _, _ := strings.Cut(old, ".")
	renamed := domain + "." + fuzzNames[int(name)%len(fuzzNames)]
	if h.used(renamed) {
		return
	}
	h.registryChange(how&0x80 != 0, func() []hass.Event {
		h.src.entities = withEntry(h.src.entities, old, func(e *hass.EntityEntry) { e.EntityID = renamed })
		return []hass.Event{event(h.t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": renamed,
			"old_entity_id": old, "changes": map[string]any{"entity_id": old}})}
	}, func() []hass.Event {
		s, ok := stateOf(h.src.states, old)
		if !ok {
			return nil
		}
		s.EntityID = renamed
		h.src.states = withState(withoutState(h.src.states, old), s)
		return []hass.Event{stateRemoved(h.t, old), stateChanged(h.t, s)}
	})
}

func (h *fuzzHouse) moveEntity() {
	i, to := h.entryIndex(h.next()), h.next()
	if i < 0 {
		return
	}
	id := h.src.entities[i].EntityID
	h.registryChange(false, func() []hass.Event {
		h.src.entities = withEntry(h.src.entities, id, func(e *hass.EntityEntry) {
			if to&0x80 != 0 {
				e.DeviceID = fuzzDevices[int(to)%len(fuzzDevices)]
			} else {
				e.AreaID = fuzzAreas[int(to)%len(fuzzAreas)]
			}
		})
		if to&0x40 != 0 {
			// The class of a cover lives in the registry entry as well (#276).
			h.src.classes = withClass(h.src.classes, id, fuzzClasses[int(to)%len(fuzzClasses)])
		}
		return []hass.Event{event(h.t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": id})}
	}, nil)
}

// fuzzClasses are registry classes: of a cover, of a gate, none, and one in another case.
var fuzzClasses = []string{"", "blind", "garage", "Blind"}

// withClass returns classes with the original class of id set to class, as a new map.
func withClass(classes map[string]hass.RegistryClass, id, class string) map[string]hass.RegistryClass {
	out := maps.Clone(classes)
	if out == nil {
		out = map[string]hass.RegistryClass{}
	}
	out[id] = hass.RegistryClass{EntityID: id, OriginalDeviceClass: class}
	return out
}

func (h *fuzzHouse) moveDevice() {
	device, to := fuzzDevices[1+int(h.next())%(len(fuzzDevices)-1)], fuzzAreas[int(h.next())%len(fuzzAreas)]
	h.registryChange(false, func() []hass.Event {
		h.src.devices = withDeviceArea(h.src.devices, device, to)
		return []hass.Event{event(h.t, "device_registry_updated", map[string]any{"action": "update", "device_id": device})}
	}, nil)
}

func (h *fuzzHouse) disable() {
	i, how := h.entryIndex(h.next()), h.next()
	if i < 0 {
		return
	}
	id := h.src.entities[i].EntityID
	disabling := h.src.entities[i].DisabledBy == ""
	h.registryChange(how&2 != 0, func() []hass.Event {
		h.src.entities = withEntry(h.src.entities, id, func(e *hass.EntityEntry) {
			e.DisabledBy = ""
			if disabling {
				e.DisabledBy = "user"
			}
		})
		return []hass.Event{event(h.t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": id})}
	}, func() []hass.Event {
		// Home Assistant removes the state of a disabled entity and adds it back once
		// enabled, after reloading the integration; with how&1 clear, not yet.
		_, has := stateOf(h.src.states, id)
		switch {
		case how&1 == 0:
			return nil
		case disabling && has:
			h.src.states = withoutState(h.src.states, id)
			return []hass.Event{stateRemoved(h.t, id)}
		case !disabling && !has:
			s := state(id, "on", nil)
			h.src.states = withState(h.src.states, s)
			return []hass.Event{stateChanged(h.t, s)}
		}
		return nil
	})
}

func (h *fuzzHouse) floor() {
	kind, b := h.next(), h.next()
	h.registryChange(false, func() []hass.Event {
		area := fuzzAreas[1+int(b)%(len(fuzzAreas)-1)]
		floor := fuzzFloors[1+int(b)%(len(fuzzFloors)-1)]
		switch kind % 5 {
		case 0: // an area moves to another floor or none
			h.src.areas = slices.Clone(h.src.areas)
			for i := range h.src.areas {
				if h.src.areas[i].AreaID == area {
					h.src.areas[i].FloorID = fuzzFloors[int(b)/len(fuzzAreas)%len(fuzzFloors)]
				}
			}
			return []hass.Event{event(h.t, "area_registry_updated", map[string]any{"action": "update", "area_id": area})}
		case 1: // a floor is renamed, or created
			h.src.floors = slices.DeleteFunc(slices.Clone(h.src.floors), func(f hass.Floor) bool { return f.FloorID == floor })
			h.src.floors = append(h.src.floors, hass.Floor{FloorID: floor, Name: fmt.Sprintf("Floor %d", b)})
		case 2: // a floor is removed; areas may still name it
			h.src.floors = slices.DeleteFunc(slices.Clone(h.src.floors), func(f hass.Floor) bool { return f.FloorID == floor })
		case 3: // an area is renamed
			h.src.areas = slices.Clone(h.src.areas)
			for i := range h.src.areas {
				if h.src.areas[i].AreaID == area {
					h.src.areas[i].Name = fmt.Sprintf("Area %d", b)
				}
			}
			return []hass.Event{event(h.t, "area_registry_updated", map[string]any{"action": "update", "area_id": area})}
		default: // an area is created or removed; entities may still name it
			had := slices.ContainsFunc(h.src.areas, func(a hass.Area) bool { return a.AreaID == area })
			h.src.areas = slices.DeleteFunc(slices.Clone(h.src.areas), func(a hass.Area) bool { return a.AreaID == area })
			if !had {
				h.src.areas = append(h.src.areas, hass.Area{AreaID: area, Name: area, FloorID: floor})
			}
			return []hass.Event{event(h.t, "area_registry_updated", map[string]any{"action": "update", "area_id": area})}
		}
		return []hass.Event{event(h.t, "floor_registry_updated", map[string]any{"action": "update", "floor_id": floor})}
	}, nil)
}

// reconnect changes Home Assistant while the connection is lost, without events, then
// reconnects as the gateway does: Disconnected, Reconnected, and a refresh on connect.
func (h *fuzzHouse) reconnect() {
	h.r.dir.Disconnected()
	for range h.next() % 4 {
		switch b := h.next(); b % 4 {
		case 0:
			h.src.states = withState(h.src.states, state(fuzzID(h.next()), fuzzValues[int(h.next())%len(fuzzValues)], nil))
		case 1:
			h.src.states = withoutState(h.src.states, fuzzID(h.next()))
		case 2: // a rename that Renames.Observe finds by the registry ID
			i, name := h.entryIndex(h.next()), h.next()
			if i < 0 {
				continue
			}
			entry := h.src.entities[i]
			domain, _, _ := strings.Cut(entry.EntityID, ".")
			renamed := domain + "." + fuzzNames[int(name)%len(fuzzNames)]
			if h.used(renamed) {
				continue
			}
			h.src.entities = withEntry(h.src.entities, entry.EntityID, func(e *hass.EntityEntry) { e.EntityID = renamed })
			if s, ok := stateOf(h.src.states, entry.EntityID); ok {
				s.EntityID = renamed
				h.src.states = withState(withoutState(h.src.states, entry.EntityID), s)
			}
		default:
			if i := h.entryIndex(h.next()); i >= 0 {
				h.src.entities = withEntry(h.src.entities, h.src.entities[i].EntityID, func(e *hass.EntityEntry) {
					e.AreaID = fuzzAreas[int(b)/4%len(fuzzAreas)]
				})
			}
		}
	}
	h.r.dir.Reconnected(context.Background())
	if h.c.Ready() {
		h.t.Fatal("ready after a reconnect")
	}
	h.refresh()
}

// malformed delivers an event of another type that must change nothing; a malformed
// state event, one without new_state included, makes the catalog not ready until the
// refresh it requests, and a registry event with any data still counts as a registry
// change.
func (h *fuzzHouse) malformed() {
	kind, id := h.next(), fuzzID(h.next())
	raw := func() json.RawMessage {
		n := min(int(h.next())%48, len(h.in))
		b := slices.Clone(h.in[:n])
		h.in = h.in[n:]
		return b
	}
	valid := fmt.Sprintf(`{"entity_id":%q,"new_state":{"entity_id":%q,"state":"x"}}`, id, id)
	var e hass.Event
	unknown := true // a malformed state event: the change is unknown
	switch kind % 11 {
	case 0:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(`{`)}
	case 1:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(`{"entity_id":7,"new_state":null}`)}
	case 2:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(fmt.Sprintf(`{"entity_id":%q,"new_state":"on"}`, id))}
	case 3:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(fmt.Sprintf(`{"entity_id":%q,"new_state":{"entity_id":%q,"state":5}}`, id, id))}
	case 4:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(`[]`)}
	case 5:
		e = hass.Event{EventType: hass.EventStateChanged, Data: json.RawMessage(`null`)}
	case 6:
		e, unknown = hass.Event{EventType: "call_service", Data: json.RawMessage(valid)}, false
	case 7:
		e, unknown = hass.Event{EventType: "", Data: json.RawMessage(valid)}, false
	case 8:
		e, unknown = hass.Event{EventType: "automation_triggered", Data: raw()}, false
	case 10:
		e = event(h.t, hass.EventStateChanged, map[string]any{"entity_id": id})
	default:
		typ := []string{"entity_registry_updated", "device_registry_updated", "area_registry_updated", "floor_registry_updated"}[int(h.next())%4]
		data := raw()
		h.registryChange(false, func() []hass.Event { return []hass.Event{{EventType: typ, Data: data}} }, nil)
		return
	}
	h.handle(e)
	if unknown {
		h.refreshAfterUnknownChange()
		return
	}
	h.check()
}

// refreshAfterUnknownChange follows a malformed state event: the catalog is not ready
// until Run performs the refresh the adapter requested.
func (h *fuzzHouse) refreshAfterUnknownChange() {
	if h.c.Ready() {
		h.t.Fatal("ready after a malformed state event")
	}
	h.refresh()
}

// mismatch delivers a state event whose entity_id is not that of its new_state: malformed.
func (h *fuzzHouse) mismatch() {
	id, other := fuzzID(h.next()), fuzzID(h.next())
	if id == other {
		other += "_2"
	}
	h.handle(event(h.t, hass.EventStateChanged, map[string]any{"entity_id": id,
		"new_state": state(other, fuzzValues[int(h.next())%len(fuzzValues)], nil)}))
	h.refreshAfterUnknownChange()
}

// duringRefresh changes states, and maybe a registry, while a refresh fetches, and maybe
// loses the connection then: a state changes without its event. With flags 0xFF, once per
// input, it delivers events of more entities than the adapter keeps in that time instead.
func (h *fuzzHouse) duringRefresh() {
	b, flags := h.next(), h.next()
	count, invalidate := b%4, b&4 != 0
	burst := flags == 0xFF && !h.burst
	registry := !burst && flags&1 != 0
	h.hooked.during = func() {
		for range count {
			if h.next()&1 == 0 {
				h.setState()
			} else {
				h.removeState()
			}
			h.check()
		}
		if registry {
			if i := h.entryIndex(h.next()); i >= 0 {
				id := h.src.entities[i].EntityID
				h.src.entities = withEntry(h.src.entities, id, func(e *hass.EntityEntry) { e.AreaID = fuzzAreas[int(flags>>1)%len(fuzzAreas)] })
				h.handle(event(h.t, "entity_registry_updated", map[string]any{"action": "update", "entity_id": id}))
			}
		}
		if invalidate { // the connection is lost: a change without its event
			h.r.dir.Disconnected()
			h.src.states = withState(h.src.states, state(fuzzID(h.next()), fuzzValues[int(h.next())%len(fuzzValues)], nil))
			h.r.dir.Reconnected(context.Background())
		}
		if burst {
			h.burst = true
			// Entities that come and go again: Home Assistant has none of them afterwards.
			for i := range adapterKeeps + 1 {
				h.handle(stateChanged(h.t, state(fmt.Sprintf("sensor.burst_%d", i), "1", nil)))
			}
		}
	}
	err := h.r.refresh()
	switch {
	case err != nil:
		h.t.Fatalf("refresh: %v", err)
	case registry && h.c.Ready():
		h.t.Fatal("ready although a registry changed during the refresh")
	case invalidate && h.c.Ready():
		h.t.Fatal("ready although the connection was lost during the refresh")
	case invalidate && h.c.Readable():
		h.t.Fatal("readable although the connection was lost during the refresh")
	case h.c.Ready() && !h.c.Readable():
		h.t.Fatal("ready but not readable")
	case burst && h.c.Ready():
		h.t.Fatal("ready although more entities changed during the refresh than the adapter keeps")
	}
	h.check()
	if !h.c.Ready() || burst {
		h.refresh() // Run retries, or performs the refresh the registry event or connect requested
	}
}

// FuzzEvents: whatever sequence of state changes, new and deleted entities, renames,
// area, device, floor and disable changes, reconnects, malformed events and events during
// a refresh Home Assistant sends, the catalog never panics, and whenever it is ready it
// offers what a fresh full sync of the same Home Assistant offers; Lookup finds exactly
// the devices it lists. The model drives it as the gateway does: a refresh after every
// registry event, reconnect and malformed state event.
func FuzzEvents(f *testing.F) {
	for _, seed := range [][]byte{
		{},
		{opSetState, 0, 1, 1, opSetState, 7, 3, 3, opRemoveState, 1, opRemoveState, 9},
		{opNewEntity, 13, 7, 0, opNewEntity, 14, 2, 0x81, opSetState, 13, 0, 2},
		{opRename, 0, 1, 0, opRename, 1, 2, 0x80, opRename, 0, 0, 0},
		{opMoveEntity, 0, 3, opMoveEntity, 1, 0x82, opMoveDevice, 0, 4, opMoveDevice, 2, 1},
		{opDisable, 0, 1, opDisable, 3, 3, opDisable, 0, 2},
		{opFloor, 0, 1, opFloor, 1, 2, opFloor, 2, 1, opFloor, 3, 0, opFloor, 4, 3},
		{opReconnect, 3, 0, 1, 2, 2, 1, 1, 3, 2, opReconnect, 1, 1, 0},
		{opMalformed, 0, 0, opMalformed, 2, 1, opMalformed, 5, 0, opMalformed, 8, 0, 3, '{', '"', 'x', opMalformed, 9, 0, 0, 20,
			'{', '"', 'a', 'c', 't', 'i', 'o', 'n', '"', ':', '"', 'u', 'p', 'd', 'a', 't', 'e', '"', '}', ' '},
		{opMismatch, 0, 1, 1, opMismatch, 2, 2, 0},
		{opDuringRefresh, 3, 0, 0, 0, 1, 1, 1, 2, 1, 3, opDuringRefresh, 1, 3, 0, 1, 2, 0},
		{opDuringRefresh, 1, 0xFF, 0, 6, 0, 0},
		{opDuringRefresh, 6, 0, 0, 0, 1, 1, opDuringRefresh, 5, 1, 1, 1, 0, 0, 2, opMalformed, 10, 3, opMalformed, 5, 0},
		{opRename, 3, 1, 0, opDuringRefresh, 2, 1, 1, 3, 0, 0, 0, 0, 0, opReconnect, 2, 2, 1, 2, 0, 3, 0},
	} {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, in []byte) {
		h := newFuzzHouse(t, in)
		for n := 0; len(h.in) > 0 && n < maxFuzzOps; n++ {
			switch h.next() % fuzzOps {
			case opSetState:
				h.setState()
				h.settle()
			case opRemoveState:
				h.removeState()
				h.settle()
			case opNewEntity:
				h.newEntity()
			case opRename:
				h.rename()
			case opMoveEntity:
				h.moveEntity()
			case opMoveDevice:
				h.moveDevice()
			case opDisable:
				h.disable()
			case opFloor:
				h.floor()
			case opReconnect:
				h.reconnect()
			case opMalformed:
				h.malformed()
			case opMismatch:
				h.mismatch()
			default:
				h.duringRefresh()
			}
		}
	})
}
