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
	"internal/config/config.go",     // hass.Plaintext of the Home Assistant connection; the secrets are platform.Secret since step 6a
	"internal/config/oauth_test.go", // the same: hass.Plaintext with hass.HTTPClient and hass.New
	"internal/mcp/approve_test.go",  // the MCP tests run the executor and directory of the adapter: not people (step 6)
	"internal/mcp/directkey_fail_test.go",
	"internal/mcp/directkey_test.go",
	"internal/mcp/gateway_test.go",
	"internal/mcp/golden_audit_test.go",
	"internal/mcp/golden_tools_test.go",
	"internal/mcp/intent_test.go",
	"internal/mcp/journal_test.go",
	"internal/mcp/lateanswer_test.go",
	"internal/mcp/lostanswer_test.go",
	"internal/mcp/pending_test.go",
	"internal/mcp/support_test.go",
	"internal/mcp/turnkey_test.go",
	// The gateway and its command line came here as they were (#238 step 7b); what knows the
	// adapter leaves the package again when the configuration is split.
	"server/adapter_test.go",
	"server/checkpoints_test.go",
	"server/cli.go",
	"server/cli_test.go",
	"server/command_test.go",
	"server/commandline_test.go",
	"server/ct_test.go",
	"server/gateway_test.go",
	"server/homeassistant.go",
	"server/notices_test.go",
	"server/serve_test.go",
	"server/wiring_test.go",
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
