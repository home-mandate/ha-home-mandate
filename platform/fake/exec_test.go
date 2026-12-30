// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"fmt"
	"reflect"
	"runtime"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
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

func TestExecutorAnswersUnknownWhenCtxEndsAfterSending(t *testing.T) {
	for name, after := range map[string]func(cancel context.CancelFunc) func(context.Context, platform.Command){
		"ctx ends": func(cancel context.CancelFunc) func(context.Context, platform.Command) {
			return func(context.Context, platform.Command) { cancel() }
		},
		"deadline passes": func(context.CancelFunc) func(context.Context, platform.Command) {
			return func(_ context.Context, c platform.Command) { time.Sleep(time.Until(c.Deadline)) }
		},
	} {
		ctx, cancel := context.WithCancel(t.Context())
		e := NewExecutor(done("1"), done("2"))
		e.After = after(cancel)
		c := order("c")
		c.Deadline = time.Now().Add(20 * time.Millisecond)
		got := e.Execute(ctx, c)
		cancel()
		if got.Outcome != platform.OutcomeUnknown || len(e.Sent()) != 1 {
			t.Errorf("%s: result %+v, sent %d; want outcome unknown, 1", name, got, len(e.Sent()))
		}
		e.After = nil
		if next := e.Execute(t.Context(), order("next")); next != done("2") {
			t.Errorf("%s: next answer %+v, want the second of the script", name, next)
		}
	}
}

func TestExecutorAfterSeesTheCommandSent(t *testing.T) {
	e := NewExecutor()
	var seen platform.Command
	e.After = func(_ context.Context, c platform.Command) {
		seen = c
		c.Params["brightness"] = platform.Value{} // a hook that writes
	}
	if got := e.Execute(t.Context(), order("c")); got.Outcome != platform.OutcomeDone || seen.ID != "c" {
		t.Fatalf("result %+v, After saw %+v", got, seen)
	}
	if got := e.Sent()[0].Params["brightness"].Number; got != 40 {
		t.Errorf("After changed the record: brightness %v", got)
	}
}

func TestHostileExecutorsThroughDispatch(t *testing.T) {
	want := map[string]platform.Outcome{
		"panics":                  platform.OutcomeUnknown,
		"panics with an error":    platform.OutcomeUnknown,
		"panics with nil":         platform.OutcomeUnknown,
		"ends its goroutine":      platform.OutcomeUnknown,
		"hangs, then claims done": platform.OutcomeUnknown,
		"ignores ctx":             platform.OutcomeUnknown,
		"done after the deadline": platform.OutcomeUnknown,
		"changes the command":     platform.OutcomeDone,
		"keeps the params":        platform.OutcomeDone,
		"lies not_sent":           platform.OutcomeNotSent, // the contract cannot catch it
	}
	if hostile := HostileExecutors(nil); len(hostile) != len(want) {
		t.Fatalf("%d hostile executors, want %d", len(hostile), len(want))
	}
	for name := range want {
		for _, params := range []map[string]platform.Value{{"brightness": {Kind: platform.KindNumber, Number: 40}}, nil} {
			// In a bubble the clock stands still while an executor works, so the load of the
			// machine does not decide which side of the deadline an answer falls on.
			run := func(t *testing.T) {
				release := make(chan struct{})
				defer close(release)
				e := HostileExecutors(release)[name]
				c := order("c")
				c.Params = params
				c.Deadline = time.Now().Add(50 * time.Millisecond)
				before := cloneCommand(c)
				start := time.Now()
				got := platform.Dispatch(t.Context(), e, c)
				if time.Since(start) > 5*time.Second {
					t.Fatalf("Dispatch waited %v", time.Since(start))
				}
				// The caller reads its own command while a hostile adapter may still write to
				// its copy: -race finds it if Dispatch shares the parameters.
				for range keptWrites {
					_ = c.Params["brightness"]
				}
				if !reflect.DeepEqual(c, before) {
					t.Fatalf("the executor changed the caller's command: %+v", c)
				}
				if got.Outcome != want[name] || got.Detail == "" && got.Outcome == platform.OutcomeUnknown {
					t.Fatalf("result %+v, want %q with a detail", got, want[name])
				}
			}
			t.Run(fmt.Sprintf("%s, params %v", name, params), func(t *testing.T) { synctest.Test(t, run) })
		}
	}
}

func TestHostileExecutorsBehaveAsNamed(t *testing.T) {
	release := make(chan struct{})
	hostile := HostileExecutors(release)
	for name, want := range map[string]func(v any) bool{
		"panics":               func(v any) bool { s, ok := v.(string); return ok && s != "" },
		"panics with an error": func(v any) bool { err, ok := v.(error); return ok && err != nil },
		"panics with nil":      func(v any) bool { _, ok := v.(*runtime.PanicNilError); return ok },
	} {
		func() {
			defer func() {
				if v := recover(); !want(v) {
					t.Errorf("%s: panicked with %#v", name, v)
				}
			}()
			hostile[name].Execute(t.Context(), order("c"))
		}()
	}
	returned := make(chan bool, 1)
	go func() {
		ok := false
		defer func() { returned <- ok }()
		hostile["ends its goroutine"].Execute(t.Context(), order("c"))
		ok = true
	}()
	if <-returned {
		t.Error(`"ends its goroutine" returned`)
	}
	ctx, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
	defer cancel()
	if got := hostile["hangs, then claims done"].Execute(ctx, order("c")); ctx.Err() == nil || got.Outcome != platform.OutcomeDone {
		t.Errorf("hangs: %+v before ctx ended", got)
	}
	answer := make(chan platform.Result, 1)
	ended, stop := context.WithCancel(t.Context())
	stop()
	go func() { answer <- hostile["ignores ctx"].Execute(ended, order("c")) }()
	select {
	case got := <-answer:
		t.Errorf("ignores ctx: %+v before the release", got)
	case <-time.After(20 * time.Millisecond):
	}
	close(release)
	if got := <-answer; got.Outcome != platform.OutcomeDone {
		t.Errorf("ignores ctx: %+v after the release", got)
	}
	c := order("c")
	c.Deadline = time.Now().Add(20 * time.Millisecond)
	if got := hostile["done after the deadline"].Execute(t.Context(), c); time.Now().Before(c.Deadline) || got.Outcome != platform.OutcomeDone {
		t.Errorf("late: %+v before the deadline", got)
	}
	liar := hostile["lies not_sent"].(*Executor)
	if got := liar.Execute(t.Context(), order("c")); got.Outcome != platform.OutcomeNotSent || len(liar.Sent()) != 1 {
		t.Errorf("lies not_sent: %+v, sent %d", got, len(liar.Sent()))
	}
}

func TestChangingAndKeepingHostilesWriteTheParams(t *testing.T) {
	c := order("c")
	if hostile := HostileExecutors(nil); hostile["changes the command"].Execute(t.Context(), c).Outcome != platform.OutcomeDone ||
		len(c.Params) != 1 || c.Params["brightness"].Number != 100 {
		t.Errorf("changes the command left %+v", c.Params)
	}
	c.Params = nil
	if got := changeCommand(t.Context(), c); got.Outcome != platform.OutcomeDone || c.Params != nil {
		t.Errorf("changes the command without params: %+v, %+v", got, c.Params)
	}
	for _, params := range []map[string]platform.Value{nil, {}} {
		c.Params = params
		if got := keepParams(t.Context(), c); got.Outcome != platform.OutcomeDone {
			t.Errorf("keeps the params: %+v", got)
		}
	}
}

func TestHostileResultsThroughInterpret(t *testing.T) {
	hostile := HostileResults()
	unknown := []string{"unknown outcome", "empty outcome", "outcome in capitals", "outcome not UTF-8"}
	cleaned := []string{"detail too long", "detail with newlines", "detail with escape", "detail not UTF-8",
		"detail with format characters", "detail cut inside a rune"}
	if len(hostile) != len(unknown)+len(cleaned)+1 {
		t.Fatalf("%d hostile results, want %d", len(hostile), len(unknown)+len(cleaned)+1)
	}
	for _, name := range unknown {
		r := hostile[name]
		got := platform.Interpret(r)
		if got.Outcome != platform.OutcomeUnknown || !strings.HasPrefix(got.Detail, `unknown outcome "`) || !clean(got.Detail) {
			t.Errorf("%s: %+v, want outcome unknown with the claim in the detail", name, got)
		}
	}
	for _, name := range cleaned {
		r := hostile[name]
		got := platform.Interpret(r)
		if got.Outcome != platform.OutcomeDone || got.Detail == r.Detail || !clean(got.Detail) {
			t.Errorf("%s: detail %q kept from %q", name, got.Detail, r.Detail)
		}
	}
	quotes := hostile["detail with quotes and equals"]
	if got := platform.Interpret(quotes); got != quotes {
		t.Errorf("quotes and equals: %+v, want them kept for a quoted attribute", got)
	}
}

// clean reports whether s is valid UTF-8 within platform.MaxDetailBytes without the
// characters the hostile results inject.
func clean(s string) bool {
	return len(s) <= platform.MaxDetailBytes && utf8.ValidString(s) && !strings.ContainsAny(s, "\n\r\x1b\u202e\u200b")
}
