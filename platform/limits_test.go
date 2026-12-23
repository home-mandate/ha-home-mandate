// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"fmt"
	"testing"
	"time"
)

// many returns n distinct valid resources without areas.
func many(n int) []Resource {
	out := make([]Resource, n)
	for i := range out {
		id := fmt.Sprintf("light.l%d", i)
		out[i] = Resource{ID: id, Identity: "r" + id, Category: "light"}
	}
	return out
}

func TestCheckAndApplyTakeTheMostTheyAllow(t *testing.T) {
	if testing.Short() {
		t.Skip("builds 50 000 resources")
	}
	full := snapshot(many(MaxResources)...)
	full.Areas = make([]Area, MaxAreas)
	for i := range full.Areas {
		full.Areas[i] = Area{ID: fmt.Sprintf("a%d", i)}
	}
	got, rejected, err := Check(full, known)
	if err != nil || len(rejected) != 0 || len(got.Resources) != MaxResources || len(got.Areas) != MaxAreas {
		t.Fatalf("Check of %d resources and %d areas = %d, %d, %v", MaxResources, MaxAreas, len(got.Resources), len(rejected), err)
	}
	later := started.Add(time.Minute)
	removed := make([]string, MaxResources)
	for i, r := range full.Resources {
		removed[i] = r.ID
	}
	if out, err := Apply(full, Update{From: 7, To: 8, Started: later, Removed: removed}); err != nil || len(out.Resources) != 0 {
		t.Fatalf("Apply removing %d = %d left, %v", MaxResources, len(out.Resources), err)
	}
	if out, err := Apply(snapshot(), Update{From: 7, To: 8, Started: later, Changed: many(MaxResources)}); err != nil || len(out.Resources) != MaxResources {
		t.Fatalf("Apply changing %d = %d, %v", MaxResources, len(out.Resources), err)
	}
}
