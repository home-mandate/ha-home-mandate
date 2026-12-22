// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// goldenKnown maps the client ID of every agent of the harness to a placeholder that
// names the agent, for normaliseGolden.
func (h *harness) goldenKnown() map[string]string {
	h.t.Helper()
	agents, err := h.agents.List(context.Background())
	if err != nil {
		h.t.Fatal(err)
	}
	known := map[string]string{}
	for _, a := range agents {
		known[a.ClientID] = "<client_id of " + a.DisplayName + ">"
	}
	return known
}

// goldenEntriesSince returns the audit entries after the first before ones, normalised.
func (h *harness) goldenEntriesSince(before int) []any {
	h.t.Helper()
	known := h.goldenKnown()
	var out []any
	for _, e := range h.entries()[before:] {
		out = append(out, normaliseEntry(e, known))
	}
	return out
}

// goldenAnswer is what a perform_action or get_state call told the agent: its error text,
// or its structured result.
func goldenAnswer(out map[string]any, errText string) any {
	if errText != "" {
		return map[string]any{"error": errText}
	}
	return map[string]any{"result": out}
}

// goldenUnlock asks to unlock the front door, as unlock does, and returns the answer.
func goldenUnlock(h *harness) any {
	return goldenAnswer(h.call(h.session(), "perform_action",
		map[string]any{"entity_id": "lock.front_door", "action": "unlock", "reason": "The parcel service is at the door"}))
}

// goldenPerform calls perform_action with args and returns the answer.
func goldenPerform(h *harness, args map[string]any) any {
	return goldenAnswer(h.call(h.session(), "perform_action", args))
}

// stopNow turns the emergency stop on, as the UI does in the store.
func stopNow(h *harness) {
	if _, err := h.db.Exec(`INSERT INTO settings (key, value, updated_at) VALUES ('emergency_stop', 'on', '2026-10-13T12:00:00Z')`); err != nil {
		h.t.Error(err)
	}
}

// allowSnapshots lets the agent read everything and take snapshots, which the
// vocabulary has but Home-Mandate cannot execute.
func allowSnapshots(d map[string]any) {
	d["rules"] = []any{
		map[string]any{"id": "r-all", "resource": map[string]any{"any": true}, "actions": []any{"read", "snapshot"}, "decision": "allow", "allow_critical": true},
	}
}

// approvedBy is a fake approver that confirms (At: answeredAt stands for now) and runs
// during meanwhile.
func approvedBy(during func(h *harness)) (*fakeApprover, func(h *harness)) {
	f := &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, Via: approval.ViaPush, At: answeredAt}}
	return f, func(h *harness) {
		if during != nil {
			f.during = func() { during(h) }
		}
	}
}

// goldenAuditCase drives the real gateway into one outcome: setup returns the harness,
// act makes the request and returns what the agent got. The entries act adds are the
// golden value.
type goldenAuditCase struct {
	name  string
	setup func(t *testing.T) *harness
	act   func(t *testing.T, h *harness) any
}

func plainHarness(edit func(map[string]any)) func(t *testing.T) *harness {
	return func(t *testing.T) *harness { return newHarness(t, edit) }
}

// withApprover is an approval harness whose fake approver answers with res.
func withApprover(res approval.Result, err error) func(t *testing.T) *harness {
	return func(t *testing.T) *harness { return approvalHarness(t, &fakeApprover{result: res, err: err}) }
}

// approvedWhile is an approval harness whose approver confirms after during ran.
func approvedWhile(during func(h *harness)) func(t *testing.T) *harness {
	return func(t *testing.T) *harness {
		f, arm := approvedBy(during)
		h := approvalHarness(t, f)
		arm(h)
		return h
	}
}

// cancelledWhile is an approval harness whose request ends cancelled with cause after
// during ran, as in TestCancelledApprovals.
func cancelledWhile(cause string, during func(h *harness)) func(t *testing.T) *harness {
	return func(t *testing.T) *harness {
		f := &fakeApprover{result: approval.Result{ID: "cccccccccccccccccccccccccccccccc", Outcome: approval.OutcomeCancelled, Cause: cause, At: answeredAt}}
		h := approvalHarness(t, f)
		f.during = func() { during(h) }
		return h
	}
}

var (
	lightOn = map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}
	unlockF = func(_ *testing.T, h *harness) any { return goldenUnlock(h) }
)

func goldenAuditCases() []goldenAuditCase {
	return []goldenAuditCase{
		// executed
		{"executed/direct", plainHarness(nil), func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"executed/direct_with_parameters", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness_pct": 40}})
		}},
		{"executed/read", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenAnswer(h.call(h.session(), "get_state", map[string]any{"entity_id": "light.kitchen"}))
		}},
		{"executed/after_approval", approvedWhile(nil), unlockF},
		{"executed/read_after_approval", func(t *testing.T) *harness {
			return askReadHarness(t, &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, Via: approval.ViaUI, At: answeredAt}}, 0)
		}, func(_ *testing.T, h *harness) any { return goldenAnswer(readLock(h)) }},
		{"executed/audit_mode_deny_not_enforced", func(t *testing.T) *harness {
			h := newHarness(t, trialRules)
			h.auditMode()
			return h
		}, func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
		}},

		// denied by the mandate
		{"denied/mandate/no_mandate", func(t *testing.T) *harness {
			h := newHarness(t, nil)
			other, err := h.agents.Register(context.Background(), "No mandate", admin)
			if err != nil {
				t.Fatal(err)
			}
			h.token = h.issue(other.ClientID)
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/mandate/unknown_resource", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "light.nowhere", "action": "turn_on"})
		}},
		{"denied/mandate/no_match", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "climate.living_room", "action": "set_mode", "params": map[string]any{"hvac_mode": "heat"}})
		}},
		{"denied/mandate/no_match_outside_limits", plainHarness(limitsMandate), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "climate.living_room", "action": "set_temperature", "params": map[string]any{"temperature": 25.0}})
		}},
		{"denied/mandate/rule", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "alarm_control_panel.home", "action": "disarm"})
		}},
		{"denied/mandate/rule_on_unreadable_device", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "camera.porch", "action": "snapshot"})
		}},
		{"denied/mandate/revoked", func(t *testing.T) *harness {
			h := newHarness(t, nil)
			if err := h.mandates.Revoke(context.Background(), "m-voice-assistant", admin); err != nil {
				t.Fatal(err)
			}
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/mandate/expired", plainHarness(func(d map[string]any) { d["expires"] = "2026-10-02T00:00:00+02:00" }),
			func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/mandate/not_yet_valid", plainHarness(func(d map[string]any) { d["valid_from"] = "2999-01-01T00:00:00+01:00" }),
			func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},

		// denied by approval
		{"denied/approval/no_approval_service", plainHarness(nil), unlockF},
		{"denied/approval/critical_demotion_no_approval_service", func(t *testing.T) *harness {
			h := newHarness(t, nil)
			markCritical(h, "light.kitchen")
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/approval/critical_demotion_rejected", func(t *testing.T) *harness {
			h := approvalHarness(t, &fakeApprover{result: approval.Result{Outcome: approval.OutcomeRejected, By: approverID, Via: approval.ViaPush, At: answeredAt}})
			markCritical(h, "light.kitchen")
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/approval/rejected", withApprover(approval.Result{Outcome: approval.OutcomeRejected, By: approverID, Via: approval.ViaPush, At: answeredAt}, nil), unlockF},
		{"denied/approval/timeout", withApprover(approval.Result{Outcome: approval.OutcomeTimeout, At: answeredAt}, nil), unlockF},
		{"denied/approval/invalid_response", withApprover(approval.Result{Outcome: approval.OutcomeInvalidResponse, By: "user-2", Via: approval.ViaPush, At: answeredAt}, nil), unlockF},
		{"denied/approval/no_approver", withApprover(approval.Result{}, approval.ErrNoApprover), unlockF},
		{"denied/approval/cooldown_after_rejection", withApprover(approval.Result{Outcome: approval.OutcomeRejected, By: approverID, Via: approval.ViaUI, At: answeredAt}, nil),
			func(_ *testing.T, h *harness) any { return []any{goldenUnlock(h), goldenUnlock(h)} }},
		{"denied/approval/expired_confirmation", withApprover(approval.Result{Outcome: approval.OutcomeApproved, By: approverID, Via: approval.ViaPush, At: time.Now().Add(-10 * time.Minute)}, nil), unlockF},

		// denied by other checks
		{"denied/rate_limit", plainHarness(func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 1} }),
			func(_ *testing.T, h *harness) any {
				return []any{goldenPerform(h, lightOn), goldenPerform(h, lightOn), goldenPerform(h, lightOn)}
			}},
		{"denied/emergency_stop", func(t *testing.T) *harness {
			h := newHarness(t, nil)
			stopNow(h)
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},
		{"denied/emergency_stop_after_approval", approvedWhile(stopNow), unlockF},
		{"denied/authentication/invalid_token", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return map[string]any{"http_status": h.post("Bearer x").StatusCode}
		}},
		{"denied/authentication/agent_revoked_after_approval", approvedWhile(func(h *harness) {
			_, _ = h.db.Exec(`UPDATE tokens SET revoked_at = '2026-10-13T12:00:00Z'`)
		}), unlockF},
		{"denied/mandate/revoked_after_approval", approvedWhile(func(h *harness) {
			_ = h.mandates.Revoke(context.Background(), "m-voice-assistant", admin)
		}), unlockF},
		{"denied/audit/intent_unwritable", func(t *testing.T) *harness {
			h := newHarness(t, nil)
			h.intentsOverride = failingIntents{}
			h.url = h.serve(h.log)
			return h
		}, func(_ *testing.T, h *harness) any { return goldenPerform(h, lightOn) }},

		// cancelled approval requests
		{"cancelled/withdrawn", func(t *testing.T) *harness {
			h, _ := pendingHarness(t)
			return h
		}, func(t *testing.T, h *harness) any {
			pending := goldenUnlock(h)
			out := h.goldenPendingRef(t, pending)
			before := len(h.entries())
			cancel := goldenAnswer(h.call(h.session(), "approval_cancel", map[string]any{"approval_id": out}))
			waitFor(t, func() bool { return len(h.entries()) > before })
			return []any{pending, cancel}
		}},
		{"cancelled/emergency_stop", cancelledWhile(audit.CauseEmergencyStop, stopNow), unlockF},
		{"cancelled/revoked_agent", cancelledWhile(audit.CauseRevoked, func(h *harness) {
			_, _ = h.db.Exec(`UPDATE tokens SET revoked_at = '2026-10-13T12:00:00Z'`)
		}), unlockF},
		{"cancelled/revoked_mandate", cancelledWhile(audit.CauseRevoked, func(h *harness) {
			_ = h.mandates.Revoke(context.Background(), "m-voice-assistant", admin)
		}), unlockF},

		// failed
		{"failed/ha_unavailable_during_the_call", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.ha.set(func(f *fakeHA) { f.err = hass.ErrDisconnected })
			return goldenPerform(h, lightOn)
		}},
		{"failed/ha_error", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.ha.set(func(f *fakeHA) { f.err = &hass.CommandError{Code: "home_assistant_error", Message: "secret detail"} })
			return goldenPerform(h, lightOn)
		}},
		{"failed/ha_unavailable_before_the_decision", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.ha.set(func(f *fakeHA) { f.connected = false })
			return goldenPerform(h, lightOn)
		}},
		{"failed/ha_error_after_approval", approvedWhile(func(h *harness) {
			h.ha.set(func(f *fakeHA) { f.err = &hass.CommandError{Code: "home_assistant_error", Message: "secret detail"} })
		}), unlockF},
		{"failed/timezone_unknown", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.setHousehold("", "hm-service-user")
			return goldenPerform(h, lightOn)
		}},
		{"failed/service_user_unknown", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.setHousehold("Europe/Berlin", "")
			return goldenPerform(h, lightOn)
		}},
		{"failed/clock_behind", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.clock.set(true, nil)
			return goldenPerform(h, lightOn)
		}},
		{"failed/invalid_params", plainHarness(nil), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness_pct": 150}})
		}},
		{"failed/not_supported_by_the_vocabulary", plainHarness(allowSnapshots), func(_ *testing.T, h *harness) any {
			return goldenPerform(h, map[string]any{"entity_id": "camera.porch", "action": "snapshot"})
		}},
		{"failed/not_supported_by_the_device", plainHarness(nil), func(_ *testing.T, h *harness) any {
			h.catalog.put(catalog.Device{EntityID: "light.kitchen", Category: "light", Areas: []string{"kitchen", "floor:ground"}, State: "off",
				Attributes: map[string]any{"friendly_name": "Kitchen", "supported_color_modes": []any{"onoff"}}})
			return goldenPerform(h, map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness_pct": 40}})
		}},
		{"failed/already_in_state_before_asking", withApprover(approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}, nil),
			func(_ *testing.T, h *harness) any {
				h.setState("lock.front_door", "unlocked")
				return goldenUnlock(h)
			}},
		{"failed/already_in_state_after_approval", approvedWhile(func(h *harness) { h.setState("lock.front_door", "unlocked") }), unlockF},
		{"failed/state_changed_after_approval", approvedWhile(func(h *harness) { h.setState("lock.front_door", "jammed") }), unlockF},
	}
}

// markCritical marks a device of the harness as critical, as the household does.
func markCritical(h *harness, entityID string) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	dev := h.catalog.devices[entityID]
	dev.Critical = true
	h.catalog.devices[entityID] = dev
}

// goldenPendingRef is the approval_id of a pending answer of goldenAnswer.
func (h *harness) goldenPendingRef(t *testing.T, answer any) string {
	t.Helper()
	m, _ := answer.(map[string]any)
	out, _ := m["result"].(map[string]any)
	ref, _ := out["approval_id"].(string)
	if ref == "" {
		t.Fatalf("not pending: %v", answer)
	}
	return ref
}

// The audit entry of every outcome the gateway can reach, produced by the real gateway,
// against testdata/golden/audit_entries.json: the entries are the household's record and
// must not change unnoticed (step 0b, before the gateway core moves).
func TestGoldenAuditEntries(t *testing.T) {
	got := map[string]any{}
	for _, c := range goldenAuditCases() {
		t.Run(c.name, func(t *testing.T) {
			h := c.setup(t)
			before := len(h.entries())
			answer := c.act(t, h)
			got[c.name] = map[string]any{"agent_got": normaliseGolden(generic(t, answer), h.goldenKnown()), "entries": h.goldenEntriesSince(before)}
		})
	}
	checkGolden(t, "audit_entries.json", got)
}
