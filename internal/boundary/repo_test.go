// SPDX-License-Identifier: AGPL-3.0-or-later

package boundary

import (
	"path/filepath"
	"slices"
	"testing"
)

// stillImportTheAdapter are the files of the core that import internal/hass today. Each
// step of moving the core away from Home Assistant removes entries; the list is empty when
// the core no longer needs the adapter (docs/ARCHITECTURE.md, "Boundaries"). Adding a file
// is not the way to fix R1: use the platform package.
var stillImportTheAdapter = []string{
	"internal/api/harness_test.go",     // the API's tests run on the real adapter (hass.Identity, Phones, Ingress) over a fake Home Assistant
	"internal/catalog/catalog_test.go", // directory tests on hass.Directory: not people (step 6)
	"internal/catalog/fuzz_test.go",
	"internal/catalog/replay_test.go",
	"server/command_test.go",       // the core's commands run on the adapter's executor (FuzzVocabularyParams)
	"server/homeassistant_test.go", // the gateway's tests run on the real adapter over a fake Home Assistant
}

// TestRepository applies the boundaries to this repository.
func TestRepository(t *testing.T) {
	if !slices.IsSorted(stillImportTheAdapter) || len(slices.Compact(slices.Clone(stillImportTheAdapter))) != len(stillImportTheAdapter) {
		t.Fatal("stillImportTheAdapter: keep it sorted, every file once")
	}
	root := filepath.Join("..", "..")
	module, err := ModulePath(root)
	if err != nil {
		t.Fatal(err)
	}
	found, err := Check(root, Rules{
		Module:       module,
		Adapter:      "internal/hass",
		AdapterUsers: []string{"cmd", "e2e", "tools"},
		Gateway:      "server",
		Wiring:       []string{"cmd/home-mandate", "internal/hassconfig"},
		Leaf:         "platform",
		Allowed:      stillImportTheAdapter,
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range found {
		t.Error(v)
	}
}
