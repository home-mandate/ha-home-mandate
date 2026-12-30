// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"maps"
	"math"
	"reflect"
	"runtime"
	"testing"
	"testing/synctest"
	"time"
)

// executorFunc is a function as an Executor.
type executorFunc func(ctx context.Context, c Command) Result

func (f executorFunc) Execute(ctx context.Context, c Command) Result { return f(ctx, c) }

// due returns command() with a deadline after d from now.
func due(d time.Duration) Command {
	c := command()
	c.Deadline = time.Now().Add(d)
	return c
}

func TestDispatchHandsTheAdapterAPrivateCopy(t *testing.T) {
	c := due(time.Minute)
	c.Params["temperature"] = whole(math.Copysign(0, -1))
	c.Params["temperature_low"] = whole(-1)
	before := c
	before.Params = map[string]Value{"brightness": whole(40), "temperature": whole(math.Copysign(0, -1)), "temperature_low": whole(-1)}
	var got Command
	r := Dispatch(t.Context(), executorFunc(func(_ context.Context, c Command) Result {
		got = c
		got.Params = maps.Clone(c.Params)
		c.Params["brightness"] = whole(100)
		c.Params["extra"] = whole(1)
		return Result{Outcome: OutcomeDone}
	}), c)
	if r != (Result{Outcome: OutcomeDone}) {
		t.Fatalf("Dispatch = %+v", r)
	}
	if !reflect.DeepEqual(c, before) || math.Signbit(c.Params["temperature"].Number) != true {
		t.Fatalf("the caller's command changed: %+v", c)
	}
	if got.Params["brightness"] != whole(40) {
		t.Errorf("the adapter got brightness %+v, want 40", got.Params["brightness"])
	}
	if n := got.Params["temperature"].Number; n != 0 || math.Signbit(n) {
		t.Errorf("the adapter got %v, want 0 without a sign", n)
	}
	if got.Params["temperature_low"] != whole(-1) {
		t.Errorf("the adapter got %+v, want -1", got.Params["temperature_low"])
	}
	if got.ID != c.ID || got.Target != c.Target || got.Action != c.Action || !got.Deadline.Equal(c.Deadline) {
		t.Errorf("the adapter got %+v, want %+v", got, c)
	}
}

func TestDispatchKeepsNilParamsNil(t *testing.T) {
	c := due(time.Minute)
	c.Params = nil
	Dispatch(t.Context(), executorFunc(func(_ context.Context, c Command) Result {
		if c.Params != nil {
			t.Errorf("params %#v, want nil", c.Params)
		}
		return Result{Outcome: OutcomeDone}
	}), c)
}

func TestDispatchGivesTheAdapterTheDeadline(t *testing.T) {
	c := due(time.Minute)
	Dispatch(t.Context(), executorFunc(func(ctx context.Context, _ Command) Result {
		if d, ok := ctx.Deadline(); !ok || !d.Equal(c.Deadline) {
			t.Errorf("ctx deadline %v, %v; want %v", d, ok, c.Deadline)
		}
		return Result{Outcome: OutcomeDone}
	}), c)
}

func TestDispatchReadsTheAnswerWithInterpret(t *testing.T) {
	for _, r := range []Result{
		{Outcome: OutcomeRefusedByAdapter, Detail: "identity"},
		{Outcome: "maybe", Detail: "x"},
		{Outcome: OutcomeDone, Detail: "a\nb"},
	} {
		got := Dispatch(t.Context(), executorFunc(func(context.Context, Command) Result { return r }), due(time.Minute))
		if want := Interpret(r); got != want {
			t.Errorf("Dispatch of %+v = %+v, want %+v", r, got, want)
		}
	}
}

func TestDispatchSendsNothingOnceCtxOrDeadlineEnded(t *testing.T) {
	ended, cancel := context.WithCancel(t.Context())
	cancel()
	for name, tc := range map[string]struct {
		ctx context.Context
		c   Command
	}{
		"ctx ended":       {ended, due(time.Minute)},
		"deadline passed": {t.Context(), due(-time.Second)},
		"no deadline":     {t.Context(), Command{ID: "c"}},
	} {
		called := false
		got := Dispatch(tc.ctx, executorFunc(func(context.Context, Command) Result {
			called = true
			return Result{Outcome: OutcomeDone}
		}), tc.c)
		if called || got.Outcome != OutcomeNotSent || got.Detail != detailNotSent {
			t.Errorf("%s: called %v, result %+v; want not_sent without a call", name, called, got)
		}
	}
}

func TestDispatchCountsAnAdapterThatDoesNotReturnAsUnknown(t *testing.T) {
	for name, tc := range map[string]struct {
		execute func()
		detail  string
	}{
		"panic":           {func() { panic("boom") }, detailPanic},
		"panic of error":  {func() { panic(errors.New("boom")) }, detailPanic},
		"panic of nil":    {func() { panic(nil) }, detailPanic},
		"runtime.Goexit":  {runtime.Goexit, detailNoReturn},
		"runtime error":   {func() { _ = []int{}[len(t.Name())] }, detailPanic},
		"panic of struct": {func() { panic(struct{ a int }{1}) }, detailPanic},
	} {
		got := Dispatch(t.Context(), executorFunc(func(context.Context, Command) Result {
			tc.execute()
			return Result{Outcome: OutcomeNotSent}
		}), due(time.Minute))
		if got != (Result{Outcome: OutcomeUnknown, Detail: tc.detail}) {
			t.Errorf("%s: %+v, want outcome unknown, %q", name, got, tc.detail)
		}
	}
}

func TestDispatchDoesNotWaitBeyondTheDeadline(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	start := time.Now()
	got := Dispatch(t.Context(), executorFunc(func(context.Context, Command) Result {
		<-release // ignores ctx
		return Result{Outcome: OutcomeDone}
	}), due(20*time.Millisecond))
	if got != (Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}) || time.Since(start) > 5*time.Second {
		t.Fatalf("Dispatch = %+v after %v", got, time.Since(start))
	}
}

func TestDispatchDropsAnAnswerAfterCtxEnded(t *testing.T) {
	for name, cancelled := range map[string]bool{"deadline": false, "ctx cancelled": true} {
		ctx, cancel := context.WithCancel(t.Context())
		d := time.Minute
		if !cancelled {
			d = 20 * time.Millisecond
		}
		got := Dispatch(ctx, executorFunc(func(ctx context.Context, _ Command) Result {
			if cancelled {
				cancel()
			}
			<-ctx.Done()
			return Result{Outcome: OutcomeDone}
		}), due(d))
		cancel()
		if got != (Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}) {
			t.Errorf("%s: %+v, want outcome unknown", name, got)
		}
	}
}

// An adapter that learns of the end through ctx and answers that it sent nothing is
// believed, also when its answer comes right after the end (answerGrace): the command was
// not written. An answer that it may have been sent is not, then. The adapter answers as
// soon as it learns of the end, with no wait of its own: whether Dispatch takes the answer
// before or during the grace, it reads it as an answer after the end, so the outcome does
// not hang on the scheduler.
func TestDispatchTakesANotSentAnswerAtTheEnd(t *testing.T) {
	for name, tc := range map[string]struct {
		answer Result
		want   Result
	}{
		"not sent":                {Result{Outcome: OutcomeNotSent, Detail: "ctx"}, Result{Outcome: OutcomeNotSent, Detail: "ctx"}},
		"refused by the adapter":  {Result{Outcome: OutcomeRefusedByAdapter, Detail: "x\n"}, Interpret(Result{Outcome: OutcomeRefusedByAdapter, Detail: "x\n"})},
		"done":                    {Result{Outcome: OutcomeDone}, Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}},
		"refused by the platform": {Result{Outcome: OutcomeRefusedByPlatform}, Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}},
		"unknown outcome":         {Result{Outcome: "maybe"}, Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}},
	} {
		for _, cancelled := range []bool{false, true} {
			ctx, cancel := context.WithCancel(t.Context())
			d := time.Minute
			if !cancelled {
				d = 20 * time.Millisecond
			}
			got := Dispatch(ctx, executorFunc(func(ctx context.Context, _ Command) Result {
				if cancelled {
					cancel()
				}
				<-ctx.Done()
				return tc.answer
			}), due(d))
			cancel()
			if got != tc.want {
				t.Errorf("%s (cancelled %v): %+v, want %+v", name, cancelled, got, tc.want)
			}
		}
	}
}

// After the grace even "not sent" is unknown: the core does not wait longer for it. The
// adapter answers only once Dispatch has returned, so its answer cannot come within the
// grace however slow the machine is.
func TestDispatchWaitsNoLongerThanTheGrace(t *testing.T) {
	c := due(20 * time.Millisecond)
	release := make(chan struct{})
	defer close(release)
	got := Dispatch(t.Context(), executorFunc(func(ctx context.Context, _ Command) Result {
		<-ctx.Done()
		<-release
		return Result{Outcome: OutcomeNotSent}
	}), c)
	if got != (Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}) {
		t.Errorf("Dispatch = %+v", got)
	}
	if late := time.Since(c.Deadline); late < answerGrace || late > answerGrace+5*time.Second {
		t.Errorf("answered %v after the deadline, want the grace %v", late, answerGrace)
	}
}

// The deadline is a matter of the clock, not of the context's timer, which can fire late
// under load: at the very instant of the deadline the answer and the timer race.
func TestDispatchDropsAnAnswerAtTheDeadlineWhateverTheTimer(t *testing.T) {
	for range 200 {
		synctest.Test(t, func(t *testing.T) {
			e := executorFunc(func(_ context.Context, c Command) Result {
				time.Sleep(time.Until(c.Deadline))
				return Result{Outcome: OutcomeDone}
			})
			if got := Dispatch(t.Context(), e, due(time.Second)); got.Outcome != OutcomeUnknown || got.Detail != detailNoAnswer {
				t.Fatalf("an answer at the deadline: %+v, want unknown", got)
			}
		})
	}
}
