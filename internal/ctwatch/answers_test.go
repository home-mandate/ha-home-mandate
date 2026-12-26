// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"context"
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

func (l *lastRequest) Send(_ context.Context, _ platform.Channel, m platform.Message) error {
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
// from the adapter it went out over; a dismissal ends nothing; nothing panics. In the
// inputs, NONCE stands for the request's nonce, CTNONCE for the confirmation's, and TAG
// for the request's key, so that the fuzzer reaches the paths behind them.
func FuzzAnswers(f *testing.F) {
	for _, seed := range []struct{ adapter, user, choice, key string }{
		{approval.PushAdapter, "anna", "HM_APPROVE_NONCE", ""},
		{approval.PushAdapter, "ben", "HM_DENY_NONCE", "TAG"},
		{approval.PushAdapter, "mallory", "HM_APPROVE_NONCE", "TAG"},
		{approval.PushAdapter, "", "HM_APPROVE_NONCE", "TAG"},
		{"openhab", "anna", "HM_APPROVE_NONCE", "TAG"},
		{"", "anna", "HM_APPROVE_NONCE", ""},
		{approval.PushAdapter, "anna", "HM_CT_YES_CTNONCE", "hm_ct_CTNONCE"},
		{approval.PushAdapter, "anna", "HM_CT_NO_CTNONCE", ""},
		{approval.PushAdapter, "ben", "HM_CT_YES_CTNONCE", ""},
		{approval.PushAdapter, "hm-service", "HM_CT_YES_CTNONCE", ""},
		{"openhab", "anna", "HM_CT_YES_CTNONCE", ""},
		{approval.PushAdapter, "", "HM_CT_YES_CTNONCE", ""},
		{approval.PushAdapter, "anna", "HM_CT_YES_CTNONCEx", ""},
		{approval.PushAdapter, "anna", "HM_APPROVE_00000000000000000000000000000000", ""},
		{approval.PushAdapter, "anna", "OPEN_GARAGE", "hm_request_"},
	} {
		f.Add(seed.adapter, seed.user, seed.choice, seed.key)
	}
	f.Fuzz(func(t *testing.T, adapter, user, choice, key string) {
		h := newHarness(t)
		_, _ = ackFor(t, h)
		confirmation := h.ha.takePushes()[0].n
		ctNonce := strings.TrimPrefix(confirmation.Choices[0].ID, actionYes)

		push := &lastRequest{}
		approvals := approval.New(approval.Config{Approvers: h.appr, Notifier: push, MaxTimeout: time.Hour, ResendDelay: time.Hour,
			ServiceUser: func() string { return "hm-service" }})
		req := approval.Request{ClientID: "hm-client:voice", Agent: "Voice", Device: "Front door", Action: "unlock",
			Approvers: []string{"anna", "ben"}, Timeout: time.Hour}
		p, err := approvals.Start(context.Background(), req)
		if err != nil {
			t.Fatal(err)
		}
		request := push.get()
		nonce := strings.TrimPrefix(request.Choices[0].ID, "HM_APPROVE_")
		fill := func(s string) string {
			s = strings.ReplaceAll(s, "CTNONCE", ctNonce)
			return strings.ReplaceAll(strings.ReplaceAll(s, "NONCE", nonce), "TAG", request.Key)
		}
		choice, key = fill(choice), fill(key)

		approvals.Dismissed(platform.Dismissal{Adapter: adapter, User: user, Key: key})
		h.w.Dismissed(platform.Dismissal{Adapter: adapter, User: user, Key: key})
		answer := platform.Answer{Adapter: adapter, User: user, Choice: choice}
		approvals.Answered(answer)
		h.w.Answered(answer)

		ours := adapter == approval.PushAdapter
		checkRequest(t, approvals, p, choice, nonce, ours && (user == "anna" || user == "ben"))
		checkConfirmation(t, h, choice, ctNonce, ours && user == "anna")
	})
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
// whether its user may confirm it.
func checkConfirmation(t *testing.T, h *harness, choice, nonce string, may bool) {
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
		return
	}
	if !yes && !no {
		t.Fatalf("the confirmation ended on %q", choice)
	}
	if may && yes {
		waitFor(t, func() bool { acks, _ := h.store.Acks(context.Background()); return len(acks) == 1 })
		return
	}
	waitFor(t, func() bool { h.ha.mu.Lock(); defer h.ha.mu.Unlock(); return len(h.ha.cleared) == 1 })
	if acks, _ := h.store.Acks(context.Background()); len(acks) != 0 {
		t.Fatalf("acknowledged on %q", choice)
	}
}
