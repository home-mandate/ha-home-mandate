// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// A confirmation that arrives after the request ended, by its timeout or because the
// agent withdrew it, executes nothing at gateway level: the late answer is discarded by
// the approval service, Home Assistant is never called, and the journal, the audit log
// and approval_status keep the end that was recorded.

// testPersons are the persons in db, signed in through Home Assistant's adapter.
func testPersons(t testing.TB, db *sql.DB) *people.Store {
	t.Helper()
	s, err := people.NewStore(db, people.StoreConfig{SignInSource: hass.AdapterName})
	if err != nil {
		t.Fatal(err)
	}
	return s
}

// lateAnswerHarness runs the gateway with the real approval service; requests time out
// after maxTimeout, tool calls wait 50 ms. The approver may also answer in the UI.
func lateAnswerHarness(t *testing.T, maxTimeout time.Duration) (*harness, *approval.Service, *pushes) {
	t.Helper()
	h := newHarness(t, nil)
	approvers := approval.NewApprovers(h.db, h.log, map[string]approval.ChannelCheck{hass.AdapterName: hass.CheckChannel}, testPersons(t, h.db))
	if err := approvers.Put(context.Background(), approval.Approver{UserID: approverID, UI: true, UICritical: true,
		Devices: []approval.Device{{Channel: platform.Channel{Adapter: hass.AdapterName, Kind: platform.ChannelPush, Address: "mobile_app_phone"}, Critical: true}}}, audit.Actor{Kind: audit.ActorUser, ID: admin.ID}); err != nil {
		t.Fatal(err)
	}
	push := &pushes{}
	svc := approval.New(approval.Config{Approvers: approvers, Notifier: push, Journal: h.journal, ServiceUser: h.serviceUser,
		MaxTimeout: maxTimeout, IsAdmin: func(context.Context, string) (bool, error) { return true, nil }})
	h.approver, h.approvalWait = svc, 50*time.Millisecond
	h.url = h.serve(h.log)
	return h, svc, push
}

// lateUnlock asks to unlock and returns the approval ID and the request's ID in the journal.
func lateUnlock(t *testing.T, h *harness) (ref, row string) {
	t.Helper()
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"})
	if errText != "" || out["status"] != "pending" {
		t.Fatalf("perform_action = %v, %q", out, errText)
	}
	ref, _ = out["approval_id"].(string)
	if err := h.db.QueryRow(`SELECT id FROM approval_journal WHERE agent_ref = ?`, ref).Scan(&row); err != nil {
		t.Fatal(err)
	}
	return ref, row
}

// answerLate presses approve on the phone and in the UI after the end, and checks that
// neither was taken and nothing was executed or recorded.
func answerLate(t *testing.T, h *harness, svc *approval.Service, push *pushes, row string) {
	t.Helper()
	before := len(h.entries())
	data, _ := json.Marshal(map[string]any{"action": "HM_APPROVE_" + push.nonce()})
	hass.Answers(svc)(hass.Event{EventType: hass.EventMobileAppNotificationAction, Data: data, Context: hass.EventContext{UserID: approverID}})
	if _, err := svc.Answer(context.Background(), row, approverID, true); !errors.Is(err, approval.ErrNotPending) {
		t.Errorf("late answer in the UI: %v", err)
	}
	time.Sleep(testwait.Never) // time for an execution that must not happen
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("a late confirmation executed: %+v", calls)
	}
	if after := len(h.entries()); after != before {
		t.Errorf("%d audit entries after the late answer, %d before", after, before)
	}
	if svc.IsOpen(row) || len(svc.Open()) != 0 {
		t.Errorf("open after the late answer: %+v", svc.Open())
	}
}

// The request timed out (the approval timeout, not the agent's short wait): a late
// confirmation on the phone or in the UI executes nothing; it stays denied/timeout.
func TestALateConfirmationAfterTheTimeoutExecutesNothing(t *testing.T) {
	h, svc, push := lateAnswerHarness(t, 300*time.Millisecond)
	ref, row := lateUnlock(t, h)
	waitFor(t, func() bool { state, _ := h.journalRow(row); return state == "ended" })
	if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref}); errText != "denied: approval_timeout" {
		t.Fatalf("status after the timeout = %q", errText)
	}

	answerLate(t, h, svc, push, row)

	if state, outcome := h.journalRow(row); state != "ended" || outcome != approval.OutcomeTimeout {
		t.Errorf("journal = %s %s", state, outcome)
	}
	e := h.lastEntry()
	if path(e, "approval", "outcome") != "timeout" || path(e, "approval", "by") != nil || path(e, "result", "status") != "denied" ||
		path(e, "result", "denied_by") != "approval" {
		t.Errorf("audit entry = %v", e)
	}
	if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref}); errText != "denied: approval_timeout" {
		t.Errorf("status after the late answer = %q", errText)
	}
}

// The agent withdrew the request with approval_cancel: a confirmation pressed afterwards
// on the phone or in the UI executes nothing; it stays cancelled/withdrawn.
func TestALateConfirmationAfterApprovalCancelExecutesNothing(t *testing.T) {
	h, svc, push := lateAnswerHarness(t, time.Minute)
	ref, row := lateUnlock(t, h)
	if out, errText := h.call(h.session(), "approval_cancel", map[string]any{"approval_id": ref}); errText != "" || out["status"] != "withdrawn" {
		t.Fatalf("cancel = %v, %q", out, errText)
	}

	answerLate(t, h, svc, push, row)

	if state, outcome := h.journalRow(row); state != "ended" || outcome != approval.OutcomeCancelled {
		t.Errorf("journal = %s %s", state, outcome)
	}
	e := h.lastEntry()
	if path(e, "approval", "outcome") != "cancelled" || path(e, "approval", "cause") != "withdrawn" || path(e, "approval", "by") != nil ||
		path(e, "result", "status") != "denied" {
		t.Errorf("audit entry = %v", e)
	}
	if _, errText := h.call(h.session(), "approval_status", map[string]any{"approval_id": ref}); errText != "denied: approval_withdrawn" {
		t.Errorf("status after the late answer = %q", errText)
	}
}
