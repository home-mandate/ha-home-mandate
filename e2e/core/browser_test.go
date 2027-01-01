// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"context"
	"crypto/sha256"
	"crypto/tls"
	"encoding/base64"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"syscall"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// playwrightOutput is where Playwright keeps traces, below web/. It clears its folder at the
// start, so this one is not that of the other runs.
const playwrightOutput = "test-results-core"

// The UI and the pairing page in a real browser (web/e2e-live/core.spec.ts, de and en), when
// asked for: E2E_PLAYWRIGHT=1, after make webui. Who was admitted and what the house was told
// to do is checked here.
func TestInTheBrowser(t *testing.T) {
	if os.Getenv("E2E_PLAYWRIGHT") == "" {
		if os.Getenv("CI") != "" {
			t.Fatal("E2E_PLAYWRIGHT is not set: on CI this test never skips")
		}
		t.Skip("set E2E_PLAYWRIGHT=1 (docs/TESTING.md section 3)")
	}
	approver := uiApprover(t)
	mandate := template(t, patient, first(ruleFor(house.KitchenLamp, "ask", "turn_on", "turn_off")), approvedBy(approver))
	newAgent(t, "Browser probe").ready(t)
	before := len(commandsTo(t, house.KitchenLamp))

	ctx, cancel := context.WithDeadline(t.Context(), browserDeadline(t))
	defer cancel()
	cmd := exec.CommandContext(ctx, "pnpm", "exec", "playwright", "test", "-c", "playwright.live.config.ts", "--output", playwrightOutput, "e2e-live/core.spec.ts")
	cmd.Dir = filepath.Join("..", "..", "web")
	cmd.Env = append(os.Environ(), "HM_LIVE_PUBLIC="+env.public, "HM_LIVE_USER="+house.Other, "HM_LIVE_PASSWORD="+env.password,
		"HM_LIVE_DEVICE="+house.KitchenLamp, "HM_LIVE_TEMPLATE="+mandate, "HM_LIVE_SPKI="+spkiHash(t),
		"NODE_EXTRA_CA_CERTS="+filepath.Join(env.certs, "ca.pem"))
	// pnpm starts Playwright, and that its workers and browsers: they end together, or the
	// output stays open and the test waits for it.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	cmd.Cancel = func() error { return syscall.Kill(-cmd.Process.Pid, syscall.SIGKILL) }
	cmd.WaitDelay = shortly
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("playwright: %v\n%s", err, out)
	}
	t.Logf("%s", out)

	log := auditLog(t)
	for _, name := range []string{"Browser agent de", "Browser agent en", "Page agent de", "Page agent en"} {
		if len(lines(log, field("event", "agent.registered"), field("display_name", name), field("id", approver))) != 1 {
			t.Errorf("no admission of %s by admin-other in the audit log", name)
		}
	}
	// One approved command in each language, and none during the stop.
	if now := commandsTo(t, house.KitchenLamp); len(now) != before+2 {
		t.Errorf("commands = %q, want two after the first %d", now, before)
	}
}

// browserDeadline is when the browser has to be done: early enough before the limit of the
// whole run (go test -timeout), which ends the test without tidying up.
func browserDeadline(t *testing.T) time.Time {
	t.Helper()
	const longest, rest = 5 * time.Minute, 30 * time.Second
	at := time.Now().Add(longest)
	if end, ok := t.Deadline(); ok && end.Add(-rest).Before(at) {
		return end.Add(-rest)
	}
	return at
}

// approvedBy replaces the approvers of a mandate: setApproval gives all of it one object.
func approvedBy(person string) func(map[string]any) {
	return func(d map[string]any) { d["approval"].(map[string]any)["approvers"] = []any{person} }
}

// uiApprover makes admin-other an approver who answers in the UI, unless they are one, and
// returns their ID.
func uiApprover(t *testing.T) string {
	t.Helper()
	household(t)
	id := env.ids[house.Other]
	ui := uiSignIn(t, house.Other)
	var list approvers
	ui.ok(http.MethodGet, "approvers", nil, &list)
	for _, a := range list.Approvers {
		if a.UserID == id {
			return id
		}
	}
	change := map[string]any{"devices": []any{}, "ui": true, "ui_critical": true, "base_version": list.Version}
	ui.ok(http.MethodPut, "approvers/"+id, change, nil)
	// The first change wins: one based on the list before it is refused.
	if p := ui.api(http.MethodPut, "approvers/"+id, change); p.status != http.StatusConflict {
		t.Errorf("a change based on the old list = %d %s", p.status, p.body)
	}
	return id
}

// spkiHash is the SHA-256 of the gateway's public key, for Chromium's
// --ignore-certificate-errors-spki-list: the browser accepts this key and no other.
func spkiHash(t *testing.T) string {
	t.Helper()
	conn, err := tls.Dial("tcp", "127.0.0.1:"+env.gate.port(), &tls.Config{RootCAs: env.roots, ServerName: "localhost", MinVersion: tls.VersionTLS13})
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	sum := sha256.Sum256(conn.ConnectionState().PeerCertificates[0].RawSubjectPublicKeyInfo)
	return base64.StdEncoding.EncodeToString(sum[:])
}
