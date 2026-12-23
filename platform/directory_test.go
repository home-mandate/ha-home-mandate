// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

var started = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

// vocab is a vocabulary for tests: its categories, each with its actions.
type vocab map[string][]string

func (v vocab) Category(category string) bool { _, ok := v[category]; return ok }

func (v vocab) Action(category, action string) bool { return slices.Contains(v[category], action) }

// known is the vocabulary of these tests.
var known = vocab{
	"light":   {"read", "turn_on", "turn_off", "set"},
	"lock":    {"read", "lock", "unlock", "open"},
	"other":   {"read", "set"},
	"climate": {"read", "set_temperature", "set_hvac_mode"},
	"cover":   {"read", "open", "close", "set_position"},
	"gate":    {"read", "open", "close"},
	"media":   {"read", "turn_on", "set_volume"},
	"switch":  {"read", "turn_on", "turn_off"},
}

func lamp(id string) Resource {
	return Resource{ID: id, Identity: "reg-" + id, Name: "Lamp " + id, Category: "light", Areas: []string{"kitchen", "floor:ground"}}
}

func snapshot(resources ...Resource) Snapshot {
	return Snapshot{Rev: 7, Started: started, Areas: []Area{
		{ID: "floor:ground", Name: "Ground floor", Floor: true},
		{ID: "kitchen", Name: "Kitchen", Parent: "floor:ground"},
	}, Resources: resources}
}

func TestCheckKeepsAValidSnapshot(t *testing.T) {
	in := snapshot(lamp("light.b"), Resource{ID: "1/2/3", Identity: "knx:7f3k", Name: "Tür", Category: "lock"}, lamp("light.a"))
	got, rejected, err := Check(in, known)
	if err != nil || len(rejected) != 0 {
		t.Fatalf("Check = %v, %v", rejected, err)
	}
	ids := []string{}
	for _, r := range got.Resources {
		ids = append(ids, r.ID)
	}
	if want := []string{"1/2/3", "light.a", "light.b"}; !reflect.DeepEqual(ids, want) {
		t.Errorf("resources %v, want them sorted by ID: %v", ids, want)
	}
	if got.Resources[1].Areas[0] != "floor:ground" || got.Rev != 7 || !got.Started.Equal(started) {
		t.Errorf("snapshot = %+v, want areas sorted, rev and time kept", got)
	}
}

func TestCheckRejectsInvalidResourcesOneByOne(t *testing.T) {
	long := strings.Repeat("a", 256)
	for _, tc := range []struct {
		name string
		edit func(*Resource)
		code string
	}{
		{"empty ID", func(r *Resource) { r.ID = "" }, RejectID},
		{"ID with a space", func(r *Resource) { r.ID = "light.a b" }, RejectID},
		{"ID with a control character", func(r *Resource) { r.ID = "light.a\x7f" }, RejectID},
		{"ID not ASCII", func(r *Resource) { r.ID = "light.tür" }, RejectID},
		{"ID of 256 characters", func(r *Resource) { r.ID = long }, RejectID},
		{"identity with a space", func(r *Resource) { r.Identity = "a b" }, RejectIdentity},
		{"identity of 256 characters", func(r *Resource) { r.Identity = long }, RejectIdentity},
		{"unknown category", func(r *Resource) { r.Category = "toaster" }, RejectCategory},
		{"empty category", func(r *Resource) { r.Category = "" }, RejectCategory},
		{"unknown area", func(r *Resource) { r.Areas = []string{"attic"} }, RejectAreas},
		{"area twice", func(r *Resource) { r.Areas = []string{"kitchen", "kitchen"} }, RejectAreas},
		{"17 areas", func(r *Resource) { r.Areas = make([]string, 17) }, RejectAreas},
		{"name not UTF-8", func(r *Resource) { r.Name = "\xff" }, RejectName},
		{"name too long", func(r *Resource) { r.Name = strings.Repeat("ä", MaxNameBytes/2+1) }, RejectName},
	} {
		t.Run(tc.name, func(t *testing.T) {
			bad := lamp("light.bad")
			tc.edit(&bad)
			got, rejected, err := Check(snapshot(lamp("light.good"), bad), known)
			if err != nil {
				t.Fatal(err)
			}
			if want := []Rejection{{ID: echo(bad.ID), Code: tc.code}}; !reflect.DeepEqual(rejected, want) {
				t.Errorf("rejected %v, want %v", rejected, want)
			}
			if len(got.Resources) != 1 || got.Resources[0].ID != "light.good" {
				t.Errorf("resources %v, want only the valid one", got.Resources)
			}
		})
	}
}

func TestCheckAcceptsTheLimits(t *testing.T) {
	r := lamp(strings.Repeat("a", MaxIDLength))
	r.Identity = "~" + strings.Repeat("!", MaxIDLength-1)
	r.Name = strings.Repeat("ä", MaxNameBytes/2)
	r.Areas = nil
	in := snapshot(r)
	for i := range MaxResourceAreas {
		id := "a" + strings.Repeat("x", i)
		in.Areas = append(in.Areas, Area{ID: id, Name: id})
		r.Areas = append(r.Areas, id)
	}
	in.Areas = append(in.Areas, Area{ID: strings.Repeat("z", MaxAreaLength), Name: "Long"})
	in.Resources = []Resource{r}
	if _, rejected, err := Check(in, known); err != nil || len(rejected) != 0 {
		t.Fatalf("Check at the limits = %v, %v", rejected, err)
	}
}

func TestCheckRefusesTheWholeSnapshot(t *testing.T) {
	twin := lamp("light.a")
	twin.Identity = "reg-light.b"
	for _, tc := range []struct {
		name string
		in   Snapshot
		want error
	}{
		{"an ID twice", snapshot(lamp("light.a"), lamp("light.a")), ErrDuplicateID},
		{"an identity twice", snapshot(twin, lamp("light.b")), ErrDuplicateIdentity},
		{"an ID twice, one of them invalid", snapshot(lamp("light.a"), Resource{ID: "light.a"}), ErrDuplicateID},
		{"an empty identity twice, the other ID twice", snapshot(Resource{ID: "light.a", Category: "light"}, Resource{ID: "light.a", Category: "light"}), ErrDuplicateID},
		{"no time", func() Snapshot { s := snapshot(); s.Started = time.Time{}; return s }(), ErrNoTime},
		{"an area twice", func() Snapshot { s := snapshot(); s.Areas = append(s.Areas, Area{ID: "kitchen"}); return s }(), ErrAreas},
		{"an area with a space", func() Snapshot { s := snapshot(); s.Areas[1].ID = "the kitchen"; return s }(), ErrAreas},
		{"an area of 65 characters", func() Snapshot { s := snapshot(); s.Areas[1].ID = strings.Repeat("k", 65); return s }(), ErrAreas},
		{"an area name not UTF-8", func() Snapshot { s := snapshot(); s.Areas[1].Name = "\xff"; return s }(), ErrAreas},
		{"an unknown parent", func() Snapshot { s := snapshot(); s.Areas[1].Parent = "attic"; return s }(), ErrAreas},
		{"its own parent", func() Snapshot { s := snapshot(); s.Areas[1].Parent = "kitchen"; return s }(), ErrAreas},
		{"parents in a circle above it", func() Snapshot {
			s := snapshot()
			s.Areas[0].Parent = "kitchen"
			s.Areas = append([]Area{{ID: "pantry", Parent: "kitchen"}}, s.Areas...)
			return s
		}(), ErrAreas},
		{"parents in a circle", func() Snapshot {
			s := snapshot()
			s.Areas[0].Parent = "kitchen"
			return s
		}(), ErrAreas},
		{"too many resources", func() Snapshot { s := snapshot(); s.Resources = make([]Resource, MaxResources+1); return s }(), ErrTooLarge},
		{"too many areas", func() Snapshot { s := snapshot(); s.Areas = make([]Area, MaxAreas+1); return s }(), ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, _, err := Check(tc.in, known); !errors.Is(err, tc.want) {
				t.Fatalf("Check = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestCheckDoesNotChangeItsInput(t *testing.T) {
	in := snapshot(lamp("light.b"), lamp("light.a"))
	in.Resources[0].Areas = []string{"kitchen", "floor:ground"}
	if _, _, err := Check(in, known); err != nil {
		t.Fatal(err)
	}
	if in.Resources[0].ID != "light.b" || in.Resources[0].Areas[0] != "kitchen" {
		t.Errorf("input changed: %+v", in.Resources)
	}
}

func TestApply(t *testing.T) {
	base := snapshot(lamp("light.a"), lamp("light.b"))
	moved := lamp("light.b")
	moved.Areas = nil
	later := started.Add(time.Minute)
	got, err := Apply(base, Update{From: 7, To: 9, Started: later, Changed: []Resource{moved, lamp("light.c")}, Removed: []string{"light.a"}})
	if err != nil {
		t.Fatal(err)
	}
	want := Snapshot{Rev: 9, Started: later, Areas: base.Areas, Resources: []Resource{moved, lamp("light.c")}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("Apply =\n%+v\nwant\n%+v", got, want)
	}
	if len(base.Resources) != 2 || base.Resources[0].ID != "light.a" {
		t.Errorf("base changed: %+v", base.Resources)
	}
	areas := []Area{{ID: "hall", Name: "Hall"}}
	got, err = Apply(base, Update{From: 7, To: 8, Started: later, SetAreas: true, Areas: areas})
	if err != nil || !reflect.DeepEqual(got.Areas, areas) || len(got.Resources) != 2 {
		t.Errorf("Apply with new areas = %+v, %v", got, err)
	}
	got, err = Apply(base, Update{From: 7, To: 8, Started: later, SetAreas: true})
	if err != nil || len(got.Areas) != 0 {
		t.Errorf("Apply that removes every area = %+v, %v", got.Areas, err)
	}
}

func TestApplyRefuses(t *testing.T) {
	base := snapshot(lamp("light.a"))
	later := started.Add(time.Minute)
	for _, tc := range []struct {
		name string
		u    Update
		want error
	}{
		{"a gap", Update{From: 6, To: 8, Started: later}, ErrGap},
		{"a step back", Update{From: 7, To: 7, Started: later}, ErrGap},
		{"no time", Update{From: 7, To: 8}, ErrNoTime},
		{"areas it does not set", Update{From: 7, To: 8, Started: later, Areas: []Area{{ID: "hall"}}}, ErrUpdate},
		{"a resource changed twice", Update{From: 7, To: 8, Started: later, Changed: []Resource{lamp("light.b"), lamp("light.b")}}, ErrUpdate},
		{"changed and removed", Update{From: 7, To: 8, Started: later, Changed: []Resource{lamp("light.a")}, Removed: []string{"light.a"}}, ErrUpdate},
		{"an unknown resource removed", Update{From: 7, To: 8, Started: later, Removed: []string{"light.x"}}, ErrUpdate},
		{"removed twice", Update{From: 7, To: 8, Started: later, Removed: []string{"light.a", "light.a"}}, ErrUpdate},
		{"too many changes", Update{From: 7, To: 8, Started: later, Changed: make([]Resource, MaxResources+1)}, ErrTooLarge},
		{"too many removals", Update{From: 7, To: 8, Started: later, Removed: make([]string, MaxResources+1)}, ErrTooLarge},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if _, err := Apply(base, tc.u); !errors.Is(err, tc.want) {
				t.Fatalf("Apply = %v, want %v", err, tc.want)
			}
		})
	}
}

func TestRejectionsEchoAnIDFitToReport(t *testing.T) {
	long := strings.Repeat("ü", MaxIDLength) // 2 bytes each
	for _, tc := range []struct{ id, want string }{
		{"light.a b", "light.a b"},
		{"\xffx", "?x"},
		{strings.Repeat("a", MaxIDLength-1) + " ", strings.Repeat("a", MaxIDLength-1) + " "},
		{long, strings.Repeat("ü", MaxIDLength/2)},
	} {
		_, rejected, err := Check(snapshot(Resource{ID: tc.id, Identity: "r", Category: "light"}), known)
		if err != nil || len(rejected) != 1 || rejected[0].ID != tc.want {
			t.Errorf("Check(%q) = %+v, %v; want %q", tc.id, rejected, err, tc.want)
		}
	}
}

// A resource without an identity is its ID: kept, and several of them are no twins.
func TestCheckKeepsResourcesWithoutAnIdentity(t *testing.T) {
	out, rejected, err := Check(snapshot(Resource{ID: "light.a", Category: "light"}, Resource{ID: "light.b", Category: "light"}, lamp("light.c")),
		vocab{"light": nil})
	if err != nil || len(rejected) != 0 || len(out.Resources) != 3 || out.Resources[0].Identity != "" || out.Resources[1].Identity != "" {
		t.Errorf("Check = %+v, %v, %v", out.Resources, rejected, err)
	}
}
