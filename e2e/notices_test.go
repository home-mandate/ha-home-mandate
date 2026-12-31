// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package e2e

import (
	"slices"
	"strings"
	"testing"
	"time"
)

// openOnPhone has a new agent ask to unlock the door and waits until the request is on p,
// admin-other's phone at service, with nobody having answered; it returns the tag of the
// notification.
func openOnPhone(t *testing.T, agent, service string, p *phone) string {
	t.Helper()
	phoneApprover(t, service)
	eventually(t, "the phone bound", time.Minute, func() bool { return hasLine(logsOf(env.hm), "approver's device bound", service) })
	s := phoneAgent(t, agent)
	lockDoor(t)
	ch := callAsync(t, s, "perform_action", map[string]any{"entity_id": phoneDoor, "action": "unlock", "reason": "notice test"})
	var question push
	eventually(t, "the request on the phone", 30*time.Second, func() bool {
		got := pushesTo(t, p.pushToken)
		i := slices.IndexFunc(got, func(m push) bool { return m.Title == "Approval needed: "+agent })
		if i >= 0 {
			question = got[i]
		}
		return i >= 0
	})
	env.secrets = append(env.secrets, strings.TrimPrefix(question.Actions[0], "HM_APPROVE_"))
	if r := awaitResult(t, ch); r.errText != "" || r.out["status"] != "pending" {
		t.Fatalf("request = %v, %q", r.out, r.errText)
	}
	return question.Tag
}

// noticeOnPhone waits for the notice that replaces the request under tag on p, without
// buttons; there is exactly one, and the door stays locked.
func noticeOnPhone(t *testing.T, p *phone, tag string) {
	t.Helper()
	ended := func() (out []push) {
		for _, m := range pushesTo(t, p.pushToken) {
			if m.Tag == tag && m.Title == "Approval request ended" {
				out = append(out, m)
			}
		}
		return out
	}
	eventually(t, "the notice on the phone", 2*time.Minute, func() bool { return len(ended()) > 0 })
	if got := ended(); len(got) != 1 || len(got[0].Actions) != 0 {
		t.Errorf("notices %+v, want one without buttons", got)
	}
	if state := haState(t, phoneDoor); state != "locked" {
		t.Errorf("the door is %s", state)
	}
}

// Issue #302: the phone's notify service is not there when the restarted gateway connects,
// as after a reboot of the host while Home Assistant is still starting. The harness cannot
// hold Home Assistant in that state, so the phone's integration is switched off meanwhile.
// The notice is kept, and reaches the phone when the service is back, without another start
// of the gateway or a new connection.
func TestNoticeOnceThePhoneIsBack(t *testing.T) {
	const service = "mobile_app_e2e_late_phone"
	p := testPhone(t, "E2E Late Phone")
	if err := waitNotifyService(service, true); err != nil {
		t.Fatal(err)
	}
	tag := openOnPhone(t, "Open without a phone", service, p)
	entry, _ := p.entry(t)
	haCommand(t, map[string]any{"type": "config_entries/disable", "entry_id": entry, "disabled_by": "user"})
	if err := waitNotifyService(service, false); err != nil {
		t.Fatal(err)
	}
	killGateway(t)
	eventually(t, "the notice tried in vain", time.Minute, func() bool {
		return hasLine(logsOf(env.hm), "notice after a restart not delivered", service)
	})
	haCommand(t, map[string]any{"type": "config_entries/disable", "entry_id": entry, "disabled_by": nil})
	noticeOnPhone(t, p, tag)
}
