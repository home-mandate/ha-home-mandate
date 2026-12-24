// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"encoding/json"
	"net/http"
	"os"
	"strings"
	"testing"
	"time"
)

// updateCritical are the devices the household marks critical before the update.
var updateCritical = []string{"lock.kitchen_door", "light.ceiling_lights"}

// updateKeyLight is switched directly with an idempotency key before the update, and the
// same call with the same key is repeated after it; updateKey is the key.
const (
	updateKeyLight = "light.entrance_color_white_lights"
	updateKey      = "update-key-0001"
)

// An update with existing data (RELEASING.md "How a version is tested", make e2e-update):
// the gateway of E2E_IMAGE, the previous version, pairs an agent, stores its mandate and logs
// a read, and holds state that matters: an explicit approver list, devices marked critical
// and an approval request still open when it stops. Then the gateway of E2E_UPDATE_IMAGE
// starts on the same data directory. Agents, mandates, the agent's token and the audit log
// stay, the log stays valid, every stored mandate still parses, and the agent reads again;
// the approvers and critical marks stay as they were, and the open request ends as
// interrupted without anything being executed (SPEC-v0 section 11.1 item 9). A direct
// action executed with an idempotency key before the update is not executed again by the
// same call with the same key after it (checkKeyAcrossUpdate). Without
// E2E_UPDATE_IMAGE the test is skipped: it replaces the gateway, so it runs on its own.
func TestUpdateKeepsAgentsMandatesAndLog(t *testing.T) {
	next := os.Getenv("E2E_UPDATE_IMAGE")
	if next == "" {
		t.Skip("E2E_UPDATE_IMAGE not set (make e2e-update FROM=<image> TO=<image>)")
	}
	token := newAgent(t, "Update", readAnything)
	s := session(t, token)
	ready(t, s)
	if _, errText := call(t, s, "get_state", map[string]any{"entity_id": "light.kitchen_lights"}); errText != "" {
		t.Fatalf("get_state before the update: %s", errText)
	}
	notes := watchNotifications(t)
	approvers := setUpApprovers(t)
	ui := uiLogin(t, adminApprover)
	for _, id := range updateCritical {
		ui.ok(http.MethodPut, "api/devices/critical", map[string]any{"entity_id": id, "critical": true}, nil)
	}
	checkCritical(t, "before the update")
	openToken := newAgent(t, "Update open", openAskRule)
	open := session(t, openToken)
	ready(t, open)
	lightBefore := haState(t, restartLight)
	keyToken := newAgent(t, "Update key", allowRule(updateKeyLight))
	keyed := keyedBeforeUpdate(t, keyToken)

	agents := cli(t, "", "agent", "list")
	mandates := cli(t, "", "mandate", "list")
	logBefore := strings.TrimRight(auditLog(t), "\n")
	t.Logf("from %s", strings.TrimSpace(cli(t, "", "--version")))
	// Last before the update, so that it is still open when the previous version stops.
	ref, _ := pendingRequest(t, open, notes, restartLight, toggle(lightBefore))

	if _, err := run("rm", "-f", env.hm); err != nil {
		t.Fatal(err)
	}
	if err := runGateway(next); err != nil {
		t.Fatalf("the new version does not start on the data of the previous one: %v", err)
	}
	t.Logf("to %s", strings.TrimSpace(cli(t, "", "--version")))
	checkOpenRequestEnded(t, notes, openToken, ref, lightBefore)
	checkKeyAcrossUpdate(t, keyToken, keyed)
	if got := cli(t, "", "approver", "list"); got != approvers {
		t.Errorf("approvers after the update:\n%s\nwant\n%s", got, approvers)
	}
	checkCritical(t, "after the update")

	if got := cli(t, "", "agent", "list"); got != agents {
		t.Errorf("agents after the update:\n%s\nwant\n%s", got, agents)
	}
	if got := cli(t, "", "mandate", "list"); got != mandates {
		t.Errorf("mandates after the update:\n%s\nwant\n%s", got, mandates)
	}
	cli(t, "", "mandate", "check") // fails the test if a stored mandate no longer parses
	if !strings.HasPrefix(auditLog(t), logBefore) {
		t.Error("the audit log after the update does not start with the log before it")
	}

	s = session(t, token)
	ready(t, s)
	out, errText := call(t, s, "get_state", map[string]any{"entity_id": "light.kitchen_lights"})
	if errText != "" || out["state"] == "" {
		t.Fatalf("get_state after the update = %v, %q", out, errText)
	}
	logAfter := auditLog(t)
	if !strings.HasPrefix(logAfter, logBefore) {
		t.Error("the audit log lost entries after the first request of the new version")
	}
	if !hasLine(strings.TrimPrefix(logAfter, logBefore), `"entity_id":"light.kitchen_lights"`, `"action":"read"`) {
		t.Error("the read after the update is not in the audit log")
	}
	checkVersionMove(t, logBefore, logAfter)
	checkDowngrade(t, os.Getenv("E2E_IMAGE"), next)
}

// keyedBeforeUpdate switches updateKeyLight with updateKey and returns the arguments of
// the call.
func keyedBeforeUpdate(t *testing.T, token string) map[string]any {
	t.Helper()
	s := session(t, token)
	ready(t, s)
	keyed := map[string]any{"entity_id": updateKeyLight, "action": toggle(haState(t, updateKeyLight)), "idempotency_key": updateKey}
	if out, errText := call(t, s, "perform_action", keyed); errText != "" || out["status"] != "executed" {
		t.Fatalf("keyed perform_action before the update = %v, %q", out, errText)
	}
	return keyed
}

// checkKeyAcrossUpdate repeats the keyed call of keyedBeforeUpdate after the update: it is
// never sent again. Across the update that brought the fingerprint of commands (#238 step
// 3, S3-F3) the key names another call, idempotency_conflict; across any other the earlier
// outcome comes back, already_executed. The audit log has the execution once.
func checkKeyAcrossUpdate(t *testing.T, token string, keyed map[string]any) {
	t.Helper()
	s := session(t, token)
	ready(t, s)
	out, errText := call(t, s, "perform_action", keyed)
	if !strings.Contains(errText, "idempotency_conflict") && (errText != "" || out["status"] != "already_executed") {
		t.Errorf("the keyed call repeated after the update = %v, %q; want idempotency_conflict or already_executed", out, errText)
	}
	executed := 0
	for _, line := range strings.Split(auditLog(t), "\n") {
		if strings.Contains(line, `"entity_id":"`+updateKeyLight+`"`) && strings.Contains(line, `"status":"executed"`) {
			executed++
		}
	}
	if executed != 1 {
		t.Errorf("%s executed %d times in the audit log, want once", updateKeyLight, executed)
	}
}

// setUpApprovers sets the approver list explicitly, with both forms the command line has
// (all devices critical, and a device without critical actions and a language), and
// returns it as listed.
func setUpApprovers(t *testing.T) string {
	t.Helper()
	cli(t, "", "approver", "add", env.users[adminApprover].id, approverDevice)
	cli(t, "", "approver", "add", env.users[adminOther].id, approverDevice+":no-critical", "de")
	list := cli(t, "", "approver", "list")
	for _, user := range []string{adminApprover, adminOther} {
		if !strings.Contains(list, env.users[user].id) {
			t.Fatalf("approver %s not listed:\n%s", user, list)
		}
	}
	return list
}

// openAskRule makes every action on restartLight need a confirmation, with an approval
// timeout well beyond the update, so that the request is still open when the previous
// version stops.
func openAskRule(d map[string]any) {
	askRule(restartLight)(d)
	d["approval"].(map[string]any)["timeout"] = "PT2M"
}

// checkCritical fails unless every device of updateCritical is known and marked critical
// in the UI.
func checkCritical(t *testing.T, when string) {
	t.Helper()
	ui := uiLogin(t, adminApprover)
	eventually(t, "the critical marks "+when, time.Minute, func() bool {
		var catalog struct {
			Devices []struct {
				EntityID string `json:"entity_id"`
				Critical bool   `json:"critical"`
			} `json:"devices"`
		}
		status, body := ui.do(http.MethodGet, "api/devices", nil)
		if status != http.StatusOK || json.Unmarshal(body, &catalog) != nil {
			return false
		}
		marked := map[string]bool{}
		for _, d := range catalog.Devices {
			marked[d.EntityID] = d.Critical
		}
		for _, id := range updateCritical {
			if !marked[id] {
				return false
			}
		}
		return true
	})
}

// checkOpenRequestEnded: the request that was open when the previous version stopped ends
// at the start of the new one as cancelled/interrupted. The approver's notification is
// replaced by one without buttons, approval_status says so, the audit log records it, and
// the light was not switched.
func checkOpenRequestEnded(t *testing.T, notes <-chan notification, token, ref, lightBefore string) {
	t.Helper()
	if n := nextTitled(t, notes, "Approval request ended"); len(n.Actions) != 0 {
		t.Errorf("the replacement has buttons: %v", n.Actions)
	}
	s := session(t, token)
	ready(t, s)
	if _, errText := call(t, s, "approval_status", map[string]any{"approval_id": ref}); errText != "denied: approval_interrupted" {
		t.Errorf("approval_status after the update = %q", errText)
	}
	time.Sleep(2 * time.Second)
	if state := haState(t, restartLight); state != lightBefore {
		t.Errorf("%s changed from %q to %q", restartLight, lightBefore, state)
	}
	log := auditLog(t)
	if !hasLine(log, `"entity_id":"`+restartLight+`"`, `"outcome":"cancelled"`, `"cause":"interrupted"`) {
		t.Error("no cancelled/interrupted entry in the audit log")
	}
	if hasLine(log, `"entity_id":"`+restartLight+`"`, `"status":"executed"`) {
		t.Error("the open request was executed")
	}
}

// checkVersionMove: a log of audit/v0 moves on in audit/v1 (SPEC-v0 section 14). The
// entries of before stay as they are, and a checkpoint of version 0 is the last entry
// before the first of version 1, so that tools that know only version 0 can verify them.
func checkVersionMove(t *testing.T, before, after string) {
	t.Helper()
	const v0 = `"type":"https://home-mandate.org/audit/v0"`
	if !strings.Contains(before, v0) {
		t.Log("the previous version wrote audit/v1 already: no move to check")
		return
	}
	lines := strings.Split(strings.TrimSpace(after), "\n")
	first := -1
	for i, line := range lines {
		if strings.Contains(line, typeV1) {
			first = i
			break
		}
	}
	if first < 1 {
		t.Fatalf("no entry of audit/v1 after the update, or no entry before it")
	}
	if prev := lines[first-1]; !strings.Contains(prev, v0) || !strings.Contains(prev, `"event":"log.checkpoint"`) {
		t.Errorf("the entry before the first of audit/v1 is no checkpoint of audit/v0: %s", prev)
	}
	for _, line := range lines[first:] {
		if !strings.Contains(line, typeV1) {
			t.Errorf("an entry of audit/v0 after one of audit/v1: %s", line)
		}
	}
}

// checkDowngrade starts the previous version on the data the new one wrote in audit/v1
// (A-E3 of the plan of PR A). The previous version must not append to that log: either it
// refuses the log, or it writes nothing. The new version then starts again on a valid log.
func checkDowngrade(t *testing.T, previous, next string) {
	t.Helper()
	logBefore := strings.TrimRight(auditLog(t), "\n")
	if _, err := run("rm", "-f", env.hm); err != nil {
		t.Fatal(err)
	}
	if err := runGateway(previous); err != nil {
		t.Logf("the previous version refuses the log of the new one: %v", err)
	} else {
		t.Log("the previous version starts on the log of the new one")
	}
	time.Sleep(5 * time.Second) // a start writes its entries at once, if it writes any
	if _, err := run("rm", "-f", env.hm); err != nil {
		t.Fatal(err)
	}
	if err := runGateway(next); err != nil {
		t.Fatalf("the new version does not start again after the downgrade: %v", err)
	}
	logAgain := auditLog(t)
	if !strings.HasPrefix(logAgain, logBefore) {
		t.Fatal("the log changed before its end during the downgrade")
	}
	for _, line := range strings.Split(strings.TrimSpace(strings.TrimPrefix(logAgain, logBefore)), "\n") {
		if line != "" && !strings.Contains(line, typeV1) {
			t.Errorf("the previous version appended to the log of the new one: %s", line)
		}
	}
}
