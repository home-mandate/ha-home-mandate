// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// resendLight is asked for and never switched: every request here is denied.
const resendLight = "light.bed_light"

// Issue #49 (S5-F9): the approver swipes a request's notification away on Android while
// the request is open. After the delay the same notification (same tag and buttons) comes
// again, once: a second dismissal does not bring it a third time. The answer then ends the
// request and clears it.
func TestDismissedRequestIsSentAgainOnce(t *testing.T) {
	notes := watchNotifications(t)
	// Long enough for the agent's wait and the delay of the resend.
	s := session(t, newAgent(t, "Dismissed request", func(d map[string]any) {
		askRule(resendLight)(d)
		d["rules"].([]any)[0].(map[string]any)["approval"] = map[string]any{"timeout": "PT170S", "approvers": []any{env.users[adminApprover].id}}
	}))
	ready(t, s)
	id, n := pendingRequest(t, s, notes, resendLight, toggle(haState(t, resendLight)))
	if !strings.HasPrefix(n.Tag, "hm_request_") || n.Service != approverDevice {
		t.Fatalf("request = %+v", n)
	}
	sameTag := func(m notification) bool { return m.Service == n.Service && m.Tag == n.Tag }

	dismiss(t, adminApprover, n.Tag)
	dismiss(t, adminApprover, n.Tag) // reported twice: still once
	again := nextNotificationWhere(t, notes, sameTag)
	if again.Title != n.Title || again.Message != n.Message || !slices.Equal(again.Actions, n.Actions) {
		t.Fatalf("sent again %+v, want %+v", again, n)
	}
	// The second report was handled right after the first: a resend of it would come now.
	quiet := time.After(testwait.Never)
	for waiting := true; waiting; {
		select {
		case m := <-notes:
			if sameTag(m) {
				t.Fatalf("sent a third time: %+v", m)
			}
		case <-quiet:
			waiting = false
		}
	}

	answer(t, adminApprover, n.Actions[1])
	if r := settled(t, s, pendingResult(id)); r.errText != "denied: approval_rejected" {
		t.Fatalf("after no: %v, %q", r.out, r.errText)
	}
	if cleared := nextNotificationWhere(t, notes, sameTag); cleared.Message != "clear_notification" || len(cleared.Actions) != 0 {
		t.Errorf("after the answer %+v, want it cleared", cleared)
	}
}
