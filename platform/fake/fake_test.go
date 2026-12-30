// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

var started = time.Date(2026, 12, 22, 10, 0, 0, 0, time.UTC)

func base() platform.Snapshot {
	return platform.Snapshot{Rev: 3, Started: started,
		Areas:     []platform.Area{{ID: "kitchen", Name: "Kitchen"}},
		Resources: []platform.Resource{{ID: "light.a", Identity: "r1", Name: "A", Category: "light", Areas: []string{"kitchen"}}}}
}

// recorder is a host that keeps every message and answers with ack.
type recorder struct {
	mu   sync.Mutex
	got  []any
	ack  platform.Ack
	seen chan struct{}
}

func newRecorder() *recorder { return &recorder{seen: make(chan struct{}, 100)} }

func (r *recorder) keep(m any) platform.Ack {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.got = append(r.got, m)
	r.seen <- struct{}{}
	return r.ack
}
func (r *recorder) Status(s platform.Status)                   { r.keep(s) }
func (r *recorder) Directory(s platform.Snapshot) platform.Ack { return r.keep(s) }
func (r *recorder) Changed(u platform.Update) platform.Ack     { return r.keep(u) }
func (r *recorder) States(u platform.StateUpdate) platform.Ack { return r.keep(u) }

func (r *recorder) Home(h platform.Home)           { r.keep(h) }
func (r *recorder) Account(a platform.Account)     { r.keep(a) }
func (r *recorder) ChannelsChanged()               { r.keep("channels") }
func (r *recorder) Answered(a platform.Answer)     { r.keep(a) }
func (r *recorder) Dismissed(d platform.Dismissal) { r.keep(d) }

func (r *recorder) messages() []any {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]any(nil), r.got...)
}

func TestAdapterSendsItsScriptInOrderAndKeepsTheAnswers(t *testing.T) {
	u := platform.Update{From: 3, To: 4, Started: started.Add(time.Second), Removed: []string{"light.a"}}
	su := platform.StateUpdate{States: []platform.State{{ID: "light.a", Available: true}}}
	a := &Adapter{Script: []Step{
		{Status: &platform.Status{Connected: true, Behind: 3}},
		{Snapshot: ptr(base())},
		{Update: &u},
		{States: &su},
	}}
	h := newRecorder()
	h.ack = platform.Ack{Rejected: []platform.Rejection{{ID: "x", Code: platform.RejectID}}}
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- a.Run(ctx, h) }()
	for range 4 {
		<-h.seen
	}
	cancel()
	if err := <-done; !errors.Is(err, context.Canceled) {
		t.Fatalf("Run = %v, want it to wait for the end of its context", err)
	}
	want := []any{platform.Status{Connected: true, Behind: 3}, base(), u, su}
	if got := h.messages(); !reflect.DeepEqual(got, want) {
		t.Errorf("messages\n%+v\nwant\n%+v", got, want)
	}
	if acks := a.Acks(); len(acks) != 3 || !reflect.DeepEqual(acks[0], h.ack) || !reflect.DeepEqual(acks[2], h.ack) {
		t.Errorf("acks = %+v", acks)
	}
}

func TestAStepWithNothingOrTwoMessagesIsAMistakeOfTheTest(t *testing.T) {
	for name, step := range map[string]Step{
		"nothing":              {},
		"two":                  {Status: &platform.Status{}, Snapshot: ptr(base())},
		"states and an update": {States: &platform.StateUpdate{}, Update: &platform.Update{}},
	} {
		a := &Adapter{Script: []Step{step}}
		if err := a.Run(t.Context(), newRecorder()); err == nil || !strings.Contains(err.Error(), "step 0") {
			t.Errorf("%s: Run = %v", name, err)
		}
	}
}

func TestAHangingAdapterSendsNothingUntilItsContextEnds(t *testing.T) {
	a := &Adapter{Hang: true, Script: []Step{{Snapshot: ptr(base())}}}
	h := newRecorder()
	ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
	defer cancel()
	if err := a.Run(ctx, h); !errors.Is(err, context.DeadlineExceeded) || len(h.messages()) != 0 {
		t.Fatalf("Run = %v with %d messages", err, len(h.messages()))
	}
}

// cancelling ends the run as soon as the first message arrives.
type cancelling struct {
	*recorder
	cancel context.CancelFunc
}

func (c cancelling) Status(s platform.Status) { c.recorder.Status(s); c.cancel() }

func TestRunStopsSendingWhenItsContextEnds(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	h := cancelling{newRecorder(), cancel}
	a := &Adapter{Script: []Step{{Status: &platform.Status{Connected: true}}, {Snapshot: ptr(base())}}}
	if err := a.Run(ctx, h); !errors.Is(err, context.Canceled) || len(h.messages()) != 1 {
		t.Fatalf("Run = %v with %d messages, want one", err, len(h.messages()))
	}
}

func TestHostileScripts(t *testing.T) {
	b := base()
	scripts := Hostile(b)
	for _, name := range []string{"gap", "twice", "swapped", "oversized", "garbage", "duplicate id", "duplicate identity", "no time", "step back", "identity changes"} {
		if len(scripts[name]) == 0 {
			t.Errorf("no script %q", name)
		}
	}
	known := vocab{"light": {"read", "turn_on"}}
	check := func(name string, ok func(err error, rejected []platform.Rejection) bool) {
		t.Helper()
		s := scripts[name][0].Snapshot
		_, rejected, err := platform.Check(*s, known)
		if !ok(err, rejected) {
			t.Errorf("%s: Check = %v, %v", name, rejected, err)
		}
	}
	check("oversized", func(err error, _ []platform.Rejection) bool { return errors.Is(err, platform.ErrTooLarge) })
	check("duplicate id", func(err error, _ []platform.Rejection) bool { return errors.Is(err, platform.ErrDuplicateID) })
	check("duplicate identity", func(err error, _ []platform.Rejection) bool { return errors.Is(err, platform.ErrDuplicateIdentity) })
	check("no time", func(err error, _ []platform.Rejection) bool { return errors.Is(err, platform.ErrNoTime) })
	check("garbage", func(err error, rejected []platform.Rejection) bool {
		codes := map[string]bool{}
		for _, r := range rejected {
			codes[r.Code] = true
		}
		return err == nil && len(rejected) == 5 && len(codes) == 5
	})
	apply := func(name string, i int, want error) {
		t.Helper()
		if _, err := platform.Apply(b, *scripts[name][i].Update); !errors.Is(err, want) {
			t.Errorf("%s: Apply = %v, want %v", name, err, want)
		}
	}
	revs := func(name string, i int, from, to uint64) {
		t.Helper()
		if u := scripts[name][i].Update; u.From != from || u.To != to {
			t.Errorf("%s step %d: %d => %d, want %d => %d", name, i, u.From, u.To, from, to)
		}
	}
	revs("gap", 1, b.Rev+1, b.Rev+2)
	revs("swapped", 1, b.Rev+1, b.Rev+2)
	revs("swapped", 2, b.Rev, b.Rev+1)
	revs("step back", 1, b.Rev, b.Rev)
	revs("identity changes", 1, b.Rev, b.Rev+1)
	// In the right order the swapped updates follow each other.
	sw := scripts["swapped"]
	if mid, err := platform.Apply(b, *sw[2].Update); err != nil {
		t.Errorf("swapped, last first: %v", err)
	} else if _, err := platform.Apply(mid, *sw[1].Update); err != nil {
		t.Errorf("swapped, then the other: %v", err)
	}
	if out, err := platform.Apply(b, *scripts["identity changes"][1].Update); err != nil || out.Resources[0].Identity != "r1-new" {
		t.Errorf("identity changes: %+v, %v", out.Resources, err)
	}
	apply("gap", 1, platform.ErrGap)
	apply("step back", 1, platform.ErrGap)
	apply("swapped", 1, platform.ErrGap)
	if s := scripts["twice"]; len(s) != 2 || !reflect.DeepEqual(s[0], s[1]) {
		t.Errorf("twice = %+v", s)
	}
	if s := scripts["identity changes"]; s[1].Update.Changed[0].ID != "light.a" || s[1].Update.Changed[0].Identity == "r1" {
		t.Errorf("identity changes = %+v", s[1].Update)
	}
}

func ptr[T any](v T) *T { return &v }
