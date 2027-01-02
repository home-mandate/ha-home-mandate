// SPDX-License-Identifier: AGPL-3.0-or-later

package boundary

import (
	"path/filepath"
	"testing"
)

// TestRepository applies the boundaries to this repository.
func TestRepository(t *testing.T) {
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
		CoreOnly:     []string{"e2e/core", "tools/fakegateway"},
		TestOnly:     []string{"platform/adaptertest", "platform/example"},
	})
	if err != nil {
		t.Fatal(err)
	}
	for _, v := range found {
		t.Error(v)
	}
}
