// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// An answer tapped while Home Assistant was away is lost. After the reconnect the request
// that is still open asks again, under its tag, with the same nonce: the answer then counts.
func TestOpenRequestAsksAgainAfterAReconnect(t *testing.T) {
	je := newJournalEnv(t)
	ch := je.ask(journaled())
	first := je.notifier.next(t)
	second := je.notifier.next(t)
	third := je.notifier.next(t)

	je.delivered(t, 3)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)

	got := map[string]sent{}
	for range 3 {
		s := je.notifier.next(t)
		got[s.service] = s
	}
	for _, before := range []sent{first, second, third} {
		s, ok := got[before.service]
		if !ok {
			t.Fatalf("%s not asked again: %v", before.service, got)
		}
		if s.n.Key != before.n.Key || !slices.Equal(s.n.Choices, before.n.Choices) {
			t.Errorf("%s: tag or buttons changed: %+v", before.service, s.n)
		}
		if !strings.HasSuffix(s.n.Body, "\n"+before.n.Body) {
			t.Errorf("%s: message = %q", before.service, s.n.Body)
		}
	}
	je.svc.Answered(event("HM_APPROVE_"+nonceOf(t, first), u1))
	if a := wait(t, ch); a.res.Outcome != OutcomeApproved {
		t.Errorf("answer after the reconnect = %s", a.res.Outcome)
	}
}

// The note is in the language of the person who gets it.
func TestAskingAgainUsesTheApproversLanguage(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	want := map[string]string{
		"mobile_app_markus": i18n.T(i18n.DE, i18n.ApprovalReconnected, nil),
		"mobile_app_anna":   i18n.T(i18n.EN, i18n.ApprovalReconnected, nil),
	}
	for range 3 {
		s := je.notifier.next(t)
		if note, ok := want[s.service]; ok && !strings.HasPrefix(s.n.Body, note+"\n") {
			t.Errorf("%s: message = %q", s.service, s.n.Body)
		}
	}
}

// What ended is not asked again, and a device that never had the request does not get it.
func TestOnlyOpenRequestsAskAgainOnDevicesThatHadThem(t *testing.T) {
	je := newJournalEnv(t)
	je.notifier.setFail("mobile_app_tablet", true)
	ch := je.ask(journaled())
	s := je.notifier.next(t)
	_ = je.notifier.next(t)
	je.notifier.setFail("mobile_app_tablet", false)

	je.delivered(t, 2)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	again := []string{je.notifier.next(t).service, je.notifier.next(t).service}
	if slices.Contains(again, "mobile_app_tablet") {
		t.Errorf("asked again on %v", again)
	}

	je.svc.Answered(event("HM_DENY_"+nonceOf(t, s), u1))
	wait(t, ch)
	je.svc.background.Wait()
	before := je.notifier.count()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if je.notifier.count() != before {
		t.Error("an ended request asked again")
	}
}

// A request ended during the gap could not be removed from the devices; its buttons would
// stay there and do nothing. The removal follows with the reconnect, once.
func TestRemovalMissedDuringTheGapFollowsWithTheReconnect(t *testing.T) {
	je := newJournalEnv(t)
	je.clearer.err = errors.New("disconnected")
	ch := je.ask(journaled())
	s := je.notifier.next(t)
	je.svc.Answered(event("HM_DENY_"+nonceOf(t, s), u1))
	wait(t, ch)
	je.svc.background.Wait()
	failed := len(je.clearer.list())

	je.clearer.mu.Lock()
	je.clearer.err = nil
	je.clearer.mu.Unlock()
	before := je.notifier.count()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if got := je.clearer.list()[failed:]; len(got) != failed {
		t.Errorf("after the reconnect cleared %+v, want %d", got, failed)
	}
	if je.notifier.count() != before {
		t.Error("an ended request asked again")
	}
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if got := len(je.clearer.list()); got != 2*failed {
		t.Errorf("cleared %d times, want %d", got, 2*failed)
	}
}

// Missed removals are bounded: an unreachable Home Assistant cannot grow the list for ever.
func TestMissedRemovalsAreBounded(t *testing.T) {
	je := newJournalEnv(t)
	for range maxMissedRemovals + 10 {
		je.svc.missedRemoval(removal{channel: phone("mobile_app_markus"), tag: "hm_request_x"})
	}
	je.svc.mu.Lock()
	defer je.svc.mu.Unlock()
	if len(je.svc.missed) != maxMissedRemovals {
		t.Errorf("kept %d", len(je.svc.missed))
	}
}

// An unsteady connection asks once per request, not once per reconnect.
func TestARequestAsksAgainOnce(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 3 {
		je.notifier.next(t)
	}
	before := je.notifier.count()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if je.notifier.count() != before {
		t.Error("asked again a second time")
	}
}

// A request made on the connection that just came back missed nothing: it does not ask
// again, and it still can after the next gap, when an answer may really be lost.
func TestARequestMadeAfterTheReconnectAsksAgainOnlyAfterTheNextGap(t *testing.T) {
	for name, up := range map[string]time.Duration{"before the request": -time.Second, "at the same time": 0} {
		t.Run("connected "+name, func(t *testing.T) {
			je := newJournalEnv(t)
			je.ask(journaled())
			for range 3 {
				je.notifier.next(t)
			}
			je.delivered(t, 3)
			before := je.notifier.count()
			je.svc.Reconnected(t.Context(), je.now.Add(up), true)
			if got := je.notifier.count() - before; got != 0 {
				t.Fatalf("a request made after the reconnect asked again %d times", got)
			}
			je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
			for range 3 {
				if s := je.notifier.next(t); !strings.Contains(s.n.Body, "\n") {
					t.Errorf("%s: no note after the next gap: %q", s.service, s.n.Body)
				}
			}
		})
	}
}

// After StopAnswers nothing asks again: the buttons would do nothing.
func TestNothingAsksAgainAfterAnswersStopped(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	before := je.notifier.count()
	je.svc.StopAnswers()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if je.notifier.count() != before {
		t.Error("asked again after StopAnswers")
	}
}

// Home Assistant takes connections before its integrations are up: right after a restart
// notify.mobile_app_… does not exist yet. A removal that fails then is tried again without
// waiting for another connection.
func TestRemovalIsRetriedWhileTheNotifyServiceIsNotThereYet(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = 5 * time.Millisecond
	je.clearer.err = errors.New("disconnected")
	ch := je.ask(journaled())
	s := je.notifier.next(t)
	je.svc.Answered(event("HM_DENY_"+nonceOf(t, s), u1))
	wait(t, ch)
	je.svc.background.Wait()

	before := len(je.clearer.list())
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	waitUntil(t, func() bool { return len(je.clearer.list()) > before+3 }, "the removal is tried again")

	je.clearer.mu.Lock()
	je.clearer.err = nil
	je.clearer.mu.Unlock()
	waitUntil(t, func() bool {
		je.svc.mu.Lock()
		defer je.svc.mu.Unlock()
		return len(je.svc.missed) == 0
	}, "the removal goes through")
}

// The same for asking again: the person must not lose the one time to a service that is not
// up yet.
func TestAskingAgainIsRetriedWhileTheNotifyServiceIsNotThereYet(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = 5 * time.Millisecond
	ch := je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.notifier.setFail(s.service, true)

	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 2 {
		if got := je.notifier.next(t); got.service == s.service {
			t.Fatalf("%s should have failed", s.service)
		}
	}
	je.notifier.setFail(s.service, false)
	again := je.notifier.next(t)
	if again.service != s.service || !strings.HasSuffix(again.n.Body, "\n"+s.n.Body) {
		t.Errorf("asked again = %+v", again)
	}
	je.svc.Answered(event("HM_APPROVE_"+nonceOf(t, again), u1))
	if a := wait(t, ch); a.res.Outcome != OutcomeApproved {
		t.Errorf("answer = %s", a.res.Outcome)
	}
}

// A request that ended while the retries run is not asked again.
func TestRetryDoesNotAskForAnEndedRequest(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = 20 * time.Millisecond
	ch := je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.notifier.setFail(s.service, true)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 2 {
		je.notifier.next(t)
	}
	je.svc.Answered(event("HM_DENY_"+nonceOf(t, s), u1))
	wait(t, ch)
	je.svc.background.Wait()
	je.notifier.setFail(s.service, false)
	before := je.notifier.count()
	time.Sleep(testwait.Never)
	if je.notifier.count() != before {
		t.Error("an ended request asked again")
	}
}

// delivered waits until the open requests have recorded n devices: a device gets its
// notification before that.
func (je *journalEnv) delivered(t *testing.T, n int) {
	t.Helper()
	waitUntil(t, func() bool {
		je.svc.mu.Lock()
		defer je.svc.mu.Unlock()
		got := 0
		for _, p := range je.svc.pending {
			got += len(p.delivered)
		}
		return got == n
	}, "the delivery is recorded")
}

func waitUntil(t *testing.T, ok func() bool, what string) {
	t.Helper()
	deadline := time.Now().Add(testwait.Long)
	for !ok() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(time.Millisecond)
	}
}

// A removal the adapter refuses because the channel does not reach its device (the phone
// is gone or another one has its service) is tried as long as any other, then given up
// with one log line rather than kept for every later connection.
func TestRemovalForAnUnreachableDeviceIsGivenUpWithOneLine(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = time.Millisecond
	je.clearer.err = fmt.Errorf("%w: missing", platform.ErrUnreachableChannel)
	ch := je.ask(journaled())
	devices := 3 // the request goes to three devices
	s := je.notifier.next(t)
	for range devices - 1 {
		je.notifier.next(t)
	}
	je.delivered(t, devices)
	je.svc.Answered(event("HM_DENY_"+nonceOf(t, s), u1))
	wait(t, ch)
	waitUntil(t, func() bool { return len(je.clearer.list()) == devices }, "the first removals fail")
	je.svc.background.Wait()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	waitUntil(t, func() bool { return strings.Count(je.logs.String(), "given up") == devices }, "the removals are given up")
	time.Sleep(20 * time.Millisecond) // no retry left to run
	if n := len(je.clearer.list()); n != devices*reconnectAttempts {
		t.Errorf("%d tries, want %d", n, devices*reconnectAttempts)
	}
	logs := je.logs.String()
	if n := strings.Count(logs, "not removed"); n != devices {
		t.Errorf("%d log lines for %d devices:\n%s", n, devices, logs)
	}
	before := len(je.clearer.list())
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	je.svc.background.Wait()
	if n := len(je.clearer.list()); n != before {
		t.Errorf("tried again after giving up: %d", n-before)
	}
}

// A clearing the adapter refuses because it could not check the phone (no connection, the
// registry not read, Home Assistant starting) uses up none of its tries: once the phone
// can be checked again the notification is removed.
func TestUncheckedRemovalKeepsItsTries(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = time.Hour // only the calls below try
	r := removal{channel: phone("mobile_app_one"), tag: "hm_request_1"}
	je.clearer.err = fmt.Errorf("%w: no connection", platform.ErrUncheckedChannel)
	je.svc.missedRemoval(r)
	for range reconnectAttempts + 2 {
		if !je.svc.catchUp(t.Context()) {
			t.Fatal("given up though never checked")
		}
	}
	if je.svc.missed[0].tries != 0 || strings.Contains(je.logs.String(), "given up") {
		t.Errorf("%d tries used:\n%s", je.svc.missed[0].tries, je.logs.String())
	}
	je.clearer.err = fmt.Errorf("%w: missing", platform.ErrUnreachableChannel)
	for i := range reconnectAttempts {
		if left := je.svc.catchUp(t.Context()); left != (i < reconnectAttempts-1) {
			t.Errorf("checked try %d: left %v", i+1, left)
		}
	}
}

// Home Assistant comes back while the first notification of a request is still being sent:
// nothing missed an answer yet, and the request keeps its one time for the next gap.
func TestARequestStillBeingSentKeepsItsOneTime(t *testing.T) {
	je := newJournalEnv(t)
	sending, release := make(chan struct{}), make(chan struct{})
	var first sync.Once
	je.notifier.before = func(string) {
		first.Do(func() {
			close(sending)
			<-release
		})
	}
	je.ask(journaled())
	<-sending
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if n := je.notifier.count(); n != 0 {
		t.Fatalf("asked again %d times before the first notification was sent", n)
	}
	close(release)
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 3 {
		if s := je.notifier.next(t); !strings.Contains(s.n.Body, "\n") {
			t.Errorf("%s: no note after the gap: %q", s.service, s.n.Body)
		}
	}
}

// A connection that reports no answers asks nobody again, as the answer would be lost like
// the first, but removes what it can; the next connection with answers asks.
func TestNothingAsksAgainWithoutAnswers(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	before := je.notifier.count()
	je.svc.missedRemoval(removal{channel: phone("mobile_app_markus"), tag: "hm_request_old"})
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), false)
	if got := je.notifier.count(); got != before {
		t.Fatalf("asked again %d times", got-before)
	}
	if n := len(je.clearer.list()); n != 1 {
		t.Errorf("%d removals, want 1", n)
	}
	je.svc.mu.Lock()
	kept := len(je.svc.unasked)
	je.svc.mu.Unlock()
	if kept != 0 { // a platform that never reports answers must not fill the list
		t.Errorf("%d asks kept", kept)
	}
	if !strings.Contains(je.logs.String(), "do not ask again") {
		t.Errorf("log %s", je.logs.String())
	}
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 3 {
		je.notifier.next(t)
	}
}

// What failed to ask again waits as well while a connection reports no answers, and is not
// tried over and over meanwhile.
func TestAFailedAskWaitsForAnswers(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = time.Hour // only the calls below try
	je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.notifier.setFail(s.service, true)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 2 {
		je.notifier.next(t)
	}
	je.notifier.setFail(s.service, false)
	before := je.notifier.count()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), false)
	if je.svc.catchUp(t.Context()) || je.notifier.count() != before {
		t.Errorf("tried without answers: %d sent", je.notifier.count()-before)
	}
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if again := je.notifier.next(t); again.service != s.service {
		t.Errorf("asked again on %s, want %s", again.service, s.service)
	}
}

// The connection drops and comes back while a retry of the one before is still sending:
// what that retry fails to send is tried on the new connection, not only after the next gap.
func TestARetryCutOffByAReconnectIsTakenOver(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = 5 * time.Millisecond
	je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	var hold atomic.Bool
	sending, release := make(chan struct{}, 1), make(chan struct{})
	je.notifier.before = func(service string) {
		if service == s.service && hold.CompareAndSwap(true, false) {
			sending <- struct{}{}
			<-release
		}
	}
	je.notifier.setFail(s.service, true)
	hold.Store(true)
	lost := make(chan struct{})
	go func() {
		je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
		close(lost)
	}()
	<-sending
	back := make(chan struct{})
	go func() {
		je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
		close(back)
	}()
	waitUntil(t, func() bool {
		je.svc.mu.Lock()
		defer je.svc.mu.Unlock()
		return je.svc.retryRun == 2
	}, "the new connection is there")
	time.Sleep(testwait.Never) // the new connection's look is over, unless it waits
	close(release)
	<-lost
	<-back
	je.notifier.setFail(s.service, false)
	deadline := time.After(testwait.Long)
	for {
		select {
		case got := <-je.notifier.ch:
			if got.service == s.service {
				return
			}
		case <-deadline:
			t.Fatal("the failed notification was not tried again")
		}
	}
}

// While one connection's look at the devices hangs, those of later connections wait for it,
// but only as long as their own connection lasts: an adapter that reconnects without end
// must not leave one waiting for each.
func TestALookDoesNotOutwaitItsConnection(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	sending, release := make(chan struct{}, 1), make(chan struct{})
	je.notifier.before = func(service string) {
		if service == s.service {
			sending <- struct{}{}
			<-release
		}
	}
	first := make(chan struct{})
	go func() {
		je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
		close(first)
	}()
	<-sending
	ctx, end := context.WithCancel(t.Context())
	later := make(chan struct{})
	go func() {
		je.svc.Reconnected(ctx, je.now.Add(time.Second), true)
		close(later)
	}()
	waitUntil(t, func() bool {
		je.svc.mu.Lock()
		defer je.svc.mu.Unlock()
		return je.svc.retryRun == 2
	}, "the later connection is there")
	end()
	select {
	case <-later:
	case <-time.After(testwait.Long):
		t.Error("the look waits though its connection has ended")
	}
	if !strings.Contains(je.logs.String(), "left to the next one") {
		t.Errorf("log = %s", je.logs.String())
	}
	close(release)
	<-first
	<-later
}

// After the connection is lost a retry of it asks nobody: the next connection may report
// no answers, and the request would have used up its one time. Once one reports them, it asks.
func TestARetryAsksNobodyBeforeTheNewConnectionIsKnown(t *testing.T) {
	je := newJournalEnv(t)
	je.svc.cfg.ReconnectRetry = time.Hour // only the calls below try
	je.ask(journaled())
	s := je.notifier.next(t)
	for range 2 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.notifier.setFail(s.service, true)
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	for range 2 {
		je.notifier.next(t)
	}
	je.notifier.setFail(s.service, false)
	before := je.notifier.count()
	je.svc.Disconnected()
	je.svc.catchUp(t.Context()) // the retry of the lost connection
	if got := je.notifier.count() - before; got != 0 {
		t.Fatalf("asked again %d times before the new connection was known", got)
	}
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), false)
	je.svc.Disconnected()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if again := je.notifier.next(t); again.service != s.service {
		t.Errorf("asked again on %s, want %s", again.service, s.service)
	}
}

// The connection is lost while several are being asked again: those not asked yet wait for
// the next one.
func TestALossWhileAskingAgainKeepsTheRest(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	var lost sync.Once
	je.notifier.before = func(string) { lost.Do(je.svc.Disconnected) }
	before := je.notifier.count()
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	first := je.notifier.count() - before
	if first == 0 || first == 3 {
		t.Fatalf("%d devices asked before the loss", first)
	}
	je.svc.Reconnected(t.Context(), je.now.Add(time.Second), true)
	if got := je.notifier.count() - before; got != 3 {
		t.Errorf("%d devices asked again, want each of 3 once", got)
	}
}

// A connection that ended already asks nobody, and its answers say nothing of the next one.
func TestAnEndedConnectionAsksNobody(t *testing.T) {
	je := newJournalEnv(t)
	je.ask(journaled())
	for range 3 {
		je.notifier.next(t)
	}
	je.delivered(t, 3)
	je.svc.Disconnected()
	ctx, end := context.WithCancel(t.Context())
	end()
	before := je.notifier.count()
	je.svc.Reconnected(ctx, je.now.Add(time.Second), true)
	je.svc.mu.Lock()
	deaf := je.svc.deaf
	je.svc.mu.Unlock()
	if je.notifier.count() != before || !deaf {
		t.Errorf("%d sent, deaf %v", je.notifier.count()-before, deaf)
	}
}
