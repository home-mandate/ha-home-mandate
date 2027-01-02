// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"cmp"
	"errors"
	"fmt"
	"slices"
	"strings"
	"time"
	"unicode/utf8"
)

// Limits of the directory. IDs and areas follow SPEC-v0 section 3.4; the others bound what
// an adapter can make the core hold.
const (
	MaxIDLength      = 255    // resource ID and identity, printable ASCII without space
	MaxAreaLength    = 64     // area ID, printable ASCII without space
	MaxResourceAreas = 16     // areas of one resource
	MaxNameBytes     = 4096   // name of a resource or an area, UTF-8
	MaxResources     = 50_000 // resources of a snapshot, changes or removals of an update
	MaxAreas         = 4096   // areas of a snapshot
)

// MaxDirectoryAge is how old a directory may be, counted from its Started: on an older one
// the core neither decides nor reads, as events alone cannot tell that none was missed. An
// adapter therefore reads everything again in time, also if nothing changed, and sends it as
// a Snapshot, whose Rev may be that of the one before (an Update needs a higher one).
const MaxDirectoryAge = 30 * time.Minute

// Area is a room, a floor or another place the platform groups resources by. Parent is the
// area it lies in, e.g. the floor of a room; empty if none.
type Area struct {
	ID     string `json:"id"`
	Name   string `json:"name"`
	Floor  bool   `json:"floor"`
	Parent string `json:"parent"`
}

// Resource is what an adapter reports of one resource: who it is and where, not its state.
type Resource struct {
	// ID is the resource's identifier (SPEC-v0 section 3.4), stable as long as the platform
	// keeps it. Mandates name it, and a rule that does holds for whatever resource has the ID
	// now: an adapter never gives the ID of one device to another. If the platform can use an
	// address again, the ID is made from something that belongs to the device.
	ID string `json:"id"`
	// Identity changes exactly when the resource may be another device: an ID that
	// stays with a new identity is a new resource, an identity that comes back under
	// another ID is a renamed one. Opaque to the core. A new identity drops the state, and the
	// core carries out no request and no command for the old one. What changes right before the
	// call only the adapter can see (Target.Identity). It does not protect from rules, which
	// name IDs, categories and areas, never identities: they hold for the new resource.
	// Empty if the platform
	// cannot follow the resource across a change of its ID: then the ID is its identity, and
	// a new ID is a new resource.
	Identity string `json:"identity"`
	// Name is the platform's name for it, as shown to people; untrusted text.
	Name string `json:"name"`
	// Category is its category in the vocabulary (SPEC-v0 section 5).
	Category string `json:"category"`
	// Areas is its set of areas: its room and every area above it (SPEC-v0 section 3.4).
	// Check only makes sure each is known and named once: with an area missing here no rule
	// of a mandate for that area applies to the resource, also none that denies.
	Areas []string `json:"areas"`
}

// Snapshot is the whole directory: every resource and area the adapter knows, and the
// states of its resources. Only a snapshot tells the core that a resource it does not
// list is gone.
type Snapshot struct {
	// Rev numbers the adapter's knowledge: it grows with every change the adapter sees.
	// A snapshot with Rev n contains every change up to n.
	Rev uint64 `json:"rev"`
	// Started is when the adapter began to read what the snapshot holds (MaxDirectoryAge).
	Started   time.Time  `json:"started"`
	Areas     []Area     `json:"areas"`
	Resources []Resource `json:"resources"`
	// States are the states of the resources, each in full; a resource without one has
	// no state the adapter knows of.
	States []State `json:"states"`
}

// Update is what changed between the snapshot with Rev From and the one with Rev To:
// resources added or changed, in full, and resources removed. It only follows a Snapshot that
// was begun on the same connection and reaches Missed (Status). With SetAreas, Areas
// replaces every area; otherwise the areas stay. States come apart from it (StateUpdate);
// the state of a removed resource goes with it.
type Update struct {
	From     uint64     `json:"from"`
	To       uint64     `json:"to"`
	Started  time.Time  `json:"started"`
	Changed  []Resource `json:"changed"`
	Removed  []string   `json:"removed"`
	SetAreas bool       `json:"set_areas"`
	Areas    []Area     `json:"areas"`
}

// Status is the adapter's connection to its platform. Behind is the Rev of the newest
// change the adapter knows of but has not sent yet; the core decides nothing until a
// snapshot or update reaches it. Missed is the Rev of the newest change whose events may
// be lost (a lost connection, an event the adapter could not read, more events than it
// keeps). Such a loss is a change of its own with a new Rev, also if only states were lost:
// a Missed the core already has a snapshot for changes nothing. The core decides nothing on a snapshot older than it, whatever Behind says, and
// reads nothing from one either, also while it may read one that is only behind. It never
// goes back: a status with a lower Missed, or without one, takes nothing away. The Behind of
// a status while not connected, and of the first one after, counts as such a change as
// well, also from an adapter that leaves Missed out. Whatever the numbers
// say, the core waits for a snapshot or update whose Started is not before the connection:
// not before the first status with Connected after one without, or after none. Started in
// the future counts as the time the message came. The first one of a connection, and the first
// one that reaches a higher Missed, is a whole Snapshot: before it the core refuses every
// Update (Ack.NeedFull), as the states it keeps would be those of before the connection or
// the loss.
//
// NoAnswers says that this connection does not report what people answer on their devices,
// e.g. because the platform refused the events; the first status of a connection counts.
// Requests still open then do not ask again on it, as an answer would not arrive.
type Status struct {
	Connected bool   `json:"connected"`
	Behind    uint64 `json:"behind"`
	Missed    uint64 `json:"missed,omitempty"`
	NoAnswers bool   `json:"no_answers,omitempty"`
}

// Ack is the core's answer to a snapshot, an update or a state update. NeedFull asks for a
// whole snapshot, after a gap or one that was refused. Rejected lists the resources, the
// states and the parts of states left out.
type Ack struct {
	NeedFull bool        `json:"need_full"`
	Rejected []Rejection `json:"rejected"`
}

// Rejection is a resource the core left out of the directory, or a state or part of one it
// left out, and why (Reject…). There is at most one per ID and code of a state.
type Rejection struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

// Why a resource was left out.
const (
	RejectID       = "id"       // not an identifier of SPEC-v0 section 3.4
	RejectIdentity = "identity" // not empty, but too long or not printable ASCII
	RejectCategory = "category" // not in the vocabulary
	RejectAreas    = "areas"    // an area unknown or twice, or too many
	RejectName     = "name"     // not UTF-8 or too long
)

// Why a whole snapshot or update was refused.
var (
	ErrDuplicateID       = errors.New("platform: a resource ID twice")
	ErrDuplicateIdentity = errors.New("platform: an identity twice")
	ErrAreas             = errors.New("platform: invalid areas")
	ErrNoTime            = errors.New("platform: no start time")
	ErrTooLarge          = errors.New("platform: too large")
	ErrGap               = errors.New("platform: update does not follow the snapshot")
	ErrUpdate            = errors.New("platform: invalid update")
)

// Check returns the valid part of s, its resources and states sorted by ID, and what it
// left out. v must not be nil. A snapshot that names an ID, a non-empty identity or the
// state of a resource twice, has no start time, invalid areas or more than the limits is
// refused as a whole: which of two twins is right cannot be told, and this holds for twins
// that are invalid themselves. Resources without an identity are no twins of each other.
//
// A state is kept only for a resource Check keeps. Of a state, an invalid reading is left
// out and the rest stays; invalid caps become nil as a whole; a state with more than
// MaxReadings readings is left out. s is not changed, and the result shares no map or
// slice of a state with it.
func Check(s Snapshot, v Vocabulary) (Snapshot, []Rejection, error) {
	if len(s.Resources) > MaxResources || len(s.Areas) > MaxAreas {
		return Snapshot{}, nil, ErrTooLarge
	}
	if s.Started.IsZero() {
		return Snapshot{}, nil, ErrNoTime
	}
	areas, err := checkAreas(s.Areas)
	if err != nil {
		return Snapshot{}, nil, err
	}
	if err := uniqueResources(s.Resources); err != nil {
		return Snapshot{}, nil, err
	}
	if err := uniqueStates(s.States); err != nil {
		return Snapshot{}, nil, err
	}
	out := Snapshot{Rev: s.Rev, Started: s.Started, Areas: areas, Resources: make([]Resource, 0, len(s.Resources))}
	areaIDs := areaSet(areas)
	categories := make(map[string]string, len(s.Resources))
	var rejected []Rejection
	refused := make(map[string]bool)
	for _, r := range s.Resources {
		if code := checkResource(r, areaIDs, v); code != "" {
			rejected = append(rejected, Rejection{ID: echo(r.ID), Code: code})
			refused[r.ID] = true
			continue
		}
		r.Areas = slices.Sorted(slices.Values(r.Areas))
		out.Resources = append(out.Resources, r)
		categories[r.ID] = r.Category
	}
	slices.SortFunc(out.Resources, func(a, b Resource) int { return cmp.Compare(a.ID, b.ID) })
	// The state of a resource left out goes with it, without a second rejection.
	own := slices.DeleteFunc(slices.Clone(s.States), func(st State) bool { return refused[st.ID] })
	states, stateRejected := checkStates(own, func(id string) (string, bool) {
		c, ok := categories[id]
		return c, ok
	}, v)
	out.States = states
	rejected = append(rejected, stateRejected...)
	slices.SortFunc(rejected, compareRejections)
	return out, rejected, nil
}

// uniqueResources returns ErrDuplicateID or ErrDuplicateIdentity for an ID or a non-empty
// identity named twice.
func uniqueResources(resources []Resource) error {
	ids := make(map[string]bool, len(resources))
	identities := make(map[string]bool, len(resources))
	for _, r := range resources {
		if ids[r.ID] {
			return fmt.Errorf("%w: %q", ErrDuplicateID, r.ID)
		}
		if r.Identity != "" && identities[r.Identity] {
			return fmt.Errorf("%w: %q", ErrDuplicateIdentity, r.Identity)
		}
		ids[r.ID], identities[r.Identity] = true, true
	}
	return nil
}

// areaSet returns the IDs of areas, so a resource's areas are looked up in constant time.
func areaSet(areas []Area) map[string]bool {
	set := make(map[string]bool, len(areas))
	for _, a := range areas {
		set[a.ID] = true
	}
	return set
}

// checkResource returns why r is left out, or "".
func checkResource(r Resource, areas map[string]bool, v Vocabulary) string {
	switch {
	case !identifier(r.ID, MaxIDLength):
		return RejectID
	case r.Identity != "" && !identifier(r.Identity, MaxIDLength):
		return RejectIdentity
	case r.Category == "" || !v.Category(r.Category):
		return RejectCategory
	case !name(r.Name):
		return RejectName
	case len(r.Areas) > MaxResourceAreas:
		return RejectAreas
	}
	seen := make(map[string]bool, len(r.Areas))
	for _, a := range r.Areas {
		if seen[a] || !areas[a] {
			return RejectAreas
		}
		seen[a] = true
	}
	return ""
}

// checkAreas returns the areas sorted by ID, or ErrAreas if one is invalid, named twice,
// or has a parent that is unknown or lies in itself.
func checkAreas(in []Area) ([]Area, error) {
	parent := make(map[string]string, len(in))
	for _, a := range in {
		if _, twice := parent[a.ID]; twice || !identifier(a.ID, MaxAreaLength) || !name(a.Name) {
			return nil, fmt.Errorf("%w: %q", ErrAreas, a.ID)
		}
		parent[a.ID] = a.Parent
	}
	for _, a := range in {
		// Following the parents from a must end within len(in) steps.
		p := a.Parent
		for steps := 0; p != ""; steps++ {
			if _, ok := parent[p]; !ok || p == a.ID || steps == len(in) {
				return nil, fmt.Errorf("%w: parent of %q", ErrAreas, a.ID)
			}
			p = parent[p]
		}
	}
	out := slices.Clone(in)
	slices.SortFunc(out, func(a, b Area) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// Apply returns the snapshot that u makes of base: Rev u.To, the time u.Started, the
// changed resources in full, the removed ones gone with their states, and the areas of u
// if it sets them. A changed resource keeps its state unless it comes with another
// identity or category: then it may be another device, and it has no state until the
// adapter sends one. A state of a resource the result does not have is dropped. Apply refuses an update that does not follow base (ErrGap), names a resource twice
// or one base does not have, or brings areas without setting them (ErrUpdate).
//
// base is the last snapshot as the adapter sent it, not what Check kept, with the states
// of the state updates since: the adapter may remove or repair a resource that Check left
// out. The result still needs Check, which also refuses it if it grew beyond the limits;
// base is not changed, and the result shares no slice or map with it.
func Apply(base Snapshot, u Update) (Snapshot, error) {
	if u.From != base.Rev || u.To <= u.From {
		return Snapshot{}, fmt.Errorf("%w: %d => %d after %d", ErrGap, u.From, u.To, base.Rev)
	}
	if u.Started.IsZero() {
		return Snapshot{}, ErrNoTime
	}
	if len(u.Changed) > MaxResources || len(u.Removed) > MaxResources {
		return Snapshot{}, ErrTooLarge
	}
	if !u.SetAreas && len(u.Areas) > 0 {
		return Snapshot{}, fmt.Errorf("%w: areas without SetAreas", ErrUpdate)
	}
	byID := make(map[string]Resource, len(base.Resources))
	for _, r := range base.Resources {
		byID[r.ID] = r
	}
	touched := make(map[string]bool, len(u.Changed)+len(u.Removed))
	// stale are the resources whose state in base is not theirs: removed, new, or back
	// with another identity or category.
	stale := make(map[string]bool, len(u.Removed))
	for _, id := range u.Removed {
		if _, ok := byID[id]; !ok || touched[id] {
			return Snapshot{}, fmt.Errorf("%w: removes %q", ErrUpdate, id)
		}
		touched[id], stale[id] = true, true
		delete(byID, id)
	}
	for _, r := range u.Changed {
		if touched[r.ID] {
			return Snapshot{}, fmt.Errorf("%w: names %q twice", ErrUpdate, r.ID)
		}
		if old, ok := byID[r.ID]; !ok || old.Identity != r.Identity || old.Category != r.Category {
			stale[r.ID] = true
		}
		touched[r.ID] = true
		byID[r.ID] = r
	}
	out := Snapshot{Rev: u.To, Started: u.Started, Areas: base.Areas, Resources: make([]Resource, 0, len(byID)),
		States: carryStates(base.States, byID, stale)}
	if u.SetAreas {
		out.Areas = u.Areas
	}
	out.Areas = slices.Clone(out.Areas)
	for _, r := range byID {
		r.Areas = slices.Clone(r.Areas)
		out.Resources = append(out.Resources, r)
	}
	slices.SortFunc(out.Resources, func(a, b Resource) int { return cmp.Compare(a.ID, b.ID) })
	return out, nil
}

// carryStates returns copies of the states of resources that stay and are not stale, in
// their order; nil if none. A state of a resource base does not have is not carried: it
// must not become the state of a resource that comes later under its ID.
func carryStates(states []State, resources map[string]Resource, stale map[string]bool) []State {
	var out []State
	for _, st := range states {
		if _, ok := resources[st.ID]; ok && !stale[st.ID] {
			out = append(out, cloneState(st))
		}
	}
	return out
}

// echo returns id fit to be reported back: valid UTF-8 and at most MaxIDLength bytes, so
// an adapter's garbage does not grow the answer or the log.
func echo(id string) string {
	id = strings.ToValidUTF8(id, "?")
	if len(id) <= MaxIDLength {
		return id
	}
	cut := MaxIDLength
	for !utf8.RuneStart(id[cut]) {
		cut--
	}
	return id[:cut]
}

// identifier reports whether s is 1 to limit printable ASCII characters without space.
func identifier(s string, limit int) bool {
	if s == "" || len(s) > limit {
		return false
	}
	for i := range len(s) {
		if s[i] < 0x21 || s[i] > 0x7e {
			return false
		}
	}
	return true
}

// name reports whether s is UTF-8 of at most MaxNameBytes.
func name(s string) bool {
	return len(s) <= MaxNameBytes && utf8.ValidString(s)
}
