// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"cmp"
	"encoding/json"
	"reflect"
	"slices"
	"testing"
)

// FuzzSnapshot: whatever an adapter sends as a snapshot, Check never panics, and what it
// keeps is valid, sorted, every ID and non-empty identity once, and unchanged by a second Check;
// every resource is either kept or rejected.
func FuzzSnapshot(f *testing.F) {
	for _, s := range []Snapshot{
		snapshot(lamp("light.a"), lamp("light.b")),
		snapshot(lamp("light.a"), Resource{ID: "1/2/3", Identity: "knx:1", Category: "lock", Areas: []string{"attic"}}),
		snapshot(lamp("light.a"), lamp("light.a")),
		{},
	} {
		seed, _ := json.Marshal(s)
		f.Add(seed)
	}
	f.Add([]byte(`{"rev":1,"started":"2026-12-22T10:00:00Z","areas":[{"id":"a","parent":"b"},{"id":"b","parent":"a"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var in Snapshot
		if json.Unmarshal(data, &in) != nil {
			return
		}
		out, rejected, err := Check(in, known)
		if err != nil {
			return
		}
		if len(out.Resources)+len(rejected) != len(in.Resources) {
			t.Fatalf("%d kept + %d rejected of %d", len(out.Resources), len(rejected), len(in.Resources))
		}
		if !slices.IsSortedFunc(out.Resources, func(a, b Resource) int { return cmp.Compare(a.ID, b.ID) }) {
			t.Fatal("resources not sorted")
		}
		identities := map[string]bool{}
		for i, r := range out.Resources {
			if i > 0 && out.Resources[i-1].ID == r.ID || r.Identity != "" && identities[r.Identity] {
				t.Fatalf("%q twice", r.ID)
			}
			if r.Identity != "" {
				identities[r.Identity] = true
			}
			if code := checkResource(r, areaSet(out.Areas), known); code != "" {
				t.Fatalf("kept %+v, invalid: %s", r, code)
			}
		}
		again, rejectedAgain, err := Check(out, known)
		if err != nil || len(rejectedAgain) != 0 || !reflect.DeepEqual(again, out) {
			t.Fatalf("second Check = %+v, %v, %v", again, rejectedAgain, err)
		}
	})
}

// FuzzApply: whatever update follows whatever snapshot, Apply never panics; an update it
// takes yields Rev To, holds every changed resource as sent, none it removed, every other
// one of base, and each ID once.
func FuzzApply(f *testing.F) {
	base, _ := json.Marshal(snapshot(lamp("light.a"), lamp("light.b")))
	for _, u := range []string{
		`{"from":7,"to":8,"started":"2026-12-22T10:01:00Z","changed":[{"id":"light.c","identity":"x","category":"light"}],"removed":["light.a"]}`,
		`{"from":7,"to":9,"started":"2026-12-22T10:01:00Z","set_areas":true,"areas":[]}`,
		`{"from":6,"to":8,"started":"2026-12-22T10:01:00Z"}`,
		`{"from":7,"to":8,"started":"2026-12-22T10:01:00Z","removed":["light.a","light.a"]}`,
	} {
		f.Add(base, []byte(u))
	}
	f.Fuzz(func(t *testing.T, baseData, updateData []byte) {
		var b Snapshot
		var u Update
		if json.Unmarshal(baseData, &b) != nil || json.Unmarshal(updateData, &u) != nil {
			return
		}
		out, err := Apply(b, u)
		if err != nil {
			return
		}
		if out.Rev != u.To || !out.Started.Equal(u.Started) {
			t.Fatalf("rev %d, started %v; want %d, %v", out.Rev, out.Started, u.To, u.Started)
		}
		got := map[string]Resource{}
		for _, r := range out.Resources {
			if _, twice := got[r.ID]; twice {
				t.Fatalf("%q twice", r.ID)
			}
			got[r.ID] = r
		}
		for _, id := range u.Removed {
			if _, ok := got[id]; ok {
				t.Fatalf("removed %q still there", id)
			}
		}
		changed := map[string]bool{}
		for _, r := range u.Changed {
			changed[r.ID] = true
			if !reflect.DeepEqual(got[r.ID], r) && !(len(r.Areas) == 0 && len(got[r.ID].Areas) == 0) {
				t.Fatalf("changed %q = %+v, sent %+v", r.ID, got[r.ID], r)
			}
		}
		for _, r := range b.Resources {
			if !changed[r.ID] && !slices.Contains(u.Removed, r.ID) {
				if _, ok := got[r.ID]; !ok {
					t.Fatalf("%q of base is gone", r.ID)
				}
			}
		}
	})
}
