package mcp

import (
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
)

// While a registry change is fetched, agents list and read on the last directory, but
// every action waits for the new one (#285).
func TestReadsUseTheLastDirectoryWhileItIsFetched(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	h.catalog.setBehind()
	out, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"})
	if errText != "" || out["state"] != "off" {
		t.Errorf("get_state = %v, %q", out, errText)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "executed" {
		t.Errorf("read entry = %v", e)
	}
	out, errText = h.call(s, "list_devices", nil)
	if devices, _ := out["devices"].([]any); errText != "" || len(devices) == 0 {
		t.Errorf("list_devices = %v, %q", out, errText)
	}
	if _, errText := h.call(s, "list_my_permissions", nil); errText != "" {
		t.Errorf("list_my_permissions = %q", errText)
	}
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "unavailable" {
		t.Errorf("perform_action = %q, want unavailable", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "ha_unavailable" {
		t.Errorf("action entry = %v", e)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant called on the last directory: %v", calls)
	}
	h.catalog.setReady(true)
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "" {
		t.Errorf("perform_action on the new directory = %q", errText)
	}
}

// A read a human is asked for outlives the call: it is asked on the new directory only.
func TestAskedReadsWaitForTheNewDirectory(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-read", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"read"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	approver := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h.approver = approver
	h.url = h.serve(h.log)
	s := h.session()
	h.catalog.setBehind()
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "unavailable" {
		t.Errorf("get_state with read ask = %q, want unavailable", errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "ha_unavailable" || path(e, "evaluation", "decision") != "ask" {
		t.Errorf("audit entry = %v", e)
	}
	approver.mu.Lock()
	asked := len(approver.asked)
	approver.mu.Unlock()
	if asked != 0 {
		t.Errorf("a human was asked on the last directory: %d", asked)
	}
}

// Without a connection nothing is read, whatever the catalog holds.
func TestNoReadWhileDisconnected(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	h.catalog.setBehind()
	h.ha.set(func(f *fakeHA) { f.connected = false })
	for tool, args := range map[string]map[string]any{
		"get_state":           {"entity_id": "light.kitchen"},
		"list_devices":        nil,
		"list_my_permissions": nil,
	} {
		if _, errText := h.call(s, tool, args); errText != "unavailable" {
			t.Errorf("%s = %q, want unavailable", tool, errText)
		}
	}
	if !strings.Contains(h.auditLog(), `"error":"ha_unavailable"`) {
		t.Error("refusal not logged")
	}
}

// A directory that becomes ready between the lookup and the question is not asked on: the
// decision was made on the last one.
func TestAnAskedReadIsNotAskedOnADecisionOfTheLastDirectory(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = append([]any{map[string]any{"id": "r-ask-read", "resource": map[string]any{"entity_id": "light.kitchen"},
			"actions": []any{"read"}, "decision": "ask"}}, d["rules"].([]any)...)
	})
	approver := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h.approver = approver
	h.url = h.serve(h.log)
	s := h.session()
	h.catalog.setBehind()
	h.catalog.onNextLookup(func() { h.catalog.setReady(true) })
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "unavailable" {
		t.Errorf("get_state = %q, want unavailable", errText)
	}
	approver.mu.Lock()
	asked := len(approver.asked)
	approver.mu.Unlock()
	if asked != 0 {
		t.Errorf("asked on a decision of the last directory: %d", asked)
	}
}

// A read answers with the state of the device decided on: another that took its ID since
// is not found.
func TestAReadAnswersOnlyForTheDeviceDecidedOn(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	h.catalog.setBehind()
	h.catalog.onNextLookup(func() {
		h.catalog.mu.Lock()
		dev := h.catalog.devices["light.kitchen"]
		dev.Identity = "another-entity"
		h.catalog.devices["light.kitchen"] = dev
		h.catalog.mu.Unlock()
	})
	if out, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "not_found" {
		t.Errorf("get_state = %v, %q, want not_found", out, errText)
	}
	if e := h.lastEntry(); path(e, "result", "error") != "not_found" {
		t.Errorf("audit entry = %v", e)
	}
}
