// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"maps"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func TestForgetAbsentKeepsTheSnapshotAndDropsTheRestToTheLimit(t *testing.T) {
	known := map[string]string{"a": "light.a", "b": "light.b", "c": "light.c", "d": "light.d"}
	resources := []platform.Resource{{ID: "light.d", Identity: "d"}, {ID: "light.b", Identity: "b"}}
	forgetAbsent(known, resources, 3)
	if want := map[string]string{"b": "light.b", "c": "light.c", "d": "light.d"}; !maps.Equal(known, want) {
		t.Errorf("limit 3: %v, want %v", known, want)
	}
	forgetAbsent(known, resources, 1)
	if want := map[string]string{"b": "light.b", "d": "light.d"}; !maps.Equal(known, want) {
		t.Errorf("limit 1: %v, want the snapshot kept: %v", known, want)
	}
	forgetAbsent(known, nil, 2)
	if len(known) != 2 {
		t.Errorf("at the limit: %v, want nothing dropped", known)
	}
}
