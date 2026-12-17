// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
)

// Tests of a device that changes between the request, the confirmation and the execution
// (enforced mode), written before the gateway's core moves out of this repository (step 0b)
// and completed in step 0c.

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

// kitchenLightAsk asks for turning on the kitchen light.
func kitchenLightAsk(d map[string]any) {
	d["rules"] = append([]any{map[string]any{"id": "r-ask-light", "resource": map[string]any{"entity_id": "light.kitchen"},
		"actions": []any{"turn_on"}, "decision": "ask"}}, d["rules"].([]any)...)
}

// criticalKitchenLight is the kitchen light, marked critical by the household.
var criticalKitchenLight = catalog.Device{EntityID: "light.kitchen", Category: "light", Areas: []string{"kitchen", "floor:ground"},
	State: "off", Critical: true, Attributes: map[string]any{"friendly_name": "Kitchen"}}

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
		// The directory no longer has the entity: failed/not_found, checked before the
		// evaluation after the confirmation (which would deny it as unknown_resource) and
		// the state check (which would say state_changed).
		"device removed": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) { h.removeDevice("lock.front_door") },
			agent:  "failed: not_found", journal: "failed: not_found",
			status: "failed", errCode: "not_found", critical: true},
		// A rename: the old ID is gone, the new one carries it as a former ID. The request
		// names the old ID, which the directory no longer has.
		"device renamed": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) {
				dev, _ := h.catalog.Lookup("lock.front_door")
				h.removeDevice("lock.front_door")
				dev.EntityID, dev.Formers = "lock.entrance", []string{"lock.front_door"}
				h.addDevice(dev)
			},
			agent: "failed: not_found", journal: "failed: not_found",
			status: "failed", errCode: "not_found", critical: true},
		// Removed while a registry change is pending: the directory is not current, so the
		// device may only seem gone.
		"device removed while the catalog is not ready": {entityID: "lock.front_door", action: "unlock",
			during: func(h *harness) { h.removeDevice("lock.front_door"); h.catalog.setReady(false) },
			agent:  "unavailable", journal: "unavailable",
			status: "failed", errCode: "ha_unavailable", critical: true},
		// cover => gate: no rule asks for a gate, the default denies.
		"category changes and no rule matches any more": {edit: coverAsk, device: &porchShutter, entityID: "cover.porch", action: "open",
			during: becomesGarageDoor,
			agent:  "denied: mandate_changed", journal: "denied: mandate_changed",
			status: "denied", deniedBy: "mandate"},
		// cover => gate under a rule that asks for both: the request went out as
		// non-critical (criticalRequest, approve.go) and confirmed what the approvers saw, a
		// cover; it is not executed on the gate.
		"category changes and the rule still asks": {edit: porchAsk, device: &porchShutter, entityID: "cover.porch", action: "open",
			during: becomesGarageDoor,
			agent:  "denied: approval_stale", journal: "denied: approval_stale",
			status: "denied", deniedBy: "approval", errCode: "approval_stale"},
		// A device the household marks critical while the human decides: the request went
		// out as non-critical, to devices without critical requests too.
		"device becomes critical while the rule stays ask": {edit: kitchenLightAsk, entityID: "light.kitchen", action: "turn_on",
			during: func(h *harness) { h.changeDevice("light.kitchen", func(d *catalog.Device) { d.Critical = true }) },
			agent:  "denied: approval_stale", journal: "denied: approval_stale",
			status: "denied", deniedBy: "approval", errCode: "approval_stale"},
		// The mark removed while the human decides: the request was critical, more than
		// needed now; executed.
		"device becomes less critical": {edit: kitchenLightAsk, device: &criticalKitchenLight, entityID: "light.kitchen", action: "turn_on",
			during: func(h *harness) { h.changeDevice("light.kitchen", func(d *catalog.Device) { d.Critical = false }) },
			calls:  1, agent: "executed", journal: "executed", status: "executed", critical: true},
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
			// The entry is recorded with the evaluation that was confirmed: the category, the
			// areas and the mark of the device at the request.
			if path(e, "approval", "outcome") != "approved" || path(e, "result", "status") != tc.status ||
				path(e, "result", "denied_by") != tc.deniedBy || path(e, "result", "error") != tc.errCode ||
				path(e, "request", "resource", "category") != before.Category || path(e, "request", "resource", "critical") != markOf(before) {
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

// markOf is the critical member of an entry's resource for dev: true if marked, else
// absent.
func markOf(dev catalog.Device) any {
	if dev.Critical {
		return true
	}
	return nil
}

// statusText is an approval_status answer in one string: the error text, or the status.
func statusText(out map[string]any, errText string) string {
	if errText != "" {
		return errText
	}
	s, _ := out["status"].(string)
	return s
}

// A request refused as approval_stale leaves no wait behind: asked again, it goes out as
// what the device is now, a critical request.
func TestAStaleRequestAskedAgainIsCritical(t *testing.T) {
	h, f := heldHarness(t, kitchenLightAsk)
	f.during = func() { h.changeDevice("light.kitchen", func(d *catalog.Device) { d.Critical = true }) }
	args := map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}
	first, errText := h.call(h.session(), "perform_action", args)
	if errText != "" || first["status"] != statusPending {
		t.Fatalf("perform_action = %v, %q", first, errText)
	}
	f.end(f.heldIDs()[0], approvedNow(h))
	if out, errText := settledStatus(t, h, first["approval_id"]); statusText(out, errText) != "denied: approval_stale" {
		t.Fatalf("approval_status = %v, %q", out, errText)
	}
	f.during = nil
	again, errText := h.call(h.session(), "perform_action", args)
	if errText != "" || again["status"] != statusPending || again["approval_id"] == first["approval_id"] {
		t.Fatalf("asked again = %v, %q", again, errText)
	}
	reqs := f.requests()
	if len(reqs) != 2 || reqs[0].Critical || !reqs[1].Critical {
		t.Fatalf("requests = %+v, want a non-critical one, then a critical one", reqs)
	}
	f.end(f.heldIDs()[0], approvedNow(h))
	if out, errText := settledStatus(t, h, again["approval_id"]); statusText(out, errText) != statusExecuted {
		t.Errorf("approval_status of the critical request = %v, %q", out, errText)
	}
	if calls := h.ha.recorded(); len(calls) != 1 {
		t.Errorf("Home Assistant calls = %+v, want 1", calls)
	}
}
