// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"cmp"
	"context"
	"errors"
	"fmt"
	"slices"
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
	// keeps it; mandates name it.
	ID string `json:"id"`
	// Identity changes exactly when the resource may be another device: an ID that
	// stays with a new identity is a new resource, an identity that comes back under
	// another ID is a renamed one. Opaque to the core.
	Identity string `json:"identity"`
	// Name is the platform's name for it, as shown to people; untrusted text.
	Name string `json:"name"`
	// Category is its category in the vocabulary (SPEC-v0 section 5).
	Category string `json:"category"`
	// Areas is its set of areas: its room and every area above it (SPEC-v0 section 3.4).
	Areas []string `json:"areas"`
}

// Snapshot is the whole directory: every resource and area the adapter knows. Only a
// snapshot tells the core that a resource it does not list is gone.
type Snapshot struct {
	// Rev numbers the adapter's knowledge: it grows with every change the adapter sees.
	// A snapshot with Rev n contains every change up to n.
	Rev uint64 `json:"rev"`
	// Started is when the adapter began to read what the snapshot holds.
	Started   time.Time  `json:"started"`
	Areas     []Area     `json:"areas"`
	Resources []Resource `json:"resources"`
}

// Update is what changed between the snapshot with Rev From and the one with Rev To:
// resources added or changed, in full, and resources removed. With SetAreas, Areas
// replaces every area; otherwise the areas stay.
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
// snapshot or update reaches it.
type Status struct {
	Connected bool   `json:"connected"`
	Behind    uint64 `json:"behind"`
}

// Ack is the core's answer to a snapshot or an update. NeedFull asks for a whole snapshot,
// after a gap or one that was refused. Rejected lists the resources left out.
type Ack struct {
	NeedFull bool        `json:"need_full"`
	Rejected []Rejection `json:"rejected"`
}

// Rejection is a resource the core left out of the directory, and why (Reject…).
type Rejection struct {
	ID   string `json:"id"`
	Code string `json:"code"`
}

// Why a resource was left out.
const (
	RejectID       = "id"       // not an identifier of SPEC-v0 section 3.4
	RejectIdentity = "identity" // empty, too long or not printable ASCII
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

// Host is the core as an adapter sees it. Its methods may be called from any goroutine,
// one at a time.
type Host interface {
	Status(Status)
	Directory(Snapshot) Ack
	Changed(Update) Ack
}

// Adapter connects a platform to the core: Run reports to h until ctx ends.
type Adapter interface {
	Run(ctx context.Context, h Host) error
}

// Check returns the valid part of s, sorted by ID, and the resources it left out. known
// reports whether a category is in the vocabulary. A snapshot that names an ID or an
// identity twice, has no start time, invalid areas or more than the limits is refused as a
// whole: which of two twins is right cannot be told. s is not changed.
func Check(s Snapshot, known func(category string) bool) (Snapshot, []Rejection, error) {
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
	ids := make(map[string]bool, len(s.Resources))
	identities := make(map[string]bool, len(s.Resources))
	for _, r := range s.Resources {
		if ids[r.ID] {
			return Snapshot{}, nil, fmt.Errorf("%w: %q", ErrDuplicateID, r.ID)
		}
		if identities[r.Identity] {
			return Snapshot{}, nil, fmt.Errorf("%w: %q", ErrDuplicateIdentity, r.Identity)
		}
		ids[r.ID], identities[r.Identity] = true, true
	}
	out := Snapshot{Rev: s.Rev, Started: s.Started, Areas: areas, Resources: make([]Resource, 0, len(s.Resources))}
	var rejected []Rejection
	for _, r := range s.Resources {
		if code := checkResource(r, out.Areas, known); code != "" {
			rejected = append(rejected, Rejection{ID: r.ID, Code: code})
			continue
		}
		r.Areas = slices.Sorted(slices.Values(r.Areas))
		out.Resources = append(out.Resources, r)
	}
	slices.SortFunc(out.Resources, func(a, b Resource) int { return cmp.Compare(a.ID, b.ID) })
	slices.SortFunc(rejected, func(a, b Rejection) int { return cmp.Compare(a.ID, b.ID) })
	return out, rejected, nil
}

// checkResource returns why r is left out, or "".
func checkResource(r Resource, areas []Area, known func(string) bool) string {
	switch {
	case !identifier(r.ID, MaxIDLength):
		return RejectID
	case !identifier(r.Identity, MaxIDLength):
		return RejectIdentity
	case r.Category == "" || !known(r.Category):
		return RejectCategory
	case !name(r.Name):
		return RejectName
	case len(r.Areas) > MaxResourceAreas:
		return RejectAreas
	}
	seen := make(map[string]bool, len(r.Areas))
	for _, a := range r.Areas {
		if seen[a] || !slices.ContainsFunc(areas, func(x Area) bool { return x.ID == a }) {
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
// changed resources in full, the removed ones gone, and the areas of u if it sets them. It
// refuses an update that does not follow base (ErrGap) or names a resource twice or one
// base does not have (ErrUpdate). The result still needs Check; base is not changed.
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
	byID := make(map[string]Resource, len(base.Resources))
	for _, r := range base.Resources {
		byID[r.ID] = r
	}
	touched := make(map[string]bool, len(u.Changed)+len(u.Removed))
	for _, id := range u.Removed {
		if _, ok := byID[id]; !ok || touched[id] {
			return Snapshot{}, fmt.Errorf("%w: removes %q", ErrUpdate, id)
		}
		touched[id] = true
		delete(byID, id)
	}
	for _, r := range u.Changed {
		if touched[r.ID] {
			return Snapshot{}, fmt.Errorf("%w: names %q twice", ErrUpdate, r.ID)
		}
		touched[r.ID] = true
		byID[r.ID] = r
	}
	out := Snapshot{Rev: u.To, Started: u.Started, Areas: base.Areas, Resources: make([]Resource, 0, len(byID))}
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

// identifier reports whether s is 1 to max printable ASCII characters without space.
func identifier(s string, max int) bool {
	if s == "" || len(s) > max {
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
