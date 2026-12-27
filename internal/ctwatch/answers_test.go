// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// lastRequest keeps the last approval request with choices; it never blocks.
type lastRequest struct {
	mu sync.Mutex
	m  platform.Message
}

func (l *lastRequest) Send(_ context.Context, ch platform.Channel, m platform.Message) error {
	if err := errors.Join(platform.CheckChannel(ch), platform.CheckMessage(m)); err != nil {
		return err // the real adapter refuses it too
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	if len(m.Choices) > 0 {
		l.m = m
	}
	return nil
}

func (l *lastRequest) get() platform.Message {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.m
}

// FuzzAnswers: an adapter reports answers and dismissals with any adapter, user, choice
// and key, and the gateway hands each answer to the approvals and to the certificate
// monitoring, as it does with the buttons of Home Assistant. An approval request and a
// confirmation of an acknowledgement end only on the exact choice of their own nonce;
// the request is approved, and the certificate acknowledged, only by one who may answer,
// from a login of the sign-in source (S6-F4): both also go out over a second adapter,
// whose answers never count, whatever user they name; a dismissal ends nothing; nothing
// panics. In the
// inputs, NONCE stands for the request's nonce, CTNONCE for the confirmation's, and TAG
// for the request's key, so that the fuzzer reaches the paths behind them.
//
// Each fuzz worker keeps one harness and one approval service; an input meets the request
// and the confirmation still open, and what an input ended is opened anew for the next.
func FuzzAnswers(f *testing.F) {
	for _, seed := range []struct{ adapter, user, choice, key string }{
		{approval.LegacyAdapter, "anna", "HM_APPROVE_NONCE", ""},
		{approval.LegacyAdapter, "ben", "HM_DENY_NONCE", "TAG"},
		{approval.LegacyAdapter, "mallory", "HM_APPROVE_NONCE", "TAG"},
		{approval.LegacyAdapter, "", "HM_APPROVE_NONCE", "TAG"},
		{"openhab", "anna", "HM_APPROVE_NONCE", "TAG"},
		{"openhab", "ben", "HM_DENY_NONCE", ""},
		{"openhab", "anna", "HM_CT_NO_CTNONCE", ""},
		{"", "anna", "HM_APPROVE_NONCE", ""},
		{approval.LegacyAdapter, "anna", "HM_CT_YES_CTNONCE", "hm_ct_CTNONCE"},
		{approval.LegacyAdapter, "anna", "HM_CT_NO_CTNONCE", ""},
		{approval.LegacyAdapter, "ben", "HM_CT_YES_CTNONCE", ""},
		{approval.LegacyAdapter, "hm-service", "HM_CT_YES_CTNONCE", ""},
		{"openhab", "anna", "HM_CT_YES_CTNONCE", ""},
		{approval.LegacyAdapter, "", "HM_CT_YES_CTNONCE", ""},
		{approval.LegacyAdapter, "anna", "HM_CT_YES_CTNONCEx", ""},
		{approval.LegacyAdapter, "anna", "HM_APPROVE_00000000000000000000000000000000", ""},
		{approval.LegacyAdapter, "anna", "OPEN_GARAGE", "hm_request_"},
	} {
		f.Add(seed.adapter, seed.user, seed.choice, seed.key)
	}
	e := newAnswersEnv(f)
	f.Fuzz(func(t *testing.T, adapter, user, choice, key string) {
		e.open(t)
		choice, key = e.fill(choice), e.fill(key)
		before := e.counts(t)

		e.approvals.Dismissed(platform.Dismissal{Adapter: adapter, User: user, Key: key})
		e.h.w.Dismissed(platform.Dismissal{Adapter: adapter, User: user, Key: key})
		answer := platform.Answer{Adapter: adapter, User: user, Choice: choice}
		e.approvals.Answered(answer)
		e.h.w.Answered(answer)

		ours := adapter == approval.LegacyAdapter
		checkRequest(t, e.approvals, e.request, choice, e.nonce, ours && (user == "anna" || user == "ben"))
		e.acknowledged = checkConfirmation(t, e.h, choice, e.ctNonce, ours && user == "anna", before)
	})
}

// secondAdapter is an adapter that delivers too but is not the gateway's sign-in source.
const secondAdapter = "openhab"

// answersEnv is what one fuzz worker of FuzzAnswers keeps between inputs.
type answersEnv struct {
	h         *harness
	push      *lastRequest
	approvals *approval.Service
	certs     int // foreign certificates added so far

	request      approval.Pending // the open approval request
	nonce, tag   string
	ctNonce      string // the open confirmation's
	acknowledged bool   // the last input acknowledged the certificate
}

func newAnswersEnv(f *testing.F) *answersEnv {
	e := &answersEnv{h: newHarness(f), push: &lastRequest{}}
	// The approvers have devices of a second adapter too (S6-F4): the request and the
	// confirmation go out over it, but only answers of the sign-in source count.
	e.h.ha.alsoAdapter = secondAdapter
	for i := range e.h.appr.list {
		a := &e.h.appr.list[i]
		a.Devices = append(a.Devices, approval.Device{Channel: platform.Channel{Adapter: secondAdapter, Kind: platform.ChannelPush,
			Address: a.UserID + "@example"}, Critical: a.Devices[0].Critical})
	}
	// The resend after a dismissal waits a millisecond, so that no timer outlives an input.
	e.approvals = approval.New(approval.Config{Approvers: e.h.appr, Notifier: e.push, MaxTimeout: time.Hour,
		ResendDelay: time.Millisecond, ServiceUser: func() string { return "hm-service" }})
	f.Cleanup(func() {
		e.approvals.CancelAll()
		if !e.approvals.Drain(testwait.Long) {
			f.Error("approval requests still waiting at the end")
		}
	})
	return e
}

// open opens an approval request and a confirmation if the last input ended them.
func (e *answersEnv) open(t *testing.T) {
	t.Helper()
	e.h.logs.reset()
	if e.request.ID == "" || !e.approvals.IsOpen(e.request.ID) {
		req := approval.Request{ClientID: "hm-client:voice", Agent: "Voice", Device: "Front door", Action: "unlock",
			Approvers: []string{"anna", "ben"}, Timeout: time.Hour}
		p, err := e.approvals.Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		m := e.push.get()
		e.request, e.nonce, e.tag = p, strings.TrimPrefix(m.Choices[0].ID, "HM_APPROVE_"), m.Key
	}
	st, err := e.h.w.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) == 1 {
		return
	}
	if e.certs == 0 || e.acknowledged { // an acknowledged certificate is asked for no more
		e.certs++
		e.h.spotter.add(foreign(fmt.Sprintf("fuzz-%d", e.certs), t0, t0.Add(90*24*time.Hour)))
		e.h.round()
	}
	e.h.ha.takePushes()
	if _, err := e.h.w.RequestAck(context.Background(), digestOf(fmt.Sprintf("tbs-fuzz-%d", e.certs)), "anna"); err != nil {
		t.Fatal(err)
	}
	for _, s := range e.h.ha.takePushes() {
		if len(s.n.Choices) > 0 {
			e.ctNonce = strings.TrimPrefix(s.n.Choices[0].ID, actionYes)
		}
	}
	e.acknowledged = false
}

func (e *answersEnv) fill(s string) string {
	s = strings.ReplaceAll(s, "CTNONCE", e.ctNonce)
	return strings.ReplaceAll(strings.ReplaceAll(s, "NONCE", e.nonce), "TAG", e.tag)
}

// confirmationCounts are the removals, acknowledgements and changes before an input.
type confirmationCounts struct{ cleared, acks, changes int }

func (e *answersEnv) counts(t *testing.T) confirmationCounts {
	t.Helper()
	acks, err := e.h.store.Acks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	e.h.ha.mu.Lock()
	defer e.h.ha.mu.Unlock()
	return confirmationCounts{cleared: len(e.h.ha.cleared), acks: len(acks), changes: int(e.h.changes.Load())}
}

// checkRequest checks what the answer choice did to the approval request p: may tells
// whether its user may answer it.
func checkRequest(t *testing.T, approvals *approval.Service, p approval.Pending, choice, nonce string, may bool) {
	t.Helper()
	approve, deny := choice == "HM_APPROVE_"+nonce, choice == "HM_DENY_"+nonce
	if approvals.IsOpen(p.ID) {
		if approve || deny {
			t.Fatalf("the answer %q did not end the request", choice)
		}
		return
	}
	if !approve && !deny {
		t.Fatalf("the request ended on %q", choice)
	}
	var res approval.Result
	select {
	case res = <-p.Done:
	case <-time.After(testwait.Long):
		t.Fatal("no result")
	}
	want := approval.OutcomeInvalidResponse
	switch {
	case may && approve:
		want = approval.OutcomeApproved
	case may:
		want = approval.OutcomeRejected
	}
	if res.Outcome != want {
		t.Fatalf("outcome %q for %q, want %q", res.Outcome, choice, want)
	}
}

// checkConfirmation checks what the answer choice did to the confirmation: may tells
// whether its user may confirm it, before what was removed and acknowledged before. It
// reports whether the certificate was acknowledged.
func checkConfirmation(t *testing.T, h *harness, choice, nonce string, may bool, before confirmationCounts) bool {
	t.Helper()
	yes, no := choice == actionYes+nonce, choice == actionNo+nonce
	st, err := h.w.Status(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if len(st.Pending) == 1 {
		if yes || no {
			t.Fatalf("the answer %q did not end the confirmation", choice)
		}
		return false
	}
	if !yes && !no {
		t.Fatalf("the confirmation ended on %q", choice)
	}
	// The settling runs in the background and reports a change when it is done.
	waitFor(t, func() bool { return int(h.changes.Load()) > before.changes })
	h.ha.mu.Lock()
	cleared := len(h.ha.cleared)
	h.ha.mu.Unlock()
	acks, err := h.store.Acks(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	switch {
	case cleared == before.cleared:
		t.Fatalf("the notifications of the confirmation stayed after %q", choice)
	case may && yes && len(acks) != before.acks+1:
		t.Fatalf("not acknowledged on %q", choice)
	case !(may && yes) && len(acks) != before.acks:
		t.Fatalf("acknowledged on %q", choice)
	}
	return may && yes
}
