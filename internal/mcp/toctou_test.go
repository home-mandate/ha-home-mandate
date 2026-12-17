// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
)

// Tests of a device that changes between the request, the confirmation and the execution
// (enforced mode). They pin what the gateway does today, before its core moves out of this
// repository (step 0b); known gaps are marked and fixed in step 0c.

// heldHarness holds every request until the test ends it, as pendingHarness does, on the
// voice assistant mandate edited by edit; tool calls wait 100 ms.
func heldHarness(t *testing.T, edit func(map[string]any)) (*harness, *fakeApprover) {
	t.Helper()
	f := &fakeApprover{hold: true}
	h := newHarness(t, edit)
	f.journal, h.approver, h.approvalWait = h.journal, f, 100*time.Millisecond
	h.url = h.serve(h.log)
	return h, f
}

// removeDevice takes entityID out of the directory, as a state_changed event without a
// new state does.
func (h *harness) removeDevice(entityID string) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	delete(h.catalog.devices, entityID)
}

// changeDevice edits the device entityID in the directory.
func (h *harness) changeDevice(entityID string, edit func(*catalog.Device)) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	dev := h.catalog.devices[entityID]
	edit(&dev)
	h.catalog.devices[entityID] = dev
}

// settledStatus polls approval_status for ref until the request is no longer pending and
// returns that answer.
func settledStatus(t *testing.T, h *harness, ref any) (map[string]any, string) {
	t.Helper()
	deadline := time.Now().Add(promptly)
	for {
		out, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref})
		if errText != "" || out["status"] != statusPending {
			return out, errText
		}
		if time.Now().After(deadline) {
			t.Fatalf("approval_status still pending after %s: %v", promptly, out)
		}
	}
}

// coverAsk asks for opening a cover in the porch; gateAsk asks for opening a gate there
// too.
func coverAsk(d map[string]any) {
	d["rules"] = append([]any{map[string]any{"id": "r-ask-cover", "resource": map[string]any{"category": "cover"},
		"actions": []any{"open"}, "decision": "ask"}}, d["rules"].([]any)...)
}

func porchAsk(d map[string]any) {
	d["rules"] = append([]any{map[string]any{"id": "r-ask-porch", "resource": map[string]any{"area": "porch"},
		"actions": []any{"open"}, "decision": "ask"}}, d["rules"].([]any)...)
}

// porchShutter is a cover whose device class makes it the category cover, not gate.
var porchShutter = catalog.Device{EntityID: "cover.porch", Category: "cover", Areas: []string{"porch"}, State: "closed",
	Attributes: map[string]any{"device_class": "shutter", "supported_features": 15}}

// becomesGarageDoor is what the directory makes of porchShutter after a state_changed
// event with the device class garage (catalog.Category): the critical category gate.
func becomesGarageDoor(h *harness) {
	h.changeDevice("cover.porch", func(d *catalog.Device) {
		d.Category = "gate"
		d.Attributes = map[string]any{"device_class": "garage", "supported_features": 15}
	})
}

// What happens to a confirmed request when the device changes while the human decides:
// the confirmation is checked again against the directory as it is at the execution
// (afterApproval), and the agent, the audit log and the journal agree on the outcome.
func TestDeviceChangesWhileTheHumanDecides(t *testing.T) {
	for name, tc := range map[string]struct {
		edit     func(map[string]any) // the mandate
		device   *catalog.Device      // added before the request
		entityID string
		action   string
		during   func(h *harness)
		calls    int    // calls that reached Home Assistant
		agent    string // approval_status while the result is kept
		journal  string // approval_status from the journal
		status   string
		deniedBy any
		errCode  any
		critical bool // the request went out as critical
	}{
		// The directory no longer has the entity: the evaluation after the confirmation
		// denies it as unknown_resource, before the state check (which would say
		// state_changed) is reached.
		"device removed": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) { h.removeDevice("lock.front_door") },
			agent:  "denied: mandate_changed", journal: "denied: mandate_changed",
			status: "denied", deniedBy: "mandate", critical: true},
		// A rename: the old ID is gone, the new one carries it as a former ID. The request
		// names the old ID, which the evaluation no longer finds.
		"device renamed": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) {
				dev, _ := h.catalog.Lookup("lock.front_door")
				h.removeDevice("lock.front_door")
				dev.EntityID, dev.Formers = "lock.entrance", []string{"lock.front_door"}
				h.addDevice(dev)
			},
			agent: "denied: mandate_changed", journal: "denied: mandate_changed",
			status: "denied", deniedBy: "mandate", critical: true},
		// cover => gate: no rule asks for a gate, the default denies.
		"category changes and no rule matches any more": {edit: coverAsk, device: &porchShutter, entityID: "cover.porch", action: "open",
			during: becomesGarageDoor,
			agent:  "denied: mandate_changed", journal: "denied: mandate_changed",
			status: "denied", deniedBy: "mandate"},
		// cover => gate under a rule that asks for both: executed. Known gap (0c): today the
		// request went out as non-critical (criticalRequest, approve.go) and is executed on
		// the gate although the approvers saw no critical request; it should be stopped (or
		// asked again as critical) when the category or critical mark changed.
		"category changes and the rule still asks": {edit: porchAsk, device: &porchShutter, entityID: "cover.porch", action: "open",
			during: becomesGarageDoor, calls: 1,
			agent: "executed", journal: "executed", status: "executed"},
		// Known gap (0c): today a device marked critical while the human decides is executed
		// on a request that went out as non-critical (approval.Service.Answer uses the
		// request's Critical, afterApproval only asks for "no deny"); it should be stopped,
		// or asked again as a critical request.
		"device becomes critical while the rule stays ask": {edit: func(d map[string]any) {
			d["rules"] = append([]any{map[string]any{"id": "r-ask-light", "resource": map[string]any{"entity_id": "light.kitchen"},
				"actions": []any{"turn_on"}, "decision": "ask"}}, d["rules"].([]any)...)
		}, entityID: "light.kitchen", action: "turn_on",
			during: func(h *harness) { h.changeDevice("light.kitchen", func(d *catalog.Device) { d.Critical = true }) },
			calls:  1, agent: "executed", journal: "executed", status: "executed"},
		// A registry change is pending: the directory is not current, nothing is executed.
		"catalog not ready": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) { h.catalog.setReady(false) },
			agent:  "unavailable", journal: "unavailable",
			status: "failed", errCode: "ha_unavailable", critical: true},
		// The lock moves into the garden, where a rule denies unlocking.
		"area move turns the ask into a deny": {edit: func(d map[string]any) {
			d["rules"] = append([]any{map[string]any{"id": "r-no-garden-unlock", "resource": map[string]any{"area": "garden"},
				"actions": []any{"unlock"}, "decision": "deny"}}, d["rules"].([]any)...)
		}, entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) {
				h.changeDevice("lock.front_door", func(d *catalog.Device) { d.Areas = []string{"garden"} })
			},
			agent: "denied: mandate_changed", journal: "denied: mandate_changed",
			status: "denied", deniedBy: "mandate", critical: true},
	} {
		t.Run(name, func(t *testing.T) {
			h, f := heldHarness(t, tc.edit)
			if tc.device != nil {
				h.addDevice(*tc.device)
			}
			before, _ := h.catalog.Lookup(tc.entityID)
			f.during = func() { tc.during(h) }
			out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": tc.entityID, "action": tc.action})
			if errText != "" || out["status"] != statusPending {
				t.Fatalf("perform_action = %v, %q", out, errText)
			}
			reqs := f.requests()
			if len(reqs) != 1 || reqs[0].Critical != tc.critical {
				t.Fatalf("requests = %+v, want one with critical %v", reqs, tc.critical)
			}
			f.end(f.heldIDs()[0], approvedNow(h))
			ref := out["approval_id"]
			got, errText := settledStatus(t, h, ref)
			if answer := statusText(got, errText); answer != tc.agent {
				t.Errorf("approval_status = %q, want %q", answer, tc.agent)
			}
			if calls := h.ha.recorded(); len(calls) != tc.calls {
				t.Errorf("Home Assistant calls = %+v, want %d", calls, tc.calls)
			}
			e := h.lastEntry()
			// The entry is recorded with the evaluation that was confirmed: the category and
			// the areas of the device at the request.
			if path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != tc.status ||
				path(e, "result", "denied_by") != tc.deniedBy || path(e, "result", "error") != tc.errCode ||
				path(e, "request", "resource", "category") != before.Category || path(e, "request", "resource", "critical") != nil {
				t.Errorf("audit entry = %s", mustJSON(e))
			}
			h.now.advance(resultKeep + time.Minute) // from the journal now
			got, errText = h.call(h.session(), "approval_status", map[string]any{"approval_id": ref})
			if answer := statusText(got, errText); answer != tc.journal {
				t.Errorf("approval_status from the journal = %q, want %q", answer, tc.journal)
			}
		})
	}
}

// statusText is an approval_status answer in one string: the error text, or the status.
func statusText(out map[string]any, errText string) string {
	if errText != "" {
		return errText
	}
	s, _ := out["status"].(string)
	return s
}
