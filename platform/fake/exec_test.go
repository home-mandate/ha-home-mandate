// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// order returns a valid command with the ID id, due in a minute.
func order(id string) platform.Command {
	return platform.Command{ID: id, Target: platform.Target{ID: "light.a", Identity: "r1", Category: "light"},
		Action: "set", Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}},
		Deadline: time.Now().Add(time.Minute)}
}

func done(detail string) platform.Result {
	return platform.Result{Outcome: platform.OutcomeDone, Detail: detail}
}

func TestExecutorAnswersInOrderAndRepeatsTheLast(t *testing.T) {
	e := NewExecutor(done("1"), platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "2"})
	var got []platform.Result
	for i := range 4 {
		got = append(got, e.Execute(t.Context(), order(fmt.Sprint(i))))
	}
	want := []platform.Result{done("1"), {Outcome: platform.OutcomeRefusedByPlatform, Detail: "2"},
		{Outcome: platform.OutcomeRefusedByPlatform, Detail: "2"}, {Outcome: platform.OutcomeRefusedByPlatform, Detail: "2"}}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("results %+v, want %+v", got, want)
	}
}

func TestExecutorWithoutAScriptAnswersDone(t *testing.T) {
	if got := NewExecutor().Execute(t.Context(), order("c")); got.Outcome != platform.OutcomeDone {
		t.Errorf("result %+v, want done", got)
	}
}

func TestExecutorRecordsCopiesOfWhatItGot(t *testing.T) {
	e := NewExecutor()
	c := order("c-1")
	var seen platform.Command
	e.Before = func(_ context.Context, c platform.Command) {
		seen = c
		if c.Params != nil {
			c.Params["brightness"] = platform.Value{Kind: platform.KindNumber, Number: 100} // a hook that writes
		}
	}
	e.Execute(t.Context(), c)
	want := order("c-1")
	want.Deadline = c.Deadline
	c.Params["extra"] = platform.Value{Kind: platform.KindBool} // the caller writes after the call
	if !reflect.DeepEqual(seen.Params, map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 100}}) || seen.ID != "c-1" {
		t.Errorf("Before got %+v", seen)
	}
	for name, list := range map[string][]platform.Command{"Commands": e.Commands(), "Sent": e.Sent()} {
		if len(list) != 1 || !reflect.DeepEqual(list[0], want) {
			t.Fatalf("%s = %+v, want %+v", name, list, want)
		}
		list[0].Params["brightness"] = platform.Value{} // the reader writes
	}
	if got := e.Commands()[0]; !reflect.DeepEqual(got, want) {
		t.Errorf("a reader changed the record: %+v", got)
	}
	nilParams := order("c-2")
	nilParams.Params = nil
	e.Execute(t.Context(), nilParams)
	if got := e.Commands()[1]; got.Params != nil {
		t.Errorf("nil params recorded as %#v", got.Params)
	}
}

func TestExecutorSendsNothingOnceCtxOrDeadlineEnded(t *testing.T) {
	soon := func() time.Time { return time.Now().Add(20 * time.Millisecond) }
	for _, tc := range []struct {
		name     string
		ended    bool      // ctx ended before the call
		deadline time.Time // zero: none
		before   func(ctx context.Context, stop context.CancelFunc, c platform.Command)
	}{
		{name: "ctx ended", ended: true, deadline: time.Now().Add(time.Minute)},
		{name: "deadline passed", deadline: time.Now().Add(-time.Second)},
		{name: "no deadline"},
		{name: "ctx ends in Before", deadline: time.Now().Add(time.Minute),
			before: func(_ context.Context, stop context.CancelFunc, _ platform.Command) { stop() }},
		{name: "deadline passes in Before", deadline: soon(),
			before: func(_ context.Context, _ context.CancelFunc, c platform.Command) { time.Sleep(time.Until(c.Deadline)) }},
		{name: "hangs until ctx ends", deadline: time.Now().Add(time.Minute),
			before: func(ctx context.Context, stop context.CancelFunc, _ platform.Command) {
				time.AfterFunc(20*time.Millisecond, stop)
				<-ctx.Done()
			}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx, stop := context.WithCancel(t.Context())
			defer stop()
			if tc.ended {
				stop()
			}
			e := NewExecutor(done("must not come"))
			if tc.before != nil {
				e.Before = func(ctx context.Context, c platform.Command) { tc.before(ctx, stop, c) }
			}
			c := order("c")
			c.Deadline = tc.deadline
			got := e.Execute(ctx, c)
			if got.Outcome != platform.OutcomeNotSent || len(e.Commands()) != 1 || len(e.Sent()) != 0 {
				t.Fatalf("result %+v, received %d, sent %d; want not_sent, 1, 0", got, len(e.Commands()), len(e.Sent()))
			}
			e.Before = nil
			if next := e.Execute(t.Context(), order("next")); next != done("must not come") {
				t.Fatalf("a command not sent used up the script: %+v", next)
			}
		})
	}
}

func TestExecutorIsSafeForConcurrentUse(t *testing.T) {
	const n = 64
	script := make([]platform.Result, n)
	for i := range script {
		script[i] = done(fmt.Sprint(i))
	}
	e := NewExecutor(script...)
	var wg sync.WaitGroup
	answers := make(chan string, n)
	for i := range n {
		wg.Go(func() { answers <- e.Execute(t.Context(), order(fmt.Sprint(i))).Detail })
		wg.Go(func() { _, _ = e.Commands(), e.Sent() })
	}
	wg.Wait()
	close(answers)
	seen := map[string]bool{}
	for a := range answers {
		if seen[a] {
			t.Fatalf("answer %q twice", a)
		}
		seen[a] = true
	}
	if len(seen) != n || len(e.Commands()) != n || len(e.Sent()) != n {
		t.Errorf("%d answers, %d received, %d sent; want %d each", len(seen), len(e.Commands()), len(e.Sent()), n)
	}
}

// execute calls e as the core in 3b will: with a copy of c, a context that ends at its
// deadline, a recovered panic and a late answer as outcome unknown (they may have sent
// it), and the answer read with Interpret.
func execute(e platform.Executor, c platform.Command) platform.Result {
	ctx, cancel := context.WithDeadline(context.Background(), c.Deadline)
	defer cancel()
	answer := make(chan platform.Result, 1)
	go func() {
		defer func() {
			if recover() != nil {
				answer <- platform.Result{Outcome: platform.OutcomeUnknown, Detail: "panic"}
			}
		}()
		answer <- e.Execute(ctx, cloneCommand(c))
	}()
	select {
	case r := <-answer:
		if !time.Now().Before(c.Deadline) {
			return platform.Result{Outcome: platform.OutcomeUnknown, Detail: "late"}
		}
		return platform.Interpret(r)
	case <-ctx.Done():
		return platform.Result{Outcome: platform.OutcomeUnknown, Detail: "no answer"}
	}
}

func TestHostileExecutorsThroughTheHarness(t *testing.T) {
	want := map[string]string{
		"panics":                  "panic",
		"hangs, then claims done": "",
		"done after the deadline": "",
		"changes the command":     "",
	}
	hostile := HostileExecutors()
	if len(hostile) != len(want) {
		t.Fatalf("%d hostile executors, want %d", len(hostile), len(want))
	}
	for name, e := range hostile {
		t.Run(name, func(t *testing.T) {
			c := order("c")
			c.Deadline = time.Now().Add(50 * time.Millisecond)
			before := cloneCommand(c)
			start := time.Now()
			got := execute(e, c)
			if time.Since(start) > 5*time.Second {
				t.Fatalf("the harness waited %v", time.Since(start))
			}
			if !reflect.DeepEqual(c, before) {
				t.Fatalf("the executor changed the caller's command: %+v", c)
			}
			if name == "changes the command" {
				if got.Outcome != platform.OutcomeDone {
					t.Fatalf("result %+v, want done", got)
				}
				return
			}
			if got.Outcome != platform.OutcomeUnknown || want[name] != "" && got.Detail != want[name] {
				t.Fatalf("result %+v, want outcome unknown", got)
			}
		})
	}
}

func TestHostileExecutorsBehaveAsNamed(t *testing.T) {
	hostile := HostileExecutors()
	func() {
		defer func() {
			if recover() == nil {
				t.Error(`"panics" did not panic`)
			}
		}()
		hostile["panics"].Execute(t.Context(), order("c"))
	}()
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := hostile["hangs, then claims done"].Execute(ctx, order("c")); ctx.Err() == nil || got.Outcome != platform.OutcomeDone {
		t.Errorf("hangs: %+v before ctx ended", got)
	}
	c := order("c")
	c.Deadline = time.Now().Add(20 * time.Millisecond)
	if got := hostile["done after the deadline"].Execute(t.Context(), c); time.Now().Before(c.Deadline) || got.Outcome != platform.OutcomeDone {
		t.Errorf("late: %+v before the deadline", got)
	}
	c = order("c")
	params := maps.Clone(c.Params)
	hostile["changes the command"].Execute(t.Context(), c)
	if reflect.DeepEqual(c.Params, params) {
		t.Error(`"changes the command" left the params as they were`)
	}
}

func TestHostileResultsThroughInterpret(t *testing.T) {
	hostile := HostileResults()
	for _, name := range []string{"unknown outcome", "empty outcome", "detail too long", "detail with newlines",
		"detail with escape", "detail not UTF-8", "detail with format characters", "detail cut inside a rune"} {
		r, ok := hostile[name]
		if !ok {
			t.Fatalf("no hostile result %q", name)
		}
		got := platform.Interpret(r)
		if !got.Outcome.Sent() && got.Outcome != r.Outcome {
			t.Errorf("%s: outcome %q from %q", name, got.Outcome, r.Outcome)
		}
		if name == "unknown outcome" || name == "empty outcome" {
			if got.Outcome != platform.OutcomeUnknown {
				t.Errorf("%s: outcome %q, want outcome_unknown", name, got.Outcome)
			}
			continue
		}
		if got.Detail == r.Detail || len(got.Detail) > platform.MaxDetailBytes || !utf8.ValidString(got.Detail) ||
			strings.ContainsAny(got.Detail, "\n\r\x1b\u202e") {
			t.Errorf("%s: detail %q kept from %q", name, got.Detail, r.Detail)
		}
	}
	if len(hostile) != 8 {
		t.Errorf("%d hostile results, want 8", len(hostile))
	}
}
