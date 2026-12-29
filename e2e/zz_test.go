// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"regexp"
	"strings"
	"testing"
)

// This file runs last (go test runs the files in name order).

// TESTING.md §4: no tokens or Home Assistant credentials in the logs of any run.
func TestZZLogsContainNoSecrets(t *testing.T) {
	logs := logsOf(env.hm)
	if !strings.Contains(logs, "home-mandate started") {
		t.Fatalf("unexpected gateway logs:\n%s", logs)
	}
	for _, secret := range env.secrets {
		if secret != "" && strings.Contains(logs, secret) {
			t.Error("a token appears in the gateway logs")
		}
	}
	// The push relay stand-in drops the phones' registration with their webhook IDs.
	if push := logsOf(env.push); env.push != "" {
		for _, secret := range env.secrets {
			if secret != "" && strings.Contains(push, secret) {
				t.Error("a secret appears in the push relay stand-in's logs")
			}
		}
	}
	// The UI's search text, CSRF tokens and pairing codes never appear either (TESTING.md §4).
	// The buttons and tags of certificate acknowledgements carry their nonce too (S5-F9).
	for _, prefix := range []string{"hma_", "hmr_", "hmd_", "hmc_", "HM_APPROVE_", "HM_DENY_", "HM_CT_", "Haus-T\u00fcr-Suche"} {
		if strings.Contains(logs, prefix) {
			t.Errorf("something that looks like a token, code or nonce (%s) appears in the gateway logs", prefix)
		}
	}
	// The tags of acknowledgements are hm_ct_ and the nonce; the bell's own IDs hm_ct_alarm
	// and hm_ct_unavailable carry none and may be logged.
	if ctTag.MatchString(logs) {
		t.Error("the tag of a certificate acknowledgement (hm_ct_ and its nonce) appears in the gateway logs")
	}
}

// ctTag is the tag of a certificate acknowledgement: hm_ct_ and a nonce of 32 hex digits.
var ctTag = regexp.MustCompile(`hm_ct_[0-9a-f]{32}`)
