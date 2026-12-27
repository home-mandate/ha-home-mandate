// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const tapURL = "https://hm.example.org/ui/#/audit/requests"

func clearedEvent(tag, userID string) platform.Dismissal {
	return platform.Dismissal{Adapter: LegacyAdapter, User: userID, Key: tag}
}

// quiet fails if a notification arrives within d.
func (f *fakeNotifier) quiet(t *testing.T, d time.Duration) {
	t.Helper()
	select {
	case s := <-f.ch:
		t.Fatalf("unexpected notification to %s", s.service)
	case <-time.After(d):
	}
}

// Issue #49: a tap opens where the request can be answered, and on Android it does not
// dismiss the notification; the link never carries the nonce.
func TestNotificationTapTargetAndSticky(t *testing.T) {
	for _, tt := range []struct {
		name, target string
	}{{"with a target", tapURL}, {"without", ""}} {
		t.Run(tt.name, func(t *testing.T) {
			e := newEnv(t, time.Minute)
			var mu sync.Mutex
			asked := map[string]bool{}
			e.svc.cfg.TapTarget = func(id string) string {
				mu.Lock()
				defer mu.Unlock()
				asked[id] = true
				return tt.target
			}
			e.ask(request())
			s := e.notifier.next(t)
			// Asked for this request's ID only, once per device reached.
			mu.Lock()
			if len(asked) != 1 || strings.Contains(s.n.Link, s.n.Key) {
				t.Errorf("tap target asked for %v", asked)
			}
			for id := range asked {
				if len(id) != 32 {
					t.Errorf("tap target asked for %q", id)
				}
			}
			mu.Unlock()
			if s.n.Link != tt.target || !s.n.Sticky {
				t.Errorf("url %q, sticky %v", s.n.Link, s.n.Sticky)
			}
			if nonce := nonceOf(t, s); strings.Contains(s.n.Link, nonce) {
				t.Error("the link carries the nonce")
			}
			if !strings.Contains(s.n.Body, "Expand the notification") && !strings.Contains(s.n.Body, "Benachrichtigung aufziehen") {
				t.Errorf("no hint how to answer: %q", s.n.Body)
			}
		})
	}
}

// Swiped away or tapped by mistake while the request is open: sent again once per person,
// to the devices that had it, under the same tag and with the same buttons.
func TestClearedNotificationIsSentAgainOncePerPerson(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.svc.cfg.ResendDelay = 10 * time.Millisecond
	ch := e.ask(request())
	first, second := e.notifier.next(t), e.notifier.next(t)
	byService := map[string]sent{first.service: first, second.service: second}
	markus := byService["mobile_app_markus"]

	e.svc.Dismissed(clearedEvent(markus.n.Key, u1))
	again := e.notifier.next(t)
	if again.service != "mobile_app_markus" || again.n.Key != markus.n.Key || nonceOf(t, again) != nonceOf(t, markus) || again.n.Body != markus.n.Body {
		t.Errorf("sent again = %+v", again)
	}
	e.svc.Dismissed(clearedEvent(markus.n.Key, u1)) // a second time: not again
	e.notifier.quiet(t, 100*time.Millisecond)

	e.svc.Dismissed(clearedEvent(markus.n.Key, u2))
	if anna := e.notifier.next(t); anna.service != "mobile_app_anna" {
		t.Errorf("sent again to %s", anna.service)
	}
	e.svc.Answered(event("HM_APPROVE_"+nonceOf(t, markus), u1))
	if a := wait(t, ch); a.res.Outcome != OutcomeApproved {
		t.Errorf("outcome = %v", a.res.Outcome)
	}
}

// Never after the request ended, also when it ends during the wait (the button press
// itself clears the notification); never for foreign tags or people who did not get it.
func TestClearedNotificationIsNotSentAgain(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.svc.cfg.ResendDelay = 50 * time.Millisecond
	ch := e.ask(request())
	first, _ := e.notifier.next(t), e.notifier.next(t)
	tag := first.n.Key

	for _, ev := range []platform.Dismissal{
		clearedEvent("hm_request_unknown", u1),
		clearedEvent("other_tag", u1),
		clearedEvent(tag, u3), // an approver who was not asked
		clearedEvent(tag, ""),
		{User: u1, Key: tag}, // from no adapter the request went out over
	} {
		e.svc.Dismissed(ev)
	}
	e.notifier.quiet(t, 150*time.Millisecond)

	e.svc.Dismissed(clearedEvent(tag, u1))
	e.svc.Answered(event("HM_DENY_"+nonceOf(t, first), u1)) // answered during the wait
	wait(t, ch)
	e.notifier.quiet(t, 150*time.Millisecond)
	e.svc.Dismissed(clearedEvent(tag, u2)) // after the end
	e.notifier.quiet(t, 150*time.Millisecond)
}

// A tap target Home Assistant would refuse (an http public URL) is left out; the request
// still reaches everyone.
func TestInvalidTapTargetNeverStopsTheRequest(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.svc.cfg.TapTarget = func(string) string { return "http://localhost:8765/ui/#/audit/requests" }
	e.ask(request())
	for range 2 {
		if s := e.notifier.next(t); s.n.Link != "" || len(s.n.Choices) != 2 {
			t.Errorf("sent to %s: url %q", s.service, s.n.Link)
		}
	}
}

// A report while the request is still being delivered does not use up the one time.
func TestClearedDuringTheDeliveryIsNotCounted(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.svc.cfg.ResendDelay = 10 * time.Millisecond
	tag := func() string {
		e.svc.mu.Lock()
		defer e.svc.mu.Unlock()
		for _, p := range e.svc.pending {
			return p.tag
		}
		return ""
	}
	var once sync.Once
	e.notifier.before = func(service string) {
		if service == "mobile_app_markus" {
			once.Do(func() { e.svc.Dismissed(clearedEvent(tag(), u1)) })
		}
	}
	e.ask(request())
	first, _ := e.notifier.next(t), e.notifier.next(t)
	e.notifier.quiet(t, 100*time.Millisecond) // the early report sent nothing
	e.svc.Dismissed(clearedEvent(first.n.Key, u1))
	if again := e.notifier.next(t); again.service != "mobile_app_markus" {
		t.Errorf("sent again to %s", again.service)
	}
}

// The request ends while it is sent again: what was sent is removed again.
func TestResendRemovedWhenTheRequestEndsMeanwhile(t *testing.T) {
	e := newEnv(t, time.Minute)
	e.svc.cfg.ResendDelay = 10 * time.Millisecond
	clearer := &fakeClearer{}
	e.svc.cfg.Clearer = clearer
	ch := e.ask(request())
	first, second := e.notifier.next(t), e.notifier.next(t)
	markus := first
	if second.service == "mobile_app_markus" {
		markus = second
	}
	var once sync.Once
	e.notifier.before = func(service string) {
		once.Do(func() { e.svc.Answered(event("HM_APPROVE_"+nonceOf(t, markus), u1)) })
	}
	e.svc.Dismissed(clearedEvent(markus.n.Key, u1))
	wait(t, ch)
	waitFor(t, func() bool {
		n := 0
		for _, c := range clearer.list() {
			if c.service == "mobile_app_markus" && c.tag == markus.n.Key {
				n++
			}
		}
		return n >= 2 // by the end of the request, and after the late resend
	})
}

func waitFor(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(testwait.Long)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatal("condition not met")
		}
		time.Sleep(5 * time.Millisecond)
	}
}

// Issue #46: a read is asked for in words of its own, without the state.
func TestReadRequestText(t *testing.T) {
	req := request()
	req.Action, req.State = "read", "locked"
	for lang, want := range map[i18n.Lang]string{
		i18n.EN: "Voice assistant wants to read the state of “Front door”.",
		i18n.DE: "Voice assistant möchte den Zustand von „Front door“ lesen.",
	} {
		if n := buildRequest(lang, req, "00112233445566778899aabbccddeeff"); !strings.HasPrefix(n.Body, want+"\n") || strings.Contains(n.Body, "locked") {
			t.Errorf("%s: %q", lang, n.Body)
		}
	}
}
