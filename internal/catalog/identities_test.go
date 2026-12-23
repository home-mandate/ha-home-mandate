// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"bytes"
	"fmt"
	"log/slog"
	"maps"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func TestForgetAbsentKeepsTheSnapshotAndDropsTheRestToTheLimit(t *testing.T) {
	known := map[string]string{"a": "light.a", "b": "light.b", "c": "light.c", "d": "light.d"}
	resources := []platform.Resource{{ID: "light.d", Identity: "d"}, {ID: "light.b", Identity: "b"}}
	if n := forgetAbsent(known, resources, 3); n != 1 {
		t.Errorf("limit 3: dropped %d", n)
	}
	if want := map[string]string{"b": "light.b", "c": "light.c", "d": "light.d"}; !maps.Equal(known, want) {
		t.Errorf("limit 3: %v, want %v", known, want)
	}
	if n := forgetAbsent(known, resources, 1); n != 1 {
		t.Errorf("limit 1: dropped %d", n)
	}
	if want := map[string]string{"b": "light.b", "d": "light.d"}; !maps.Equal(known, want) {
		t.Errorf("limit 1: %v, want the snapshot kept: %v", known, want)
	}
	if n := forgetAbsent(known, nil, 2); n != 0 || len(known) != 2 {
		t.Errorf("at the limit: %v, want nothing dropped", known)
	}
}

// Observe tells how many identities it forgot, never which.
func TestObserveLogsForgottenIdentities(t *testing.T) {
	var buf bytes.Buffer
	r := &Renames{open: map[edge]string{}, registry: map[string]string{}}
	r.SetLogger(slog.New(slog.NewTextHandler(&buf, nil)))
	for i := range maxIdentities + 2 {
		r.registry[fmt.Sprintf("old-%06d", i)] = fmt.Sprintf("light.old_%d", i)
	}
	r.Observe([]platform.Resource{{ID: "light.a", Identity: "new-1"}, {ID: "light.b"}})
	if len(r.registry) != maxIdentities || r.registry["new-1"] != "light.a" {
		t.Errorf("%d identities kept", len(r.registry))
	}
	if !strings.Contains(buf.String(), "count=3") || strings.Contains(buf.String(), "old-") {
		t.Errorf("log %q", buf.String())
	}
	buf.Reset()
	r.Observe([]platform.Resource{{ID: "light.a", Identity: "new-1"}})
	if buf.Len() != 0 {
		t.Errorf("logged without forgetting: %q", buf.String())
	}
	if _, kept := r.registry[""]; kept {
		t.Error("an empty identity was kept")
	}
}
