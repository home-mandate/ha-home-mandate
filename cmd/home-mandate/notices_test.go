// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// Notices about requests a restart ended are sent until one arrives (issue #302).

const (
	owedKey      = "hm_request_owed"
	notDelivered = "notice after a restart not delivered"
)

// owesNotice leaves in the journal of f what a process that ended with a request open on the
// owner's phone leaves, ended by the start.
func owesNotice(f *fakePlatform) {
	f.state.journal = approval.NewJournal(f.state.store.DB(), jsonLogger(f.logs)) // as serve makes it
	now := time.Now()
	err := f.state.journal.Open(f.t.Context(), approval.Opened{ID: strings.Repeat("1", 32), Tag: owedKey, Created: now, Expires: now.Add(time.Minute),
		Notified: []approval.Notified{{UserID: ownerID, Channel: ownersPhone, Lang: "en"}},
		Request: approval.Request{ClientID: "hm-client:voice", Agent: "Voice assistant", EntityID: "lock.front", Device: "Front door", Action: "unlock",
			Record: &approval.Record{ParamsDigest: "sha256:" + strings.Repeat("b", 64), Entry: audit.Entry{
				Agent:      &audit.Agent{ClientID: "hm-client:voice", DisplayName: "Voice assistant"},
				Request:    &audit.Request{Time: now, Timezone: "Europe/Berlin", Resource: audit.Resource{EntityID: "lock.front", Category: "lock"}, Action: "unlock"},
				Mandate:    &audit.Mandate{ID: "m-voice", Digest: "sha256:" + strings.Repeat("a", 64)},
				Evaluation: &audit.Evaluation{Decision: "ask", Reason: "rule", RuleID: ptr("r-locks"), ApprovalTimeout: "PT2M"}}}}})
	if err == nil {
		err = recoverApprovals(f.t.Context(), f.state.journal, f.state.log, jsonLogger(f.logs))
	}
	if err != nil {
		f.t.Fatal(err)
	}
}

// notices counts the notices delivered.
func (f *fakePlatform) notices() int {
	n := 0
	for _, d := range f.notifier.Sent() {
		if d.Message.Key == owedKey {
			n++
		}
	}
	return n
}

// owed tells whether the journal still owes the notice.
func (f *fakePlatform) owed() bool {
	f.t.Helper()
	var n int
	if err := f.state.store.DB().QueryRow(`SELECT count(*) FROM approval_journal WHERE notice <> ''`).Scan(&n); err != nil {
		f.t.Fatal(err)
	}
	return n > 0
}

// latePhone is the owner's phone whose service the platform does not have yet.
type latePhone struct{ there atomic.Bool }

func (p *latePhone) of(f *fakePlatform) {
	f.notifier.Fail = func(platform.Channel) error {
		if p.there.Load() {
			return nil
		}
		return fmt.Errorf("%w: no service", platform.ErrUnreachableChannel)
	}
	owesNotice(f)
}

func (f *fakePlatform) waitLog(msg string) {
	f.t.Helper()
	waitUntil(f.t, func() bool { return strings.Contains(f.logs.String(), msg) })
}

// The gateway connects while the platform is still starting: nothing is tried until it has
// told its directory, and a phone that is there only later gets the notice then, once and
// without a restart of the gateway.
func TestANoticeArrivesOnceThePhoneIsThere(t *testing.T) {
	t.Parallel()
	var phone latePhone
	f := newFakePlatform(t, phone.of)
	steps := fake.Connects(f.house(), berlin, hm)
	f.send(steps[:3]...) // the directory is not there yet
	f.send(fake.Step{Channels: true})
	time.Sleep(testwait.Never)
	if strings.Contains(f.logs.String(), notDelivered) {
		t.Errorf("tried while the platform was starting: %s", f.logs)
	}
	f.send(steps[3:]...)
	f.waitLog(notDelivered)
	phone.there.Store(true)
	f.send(fake.Step{Channels: true})
	waitUntil(t, func() bool { return f.notices() == 1 && !f.owed() })
	f.waitLog(`"msg":"approvers told about requests the restart ended","requests":1`)
	f.send(fake.Step{Channels: true})
	time.Sleep(phoneLookEvery + testwait.Never)
	if n := f.notices(); n != 1 {
		t.Errorf("%d notices, want 1", n)
	}
	if n := strings.Count(f.logs.String(), "approvers told"); n != 1 {
		t.Errorf("told %d times in the log: %s", n, f.logs)
	}
}

// A notice owed is tried again on the next connection, and once it arrived on none after it.
func TestANoticeOwedGoesOutOnTheNextConnection(t *testing.T) {
	t.Parallel()
	var phone latePhone
	f := newFakePlatform(t, phone.of)
	f.connects()
	f.waitLog(notDelivered)
	f.goes()
	phone.there.Store(true)
	f.connects()
	waitUntil(t, func() bool { return f.notices() == 1 && !f.owed() })
	f.goes()
	f.connects()
	time.Sleep(catalogPoll + testwait.Never)
	if n := f.notices(); n != 1 {
		t.Errorf("%d notices, want 1", n)
	}
}

// On a new connection the request still open asks again before the notice owed goes out,
// also if the phones change before the directory is back.
func TestAnOpenRequestAsksAgainBeforeTheNotices(t *testing.T) {
	t.Parallel()
	var closed atomic.Bool // the phone takes no notice, only questions
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.adapter.Offers.Notifier = noticeHook{f.notifier, func(context.Context) error {
			if closed.Load() {
				return fmt.Errorf("%w: no service", platform.ErrUnreachableChannel)
			}
			return nil
		}}
		closed.Store(true)
		owesNotice(f)
	})
	f.admit()
	f.connects()
	f.waitLog(notDelivered)
	f.asks("lock.front", "unlock")
	f.question(1)
	f.goes()
	closed.Store(false)
	steps := fake.Connects(f.house(), berlin, hm)
	f.send(steps[:3]...)
	f.send(fake.Step{Channels: true})
	time.Sleep(phoneLookEvery + testwait.Never)
	if n := f.notices(); n != 0 {
		t.Errorf("%d notices before the directory was back", n)
	}
	f.send(steps[3:]...)
	waitUntil(t, func() bool { return f.notices() == 1 })
	keys := []string{}
	for _, d := range f.notifier.Sent() {
		keys = append(keys, d.Message.Key)
	}
	if n := len(f.questions()); n != 2 || slices.Index(keys, owedKey) != len(keys)-1 {
		t.Errorf("%d questions, sent %v; want the notice last", n, keys)
	}
}

// noticeHook runs before for every notice; its error is the delivery's.
type noticeHook struct {
	*fake.Notifier
	before func(ctx context.Context) error
}

func (h noticeHook) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	if m.Key == owedKey {
		if err := h.before(ctx); err != nil {
			return err
		}
	}
	return h.Notifier.Send(ctx, ch, m)
}

// A stop during an attempt ends it: what did not arrive is owed still and no failure, what
// arrived is marked, and nothing uses the database afterwards.
func TestTheStopEndsTheAttemptAtANotice(t *testing.T) {
	for name, tc := range map[string]struct {
		arrives bool
	}{"not answered": {false}, "arrived": {true}} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			begun := make(chan struct{})
			f := newFakePlatform(t, func(f *fakePlatform) {
				f.adapter.Offers.Notifier = noticeHook{f.notifier, func(ctx context.Context) error {
					close(begun)
					<-ctx.Done()
					if tc.arrives {
						return nil
					}
					return ctx.Err()
				}}
				owesNotice(f)
			})
			f.connects()
			select {
			case <-begun:
			case <-time.After(testwait.Long):
				t.Fatal("not tried")
			}
			start := time.Now()
			f.stop()
			if code, took := f.ended(), time.Since(start); code != exitOK || took > shutdownTimeout {
				t.Errorf("exit code %d after %v", code, took)
			}
			if owed := f.owed(); owed == tc.arrives {
				t.Errorf("owed: %v", owed)
			}
			if strings.Contains(f.logs.String(), notDelivered) {
				t.Errorf("log: %s", f.logs)
			}
			f.quietStore()
		})
	}
}
