// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// Tests of the answer channel when the world lies: several requests open at once, a nonce
// from before a restart, a notifier that claims a delivery it never made, and one that
// delivers the same notification twice.

const discarded = "approval answer discarded: unknown, expired or already answered"

// startAndCollect starts req and returns it with the nonce of its notifications; it reads
// the n notifications the request sends and checks that they all carry the same nonce.
func startAndCollect(t *testing.T, svc *Service, notifier *fakeNotifier, req Request, n int) (Pending, string) {
	t.Helper()
	p, err := svc.Start(context.Background(), req)
	if err != nil {
		t.Fatal(err)
	}
	nonce := nonceOf(t, notifier.next(t))
	for range n - 1 {
		if other := nonceOf(t, notifier.next(t)); other != nonce {
			t.Fatalf("one request, two nonces: %s and %s", nonce, other)
		}
	}
	return p, nonce
}

// stillOpen fails unless the request p is open and has no result.
func stillOpen(t *testing.T, svc *Service, p Pending) {
	t.Helper()
	if !svc.IsOpen(p.ID) {
		t.Errorf("request %s is no longer open", p.ID)
	}
	select {
	case res := <-p.Done:
		t.Errorf("request %s ended: %+v", p.ID, res)
	case <-time.After(testwait.Never):
	}
}

// result waits for the result of p.
func result(t *testing.T, p Pending) Result {
	t.Helper()
	select {
	case res := <-p.Done:
		return res
	case <-time.After(testwait.Long):
		t.Fatal("no result")
		return Result{}
	}
}

// Two requests are open at once: the answer to one, and a second press of its buttons,
// never ends or approves the other, whichever is answered first.
func TestAnAnswerToOneOfTwoOpenRequestsLeavesTheOtherOpen(t *testing.T) {
	for _, first := range []string{"first asked", "second asked"} {
		t.Run(first+" answered first", func(t *testing.T) {
			e := newEnv(t, time.Minute)
			reqA, reqB := request(), request()
			reqB.Device, reqB.Action = "Garage door", "open"
			pA, nA := startAndCollect(t, e.svc, e.notifier, reqA, 2)
			pB, nB := startAndCollect(t, e.svc, e.notifier, reqB, 2)
			if nA == nB || pA.ID == pB.ID {
				t.Fatalf("two requests share nonce or ID: %s/%s, %s/%s", nA, nB, pA.ID, pB.ID)
			}
			answered, other, nAnswered, nOther := pA, pB, nA, nB
			if first == "second asked" {
				answered, other, nAnswered, nOther = pB, pA, nB, nA
			}

			e.svc.HandleEvent(event("HM_APPROVE_"+nAnswered, u1))
			if res := result(t, answered); res.Outcome != OutcomeApproved || res.By != u1 || res.ID != answered.ID {
				t.Errorf("answered = %+v", res)
			}
			stillOpen(t, e.svc, other)

			// The buttons of the ended request again, by both approvers: the other stays open.
			e.svc.HandleEvent(event("HM_APPROVE_"+nAnswered, u2))
			e.svc.HandleEvent(event("HM_DENY_"+nAnswered, u1))
			stillOpen(t, e.svc, other)
			if open := e.svc.Open(); len(open) != 1 || open[0].ID != other.ID {
				t.Errorf("open = %+v", open)
			}

			e.svc.HandleEvent(event("HM_DENY_"+nOther, u2))
			if res := result(t, other); res.Outcome != OutcomeRejected || res.By != u2 || res.ID != other.ID {
				t.Errorf("other = %+v", res)
			}
			if open := e.svc.Open(); len(open) != 0 {
				t.Errorf("open at the end = %+v", open)
			}
		})
	}
}

// An approver of one request is no approver of another open at the same time: in the UI
// the answer is refused and the request stays open; on the phone, with the other
// request's nonce, it counts as an answer from anyone else (decision W8): that request
// ends as invalid_response, is never approved, and only its own approvers are warned.
// The request the person may answer is not touched and can still be approved by them.
func TestAnApproverOfOneRequestCannotAnswerAnother(t *testing.T) {
	e := newChannelEnv(t, time.Minute)
	e.put(t, Approver{UserID: u2, Devices: phones("mobile_app_anna"), UI: true})
	e.admins.put(u2, true)
	reqA, reqB := request(), request()
	reqA.Approvers = []string{u1, u2}
	reqB.Device, reqB.Approvers = "Garage door", []string{u1, u3}
	pA, nA := startAndCollect(t, e.svc, e.notifier, reqA, 2)
	pB, nB := startAndCollect(t, e.svc, e.notifier, reqB, 2)

	if _, err := e.svc.Answer(context.Background(), pB.ID, u2, true); !errors.Is(err, ErrNotApprover) {
		t.Errorf("u2 in the UI on a request of u1 and u3: %v", err)
	}
	if _, err := e.svc.Answer(context.Background(), pA.ID, u3, true); !errors.Is(err, ErrNotApprover) {
		t.Errorf("u3 in the UI on a request of u1 and u2: %v", err)
	}
	stillOpen(t, e.svc, pA)
	stillOpen(t, e.svc, pB)

	e.svc.HandleEvent(event("HM_APPROVE_"+nB, u2))
	if res := result(t, pB); res.Outcome != OutcomeInvalidResponse || res.By != u2 {
		t.Errorf("u2 on the phone on B = %+v", res)
	}
	warned := map[string]bool{}
	for range 2 {
		s := e.notifier.next(t)
		if len(s.n.Actions) != 0 {
			t.Errorf("a warning with buttons: %+v", s)
		}
		warned[s.service] = true
	}
	if !warned["mobile_app_markus"] || !warned["mobile_app_guest"] || warned["mobile_app_anna"] {
		t.Errorf("warned = %v", warned)
	}
	stillOpen(t, e.svc, pA)

	e.svc.HandleEvent(event("HM_APPROVE_"+nA, u2))
	if res := result(t, pA); res.Outcome != OutcomeApproved || res.By != u2 {
		t.Errorf("u2 on A = %+v", res)
	}
}

// A nonce lives only in the memory of the process that made it (SPEC-v0 section 11.1
// item 9): after a restart the old request is recorded as interrupted, and pressing its
// buttons is discarded and logged without the nonce; it approves nothing, neither the
// old request nor a new one the new process asked meanwhile.
func TestAnOldNonceAfterARestartIsDiscarded(t *testing.T) {
	je := newJournalEnv(t)
	ctx := context.Background()
	old, nonce := startAndCollect(t, je.svc, je.notifier, journaled(), 3)
	je.svc.StopAnswers() // the shutdown of the old process
	t.Cleanup(func() { je.svc.CancelAll() })

	// The new process: a new service on the same database, which first ends what the last
	// one left.
	var logs safeBuffer
	notifier := newFakeNotifier()
	svc := New(Config{Approvers: je.approvers, Notifier: notifier, Language: func() i18n.Lang { return i18n.EN }, MaxTimeout: time.Minute,
		Journal: je.journal, Clearer: je.clearer, Logger: slog.New(slog.NewTextHandler(&logs, nil)), Now: func() time.Time { return je.now }})
	if got, err := je.journal.Recover(ctx, je.log); err != nil || got != (Recovered{Interrupted: 1}) {
		t.Fatalf("Recover = %+v, %v", got, err)
	}

	svc.HandleEvent(event("HM_APPROVE_"+nonce, u1))
	svc.HandleEvent(event("HM_DENY_"+nonce, u2))
	if out := logs.String(); strings.Count(out, discarded) != 2 || strings.Contains(out, nonce) {
		t.Errorf("log:\n%s", out)
	}
	if open := svc.Open(); len(open) != 0 {
		t.Errorf("open after the restart = %+v", open)
	}
	select {
	case res := <-old.Done:
		t.Errorf("the old request got a result: %+v", res)
	case <-time.After(testwait.Never):
	}
	rows := je.rows(t)
	if len(rows) != 1 || rows[0].ID != old.ID || rows[0].State != stateEnded || rows[0].Outcome != OutcomeCancelled ||
		rows[0].Cause != audit.CauseInterrupted || rows[0].By != "" {
		t.Errorf("journal = %+v", rows)
	}
	entries := je.entries(t)
	if len(entries) != 1 || field(entries[0], "approval", "outcome") != OutcomeCancelled ||
		field(entries[0], "approval", "cause") != audit.CauseInterrupted || field(entries[0], "result", "status") != audit.StatusDenied {
		t.Errorf("audit entries = %v", entries)
	}

	// A new request in the new process: the old nonce does not answer it either.
	fresh, freshNonce := startAndCollect(t, svc, notifier, journaled(), 3)
	if freshNonce == nonce {
		t.Fatal("the new process reused the nonce")
	}
	svc.HandleEvent(event("HM_APPROVE_"+nonce, u1))
	stillOpen(t, svc, fresh)
	svc.HandleEvent(event("HM_APPROVE_"+freshNonce, u1))
	if res := result(t, fresh); res.Outcome != OutcomeApproved || res.By != u1 || res.ID != fresh.ID {
		t.Errorf("new request = %+v", res)
	}
	if n := strings.Count(logs.String(), discarded); n != 3 {
		t.Errorf("%d discarded answers logged, want 3", n)
	}
}

// silentNotifier says every notification was delivered and delivers none.
type silentNotifier struct {
	mu    sync.Mutex
	calls int
}

func (s *silentNotifier) Notify(context.Context, string, hass.Notification) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls++
	return nil
}

// A notifier that reports success but delivers nothing cannot be told apart from one
// that works: the request counts as reached and ends by its timeout, which denies. Nobody
// answered, so nobody is named, and nothing else ends it earlier.
func TestANotifierThatDeliversNothingEndsByTimeout(t *testing.T) {
	n := &silentNotifier{}
	svc, _ := newService(t, 100*time.Millisecond, n)
	start := time.Now()
	p, err := svc.Start(context.Background(), request())
	if err != nil {
		t.Fatalf("Start = %v", err)
	}
	open := svc.Open()
	if len(open) != 1 || len(open[0].Recipients) != 2 {
		t.Errorf("open = %+v", open)
	}
	res := result(t, p)
	if res.Outcome != OutcomeTimeout || res.By != "" || res.Via != "" || res.ID != p.ID || time.Since(start) < 100*time.Millisecond {
		t.Errorf("result = %+v after %v", res, time.Since(start))
	}
	n.mu.Lock()
	defer n.mu.Unlock()
	if n.calls != 2 {
		t.Errorf("%d deliveries tried, want 2", n.calls)
	}
}

// doubleNotifier delivers every notification twice, as a phone that shows it twice.
type doubleNotifier struct{ *fakeNotifier }

func (d doubleNotifier) Notify(ctx context.Context, service string, n hass.Notification) error {
	if err := d.fakeNotifier.Notify(ctx, service, n); err != nil {
		return err
	}
	return d.fakeNotifier.Notify(ctx, service, n)
}

// A notification that arrived twice carries one nonce: the same button pressed on both
// copies, at the same moment, counts once; the other press is discarded and logged, and
// a later press of the other button on the second copy changes nothing either.
func TestTheSameButtonPressedTwiceCountsOnce(t *testing.T) {
	inner := newFakeNotifier()
	svc, _ := newService(t, time.Minute, doubleNotifier{inner})
	var logs safeBuffer
	svc.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	for i := range 20 {
		p, nonce := startAndCollect(t, svc, inner, request(), 4)

		start := make(chan struct{})
		var wg sync.WaitGroup
		for range 2 {
			wg.Go(func() {
				<-start
				svc.HandleEvent(event("HM_APPROVE_"+nonce, u1))
			})
		}
		close(start)
		wg.Wait()
		if res := result(t, p); res.Outcome != OutcomeApproved || res.By != u1 {
			t.Fatalf("result = %+v", res)
		}
		svc.HandleEvent(event("HM_DENY_"+nonce, u1))
		select {
		case res := <-p.Done:
			t.Fatalf("a second result: %+v", res)
		case <-time.After(10 * time.Millisecond):
		}
		if n, want := strings.Count(logs.String(), discarded), 2*(i+1); n != want {
			t.Fatalf("%d discarded answers logged, want %d:\n%s", n, want, logs.String())
		}
		if open := svc.Open(); len(open) != 0 {
			t.Fatalf("open = %+v", open)
		}
	}
}
