// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// SPEC-v0 section 11.1 item 9 at the level of serve: what a previous process left in the
// approval journal is recorded before the gateway exists, and once its platform is
// connected the approvers' notifications are replaced.
func TestRequestsEndedByARestartAreRecordedAndAnnounced(t *testing.T) {
	ctx := context.Background()
	f := newFakePlatform(t, func(f *fakePlatform) { // before the gateway exists
		now := time.Now()
		req := approval.Request{ClientID: "hm-client:voice", Agent: "Voice assistant", EntityID: "lock.front_door", Device: "Front door", Action: "unlock",
			Record: &approval.Record{ParamsDigest: "sha256:" + strings.Repeat("b", 64), Entry: audit.Entry{
				Agent:      &audit.Agent{ClientID: "hm-client:voice", DisplayName: "Voice assistant"},
				Request:    &audit.Request{Time: now, Timezone: "Europe/Berlin", Resource: audit.Resource{EntityID: "lock.front_door", Category: "lock"}, Action: "unlock"},
				Mandate:    &audit.Mandate{ID: "m-voice", Digest: "sha256:" + strings.Repeat("a", 64)},
				Evaluation: &audit.Evaluation{Decision: "ask", Reason: "rule", RuleID: ptr("r-locks"), ApprovalTimeout: "PT2M"},
			}}}
		// The approver's device as 0.1.x stored it: without a binding, as the journal's row.
		// The notice goes to the phone it is bound to at its first resolution (#297).
		if err := f.state.approvers.Put(ctx, approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: phoneChannel("mobile_app_markus"), Critical: true}}}, localAdmin); err != nil {
			t.Fatal(err)
		}
		if err := f.state.journal.Open(ctx, approval.Opened{ID: strings.Repeat("1", 32), Tag: "hm_request_1", Request: req, Created: now, Expires: now.Add(time.Minute),
			Notified: []approval.Notified{{UserID: ownerID, Channel: phoneChannel("mobile_app_markus"), Lang: "de"}}}); err != nil {
			t.Fatal(err)
		}

		var logs bytes.Buffer
		logger := slog.New(slog.NewTextHandler(&logs, nil))
		if err := recoverApprovals(ctx, approval.NewJournal(f.state.store.DB(), logger), f.state.log, logger); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(logs.String(), "approval requests ended by the restart") {
			t.Errorf("log = %s", logs.String())
		}
		var buf bytes.Buffer
		if err := f.state.log.Export(ctx, &buf); err != nil {
			t.Fatal(err)
		}
		if !strings.Contains(buf.String(), `"cause":"interrupted"`) {
			t.Errorf("audit log = %s", buf.String())
		}
	})
	f.connects()
	waitUntil(t, func() bool { return len(f.notifier.Sent()) > 0 })
	if got := f.notifier.Sent()[0].Channel; got != ownersPhone {
		t.Errorf("the notice went to %+v", got)
	}
	var notice string
	waitUntil(t, func() bool {
		_ = f.state.store.DB().QueryRow(`SELECT notice FROM approval_journal`).Scan(&notice)
		return notice == ""
	})
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testwait.Long)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("timed out")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func ptr[T any](v T) *T { return &v }

// A direct execution a previous process started and did not record is recorded at start
// as failed/outcome_unknown and nothing of it remains (SPEC-v0 sections 9 and 11.1 item 9).
func TestExecutionsEndedByARestartAreRecorded(t *testing.T) {
	ctx := context.Background()
	c := newCLI(t)
	s, err := openTestStore(ctx, c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	intents := intent.New(s.store.DB(), nil)
	rule := "r-lights"
	if _, err := intents.Begin(ctx, audit.Entry{
		Agent:      &audit.Agent{ClientID: "hm-client:voice", DisplayName: "Voice assistant"},
		Request:    &audit.Request{Time: time.Now(), Timezone: "Europe/Berlin", Resource: audit.Resource{EntityID: "light.kitchen", Category: "light"}, Action: "turn_on"},
		Mandate:    &audit.Mandate{ID: "m-voice", Digest: "sha256:" + strings.Repeat("a", 64)},
		Evaluation: &audit.Evaluation{Decision: "allow", Reason: "rule", RuleID: &rule}}); err != nil {
		t.Fatal(err)
	}
	var logs bytes.Buffer
	logger := slog.New(slog.NewTextHandler(&logs, nil))
	if err := recoverIntents(ctx, intent.New(s.store.DB(), logger), s.log, logger); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(logs.String(), "executions ended by the restart") {
		t.Errorf("log = %s", logs.String())
	}
	var buf bytes.Buffer
	if err := s.log.Export(ctx, &buf); err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(buf.String(), `"error":"outcome_unknown"`) || !strings.Contains(buf.String(), `"entity_id":"light.kitchen"`) {
		t.Errorf("audit log = %s", buf.String())
	}
	if n, err := intents.Count(ctx); err != nil || n != 0 {
		t.Errorf("intents = %d, %v", n, err)
	}
}
