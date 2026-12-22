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
	"internal/api/api.go",
	"internal/api/approvers.go",
	"internal/api/approvers_test.go",
	"internal/api/auditmode.go",
	"internal/api/auth.go",
	"internal/api/direct.go",
	"internal/api/direct_test.go",
	"internal/api/harness_test.go",
	"internal/api/session_test.go",
	"internal/api/system.go",
	"internal/approval/answerchannel_test.go",
	"internal/approval/approval.go",
	"internal/approval/approval_test.go",
	"internal/approval/approvers.go",
	"internal/approval/channels_test.go",
	"internal/approval/fuzz_test.go",
	"internal/approval/journal.go",
	"internal/approval/journal_test.go",
	"internal/approval/reconnect.go",
	"internal/approval/resend.go",
	"internal/approval/resend_test.go",
	"internal/catalog/catalog.go",
	"internal/catalog/catalog_test.go",
	"internal/catalog/directory_audit_test.go",
	"internal/catalog/fuzz_test.go",
	"internal/catalog/renames.go",
	"internal/catalog/renames_test.go",
	"internal/catalog/replay_test.go",
	"internal/config/config.go",
	"internal/config/oauth_test.go",
	"internal/ctwatch/alarm.go",
	"internal/ctwatch/confirm.go",
	"internal/ctwatch/watcher.go",
	"internal/ctwatch/watcher_test.go",
	"internal/mcp/actions.go",
	"internal/mcp/approve.go",
	"internal/mcp/approve_test.go",
	"internal/mcp/dedup.go",
	"internal/mcp/dedup_test.go",
	"internal/mcp/directkey.go",
	"internal/mcp/directkey_fail_test.go",
	"internal/mcp/directkey_test.go",
	"internal/mcp/gateway.go",
	"internal/mcp/gateway_test.go",
	"internal/mcp/golden_audit_test.go",
	"internal/mcp/golden_tools_test.go",
	"internal/mcp/intent_test.go",
	"internal/mcp/journal_test.go",
	"internal/mcp/lateanswer_test.go",
	"internal/mcp/lostanswer_test.go",
	"internal/mcp/pending.go",
	"internal/mcp/pending_test.go",
	"internal/mcp/recheck.go",
	"internal/mcp/recheck_test.go",
	"internal/mcp/state.go",
	"internal/mcp/state_test.go",
	"internal/mcp/stop_test.go",
	"internal/mcp/support.go",
	"internal/mcp/support_test.go",
	"internal/mcp/turnkey_test.go",
	"internal/oauth/device.go",
	"internal/oauth/flows.go",
	"internal/oauth/server_test.go",
	"internal/oauth/sessions.go",
	"internal/oauth/signin.go",
	"internal/oauth/signin_test.go",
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
