// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"fmt"
	"maps"
	"math/rand/v2"
	"slices"
	"testing"
)

// formersByHand is the walk as it is meant, without an index: each step looks at every
// unresolved rename.
func formersByHand(open map[edge]string, entityID string) []string {
	var out []string
	seen := map[string]bool{entityID: true}
	queue := []string{entityID}
	for len(queue) > 0 {
		var found []string
		for e := range open {
			if e.new == queue[0] && !seen[e.old] {
				found = append(found, e.old)
			}
		}
		slices.Sort(found)
		for _, id := range found {
			seen[id] = true
		}
		out, queue = append(out, found...), append(queue[1:], found...)
	}
	return out
}

// The former IDs, and their order, are those of the walk by hand on any graph: chains,
// merges, swaps, circles and IDs nothing leads to.
func TestFormersAreThoseOfTheWalkByHand(t *testing.T) {
	random := rand.New(rand.NewPCG(8, 2))
	for range 300 {
		nodes, r := 1+random.IntN(12), &Renames{open: map[edge]string{}}
		for range random.IntN(2 * nodes) {
			if e := (edge{fmt.Sprint("e.", random.IntN(nodes)), fmt.Sprint("e.", random.IntN(nodes))}); e.old != e.new {
				r.open[e] = ""
			}
		}
		want := map[string][]string{}
		for i := range nodes {
			id := fmt.Sprint("e.", i)
			formers := formersByHand(r.open, id)
			if got := r.Formers(id); !slices.Equal(got, formers) || (got == nil) != (formers == nil) {
				t.Fatalf("formers of %s in %v: %v, want %v", id, r.open, got, formers)
			}
			if len(formers) > 0 {
				want[id] = formers
			}
		}
		if got := r.Open(); !maps.EqualFunc(got, want, slices.Equal) {
			t.Fatalf("open of %v: %v, want %v", r.open, got, want)
		}
	}
}

// What a look at the renames costs grows with the renames, not with their square: one that
// is renamed without end must not stop the household. Counted in allocations, which do not
// depend on the machine; going through every rename for each of these would take minutes.
func TestTheCostOfRenamesGrowsWithTheirNumber(t *testing.T) {
	const renames = 100_000
	r := &Renames{open: map[edge]string{}}
	for i := range renames {
		r.open[edge{fmt.Sprint("old.", i), fmt.Sprint("new.", i)}] = ""
	}
	if n := testing.AllocsPerRun(1, func() {
		if got := r.Open(); len(got) != renames {
			t.Errorf("%d entities, want %d", len(got), renames)
		}
	}); n > 20*renames {
		t.Errorf("%.0f allocations for %d renames", n, renames)
	}
	if n := testing.AllocsPerRun(10, func() {
		if got := r.Formers("light.hall"); got != nil {
			t.Errorf("formers %v", got)
		}
	}); n > 0 {
		t.Errorf("%.0f allocations for an entity no rename leads to", n)
	}
}
