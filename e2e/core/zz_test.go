// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"strings"
	"testing"
)

// This file runs last (go test runs the files in name order).

// docs/TESTING.md section 4: no token, code, nonce or password in the logs of any process of
// this run.
func TestZZLogsContainNoSecrets(t *testing.T) {
	logs := env.logs.String()
	if !strings.Contains(logs, "home-mandate started") {
		t.Fatalf("unexpected logs:\n%s", logs)
	}
	for _, secret := range env.secrets.list() {
		if strings.Contains(logs, secret) {
			t.Error("a secret of this run appears in the logs")
		}
	}
	for _, prefix := range []string{"hma_", "hmr_", "hmd_", "hmc_", approve, deny, "HM_CT_"} {
		if strings.Contains(logs, prefix) {
			t.Errorf("something that looks like a token, code or nonce (%s) appears in the logs", prefix)
		}
	}
}

// The house and the gateway keep the contract of the platform: nothing the house reported was
// refused, and no command was one it does not take. This is the last house; those before it
// were checked as they ended (restart).
func TestZZTheHouseKeepsTheContract(t *testing.T) {
	if err := theHouse(t).wrong(); err != nil {
		t.Error(err)
	}
}
