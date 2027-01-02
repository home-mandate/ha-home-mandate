// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"runtime"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// unbounded is the guard of an adapter that does not end.
func unbounded() *guard { return newGuard(context.Background(), slog.New(slog.DiscardHandler)) }

// hangs is every part of an adapter that answers only when release is closed, whatever
// its context says.
type hangs struct{ release <-chan struct{} }

func (h hangs) Execute(context.Context, platform.Command) platform.Result {
	<-h.release
	return platform.Result{Outcome: platform.OutcomeDone}
}
func (h hangs) Persons(context.Context) ([]platform.Person, error) { <-h.release; return nil, nil }
func (h hangs) HouseholdPersons(context.Context) ([]platform.HouseholdPerson, error) {
	<-h.release
	return nil, nil
}
func (h hangs) Send(context.Context, platform.Channel, platform.Message) error {
	<-h.release
	return nil
}
func (h hangs) Clear(context.Context, platform.Channel, string) error { <-h.release; return nil }
func (h hangs) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	<-h.release
	return nil, nil
}
func (h hangs) CheckChannel(platform.Channel) error { return nil }
func (h hangs) Resolve(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
	<-h.release
	return nil, nil
}
func (h hangs) SignInURL(string) string { return "" }
func (h hangs) Complete(context.Context, string) (platform.Person, error) {
	<-h.release
	return platform.Person{}, nil
}

type hangingBoard struct{ hangs }

func (h hangingBoard) Ring(context.Context, string, platform.Message) error { <-h.release; return nil }
func (h hangingBoard) Clear(context.Context, string) error                  { <-h.release; return nil }
func (h hangingBoard) Leftovers(context.Context) ([]string, error)          { <-h.release; return nil, nil }

func hangingParts(release <-chan struct{}) platform.Parts {
	h := hangs{release}
	return platform.Parts{Executor: h, Identity: h, Notifier: h, Board: hangingBoard{h}, Channels: h,
		SignIn: func(string) (platform.SignIn, error) { return h, nil }}
}

// everyCall are the calls of the core into the parts, by name.
func everyCall(t *testing.T, p platform.Parts) map[string]func(context.Context) error {
	t.Helper()
	signIn, err := p.SignIn("/callback")
	if err != nil {
		t.Fatal(err)
	}
	ch := platform.Channel{}
	return map[string]func(context.Context) error{
		"execute": func(ctx context.Context) error {
			if r := p.Executor.Execute(ctx, platform.Command{}); r.Outcome != platform.OutcomeDone {
				return errors.New(string(r.Outcome) + ": " + r.Detail)
			}
			return nil
		},
		"persons":   func(ctx context.Context) error { _, err := p.Identity.Persons(ctx); return err },
		"household": func(ctx context.Context) error { _, err := p.Identity.HouseholdPersons(ctx); return err },
		"send":      func(ctx context.Context) error { return p.Notifier.Send(ctx, ch, platform.Message{}) },
		"clear":     func(ctx context.Context) error { return p.Notifier.Clear(ctx, ch, "k") },
		"ring":      func(ctx context.Context) error { return p.Board.Ring(ctx, "k", platform.Message{}) },
		"unring":    func(ctx context.Context) error { return p.Board.Clear(ctx, "k") },
		"leftovers": func(ctx context.Context) error { _, err := p.Board.Leftovers(ctx); return err },
		"channels":  func(ctx context.Context) error { _, err := p.Channels.Channels(ctx, nil); return err },
		"resolve":   func(ctx context.Context) error { _, err := p.Channels.Resolve(ctx, nil); return err },
		"sign in":   func(ctx context.Context) error { _, err := signIn.Complete(ctx, "c"); return err },
	}
}

// No call into an adapter that does not answer lasts longer than adapterGrace after its
// context, or the adapter, has ended.
func TestNoCallOutlastsAnAdapterThatHangs(t *testing.T) {
	for _, end := range []string{"the call", "the adapter"} {
		synctest.Test(t, func(t *testing.T) {
			release := make(chan struct{})
			for name := range everyCall(t, unbounded().parts(hangingParts(release))) {
				ctx, cancel := context.WithCancel(context.Background())
				gone, stop := context.WithCancel(context.Background())
				call := everyCall(t, newGuard(gone, slog.New(slog.DiscardHandler)).parts(hangingParts(release)))[name]
				if end == "the adapter" {
					time.AfterFunc(time.Minute, stop)
				} else {
					time.AfterFunc(time.Minute, cancel)
				}
				start := time.Now()
				err := call(ctx)
				took := time.Since(start)
				want := time.Minute + adapterGrace
				if err == nil || took != want {
					t.Errorf("%s, end of %s: %v after %v, want an error after %v", name, end, err, took, want)
				}
				cancel()
				stop()
			}
			close(release)
		})
	}
}

// An execution without an answer may have reached the platform: its outcome is unknown.
func TestAnExecutionWithoutAnAnswerIsUnknown(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		gone, stop := context.WithCancel(context.Background())
		p := newGuard(gone, slog.New(slog.DiscardHandler)).parts(hangingParts(release))
		time.AfterFunc(time.Minute, stop)
		if r := p.Executor.Execute(context.Background(), platform.Command{}); r.Outcome != platform.OutcomeUnknown {
			t.Errorf("result %+v", r)
		}
	})
}

// An adapter that keeps to the contract is not changed: its answers come through, also
// the one it gives because the call ended.
func TestAnswersOfTheAdapterComeThrough(t *testing.T) {
	released := make(chan struct{})
	close(released)
	for name, call := range everyCall(t, unbounded().parts(hangingParts(released))) {
		if err := call(t.Context()); err != nil {
			t.Errorf("%s: %v", name, err)
		}
	}
	synctest.Test(t, func(t *testing.T) {
		own := errors.New("ended")
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		_, err := within(ctx, unbounded(), "x", func(ctx context.Context) (int, error) {
			<-ctx.Done()
			time.Sleep(adapterGrace / 2)
			return 0, own
		})
		if !errors.Is(err, own) {
			t.Errorf("error %v, want the adapter's own", err)
		}
	})
}

// A panic of the adapter, whatever its value, is an error of the call it happened in, and so
// is a call that ended its goroutine.
func TestAPanicOfTheAdapterIsAnErrorOfTheCall(t *testing.T) {
	for name, v := range map[string]any{"text": "boom", "error": errors.New("boom"), "nil": nil} {
		if err := withinErr(t.Context(), unbounded(), "x", func(context.Context) error { panic(v) }); !errors.Is(err, errPanicked) {
			t.Errorf("panic of %s: error %v", name, err)
		}
	}
	if err := withinErr(t.Context(), unbounded(), "x", func(context.Context) error { runtime.Goexit(); return nil }); !errors.Is(err, errNoReturn) {
		t.Errorf("error %v", err)
	}
}

// fails is every part of an adapter that answers with err, or panics with it.
type fails struct {
	hangs
	err    error
	panics bool
}

func (f fails) fail() error {
	if f.panics {
		panic(f.err)
	}
	return f.err
}

func (f fails) Persons(context.Context) ([]platform.Person, error) { return nil, f.fail() }
func (f fails) HouseholdPersons(context.Context) ([]platform.HouseholdPerson, error) {
	return nil, f.fail()
}
func (f fails) Send(context.Context, platform.Channel, platform.Message) error { return f.fail() }
func (f fails) Clear(context.Context, platform.Channel, string) error          { return f.fail() }
func (f fails) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return nil, f.fail()
}
func (f fails) CheckChannel(platform.Channel) error { return f.fail() }
func (f fails) Resolve(context.Context, []platform.Channel) ([]platform.ChannelStatus, error) {
	return nil, f.fail()
}
func (f fails) Complete(context.Context, string) (platform.Person, error) {
	return platform.Person{}, f.fail()
}

type failingBoard struct{ fails }

func (f failingBoard) Ring(context.Context, string, platform.Message) error { return f.fail() }
func (f failingBoard) Clear(context.Context, string) error                  { return f.fail() }
func (f failingBoard) Leftovers(context.Context) ([]string, error)          { return nil, f.fail() }

// failingCalls are the calls of the core into parts that fail with err, except execute,
// whose answer is a result.
func failingCalls(t *testing.T, f fails) map[string]func(context.Context) error {
	t.Helper()
	return failingCallsOf(t, unbounded(), f)
}

func failingCallsOf(t *testing.T, g *guard, f fails) map[string]func(context.Context) error {
	t.Helper()
	parts := g.parts(platform.Parts{Executor: f, Identity: f, Notifier: f, Board: failingBoard{f}, Channels: f,
		SignIn: func(string) (platform.SignIn, error) { return f, nil }})
	calls := everyCall(t, parts)
	delete(calls, "execute")
	calls["check channel"] = func(context.Context) error { return parts.Channels.CheckChannel(platform.Channel{}) }
	calls["make a sign-in"] = func(context.Context) error {
		_, err := g.parts(platform.Parts{SignIn: func(string) (platform.SignIn, error) { return nil, f.fail() }}).SignIn("/c")
		return err
	}
	return calls
}

// hostile is an error text no log line may carry as it is.
const hostile = "no\n\u202ewire"

// Whoever logs an error of the adapter logs a clean and bounded text, and still finds the
// adapter's own error in it.
func TestErrorsOfTheAdapterAreFitForTheLog(t *testing.T) {
	own := fmt.Errorf("%s %s: %w", hostile, strings.Repeat("x", 500), platform.ErrUnreachableChannel)
	for name, call := range failingCalls(t, fails{err: own}) {
		err := call(t.Context())
		if !errors.Is(err, own) || !errors.Is(err, platform.ErrUnreachableChannel) {
			t.Fatalf("%s: %v is not the adapter's error", name, err)
		}
		if text := err.Error(); !strings.HasPrefix(text, "no wire xxx") || len([]rune(text)) > maxFailureShown {
			t.Errorf("%s: %q", name, text)
		}
	}
}

// So does whoever logs the error of a call that panicked; the stack is in the log once.
func TestAPanicOfTheAdapterIsFitForTheLog(t *testing.T) {
	var logs lockedBuffer
	g := newGuard(context.Background(), slog.New(slog.NewJSONHandler(&logs, nil)))
	calls := failingCallsOf(t, g, fails{err: errors.New(hostile), panics: true})
	for name, call := range calls {
		before := strings.Count(logs.String(), "\n")
		err := call(t.Context())
		if !errors.Is(err, errPanicked) || err.Error() != errPanicked.Error()+": no wire" {
			t.Errorf("%s: error %q", name, err)
		}
		lines := strings.Split(strings.TrimSpace(logs.String()), "\n")[before:]
		if len(lines) != 1 || !strings.Contains(lines[0], `"panic":"no wire"`) || !strings.Contains(lines[0], "fails.fail") {
			t.Errorf("%s: logged %q, want one line with the adapter's stack", name, lines)
		}
	}
}

// A command in whose execution the adapter panicked may have been sent.
func TestAPanicDuringACommandIsUnknown(t *testing.T) {
	p := unbounded().parts(platform.Parts{Executor: fake.HostileExecutors(nil)["panics"], Identity: fake.NewIdentity(nil, nil)})
	if r := p.Executor.Execute(t.Context(), platform.Command{}); r.Outcome != platform.OutcomeUnknown {
		t.Errorf("result %+v", r)
	}
}

// panicsAtOnce panics in every call that is answered at once and has no error.
type panicsAtOnce struct{ hangs }

func (panicsAtOnce) SignInURL(string) string                  { panic("boom") }
func (panicsAtOnce) RequestUser(*http.Request) (string, bool) { panic("boom") }

// Calls without an error let nobody in after a panic: no page, no user, no link.
func TestAPanicWithoutAnErrorIsTheClosedAnswer(t *testing.T) {
	p := unbounded().parts(platform.Parts{Executor: panicsAtOnce{}, Identity: panicsAtOnce{}, Frontend: panicsAtOnce{},
		SignIn: func(string) (platform.SignIn, error) { return panicsAtOnce{}, nil }, Page: func(string) string { panic("boom") }})
	signIn, err := p.SignIn("/c")
	if err != nil {
		t.Fatal(err)
	}
	if url := signIn.SignInURL("state"); url != "" {
		t.Errorf("sign-in page %q", url)
	}
	if link := p.Page(""); link != "" {
		t.Errorf("link %q", link)
	}
	if user, ok := p.Frontend.RequestUser(httptest.NewRequest(http.MethodGet, "/", nil)); user != "" || ok {
		t.Errorf("user %q, %v", user, ok)
	}
}

// Parts the platform does not have stay absent; a sign-in that cannot be made stays an
// error.
func TestAbsentPartsStayAbsent(t *testing.T) {
	p := unbounded().parts(platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil)})
	if p.Notifier != nil || p.Board != nil || p.Channels != nil || p.SignIn != nil || p.Frontend != nil || p.Page != nil {
		t.Errorf("parts %+v", p)
	}
	broken := errors.New("no")
	p = unbounded().parts(platform.Parts{SignIn: func(string) (platform.SignIn, error) { return nil, broken }})
	if s, err := p.SignIn("/c"); s != nil || !errors.Is(err, broken) {
		t.Errorf("sign-in %v, %v", s, err)
	}
	if err := (noNotifier{}).Send(t.Context(), platform.Channel{}, platform.Message{}); !errors.Is(err, platform.ErrUnreachableChannel) {
		t.Errorf("send without notifications: %v", err)
	}
	if err := (noNotifier{}).Clear(t.Context(), platform.Channel{}, "k"); err != nil {
		t.Errorf("clear without notifications: %v", err)
	}
}

// Once the adapter has ended no call is made any more, and a command counts as not sent.
func TestNoCallIsMadeOnceTheAdapterHasEnded(t *testing.T) {
	gone, stop := context.WithCancel(context.Background())
	calls := everyCall(t, newGuard(gone, slog.New(slog.DiscardHandler)).parts(hangingParts(nil)))
	stop()
	for name, call := range calls {
		err := call(t.Context())
		if name == "execute" {
			if err == nil || !strings.HasPrefix(err.Error(), string(platform.OutcomeNotSent)) {
				t.Errorf("execute: %v", err)
			}
		} else if !errors.Is(err, errAdapterGone) {
			t.Errorf("%s: %v", name, err)
		}
	}
}

// Calls left behind that hang are counted: above maxLeftBehind the adapter gets no more
// until some return, except those that take something away, which have a reserve. A
// command refused so was not sent.
func TestCallsLeftBehindAreCapped(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		release := make(chan struct{})
		calls := everyCall(t, newGuard(context.Background(), slog.New(slog.NewTextHandler(&logs, nil))).parts(hangingParts(release)))
		leave := func(name string, n int) {
			ended, cancel := context.WithCancel(context.Background())
			cancel()
			for range n {
				if err := calls[name](ended); !errors.Is(err, errAdapterGone) || errors.Is(err, errNotCalled) {
					t.Fatalf("%s: %v, want a call left behind", name, err)
				}
			}
		}
		leave("persons", maxLeftBehind)
		start := time.Now()
		for name, call := range calls {
			if name == "clear" || name == "unring" {
				continue
			}
			err := call(t.Context())
			if name == "execute" {
				if err == nil || !strings.HasPrefix(err.Error(), string(platform.OutcomeNotSent)) {
					t.Errorf("execute above the cap: %v", err)
				}
			} else if !errors.Is(err, errNotCalled) {
				t.Errorf("%s above the cap: %v", name, err)
			}
		}
		if took := time.Since(start); took != 0 {
			t.Errorf("refused after %v", took)
		}
		leave("clear", clearReserve-1)
		leave("unring", 1)
		if err := calls["clear"](t.Context()); !errors.Is(err, errNotCalled) {
			t.Errorf("clear above its reserve: %v", err)
		}
		if log := logs.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "leaves calls without an answer") {
			t.Errorf("log: %s", log)
		}
		close(release)
		synctest.Wait()
		for name, call := range calls {
			if err := call(t.Context()); err != nil {
				t.Errorf("%s once they returned: %v", name, err)
			}
		}
	})
}

// The log says that calls are refused once, also while some that were left behind return but
// too many are left; once enough returned, it says so again the next time.
func TestTheCapIsLoggedOnceUntilEnoughCallsReturned(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		g := newGuard(context.Background(), slog.New(slog.NewTextHandler(&logs, nil)))
		releases := make([]chan struct{}, 0, maxLeftBehind+2)
		leave := func(name string) {
			ended, cancel := context.WithCancel(t.Context())
			cancel()
			release := make(chan struct{})
			releases = append(releases, release)
			if err := withinErr(ended, g, name, func(context.Context) error { <-release; return nil }); !errors.Is(err, errAdapterGone) || errors.Is(err, errNotCalled) {
				t.Fatalf("%v, want a call left behind", err)
			}
		}
		give := func(n int) {
			for _, release := range releases[:n] {
				close(release)
			}
			releases = releases[n:]
			synctest.Wait()
		}
		refused := func(lines int) {
			t.Helper()
			if err := withinErr(t.Context(), g, "send", func(context.Context) error { return nil }); !errors.Is(err, errNotCalled) {
				t.Errorf("%v, want a refused call", err)
			}
			if n := strings.Count(logs.String(), "leaves calls without an answer"); n != lines {
				t.Errorf("%d lines, want %d: %s", n, lines, logs.String())
			}
		}
		for range maxLeftBehind {
			leave("send")
		}
		leave(callClear)
		leave(callClear)
		refused(1)
		give(2) // maxLeftBehind are left still
		refused(1)
		give(1)
		leave("send")
		refused(2)
		give(len(releases))
	})
}

// What becomes of a call left behind is in the log once, whatever the adapter says.
func TestTheEndOfACallLeftBehindIsLogged(t *testing.T) {
	for name, tc := range map[string]struct {
		end        func() error
		level, has string
	}{
		"an error":   {func() error { return errors.New("no\n\u202ewire" + strings.Repeat("x", 500)) }, "WARN", "no wire"},
		"a panic":    {func() error { panic("boom\u202e") }, "ERROR", "guard_test.go"},
		"no return":  {func() error { runtime.Goexit(); return nil }, "WARN", errNoReturn.Error()},
		"no failure": {func() error { return nil }, "", ""},
	} {
		t.Run(name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var logs lockedBuffer
				g := newGuard(context.Background(), slog.New(slog.NewJSONHandler(&logs, nil)))
				ctx, cancel := context.WithCancel(t.Context())
				cancel()
				release := make(chan struct{})
				if err := withinErr(ctx, g, "send", func(context.Context) error { <-release; return tc.end() }); !errors.Is(err, errAdapterGone) || logs.String() != "" {
					t.Fatalf("%v, log %s", err, logs.String())
				}
				close(release)
				synctest.Wait()
				log := logs.String()
				if tc.has == "" {
					if log != "" || g.left != 0 {
						t.Errorf("log: %s, %d left", log, g.left)
					}
					return
				}
				if strings.Count(log, "\n") != 1 || !strings.Contains(log, `"level":"`+tc.level+`"`) || !strings.Contains(log, `"call":"send"`) ||
					!strings.Contains(log, tc.has) || strings.Contains(log, "\u202e") || strings.Contains(log, strings.Repeat("x", maxFailureShown)) || g.left != 0 {
					t.Errorf("log: %s, %d left", log, g.left)
				}
			})
		})
	}
}

// A command answered after nobody waited any more is recorded as unknown; the log has what
// the adapter said.
func TestTheLateAnswerToACommandIsLogged(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var logs lockedBuffer
		e := fake.NewExecutor(platform.Result{Outcome: platform.OutcomeRefusedByPlatform})
		release := make(chan struct{})
		e.After = func(context.Context, platform.Command) { <-release }
		p := newGuard(context.Background(), slog.New(slog.NewTextHandler(&logs, nil))).parts(platform.Parts{Executor: e, Identity: fake.NewIdentity(nil, nil)})
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		if r := p.Executor.Execute(ctx, platform.Command{Deadline: time.Now().Add(time.Hour)}); r.Outcome != platform.OutcomeUnknown {
			t.Errorf("result %+v", r)
		}
		close(release)
		synctest.Wait()
		if log := logs.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "call=execute") || !strings.Contains(log, "the command was not done") {
			t.Errorf("log: %s", log)
		}
	})
}

// A panic that reaches the caller loses the adapter's stack on the way: the log has it.
func TestTheStackOfAPanicIsLogged(t *testing.T) {
	var logs lockedBuffer
	p := newGuard(context.Background(), slog.New(slog.NewTextHandler(&logs, nil))).parts(platform.Parts{Executor: panics{}, Identity: fake.NewIdentity(nil, nil)})
	r := platform.Dispatch(t.Context(), p.Executor, platform.Command{Deadline: time.Now().Add(time.Minute)})
	if r.Outcome != platform.OutcomeUnknown {
		t.Errorf("result %+v", r)
	}
	if log := logs.String(); strings.Count(log, "\n") != 1 || !strings.Contains(log, "panics.Execute") || !strings.Contains(log, "panic=boom") {
		t.Errorf("log: %s", log)
	}
}

type panics struct{}

func (panics) Execute(context.Context, platform.Command) platform.Result { panic("boom") }

// The cap counts the calls left behind, not those under way: a burst gets through and is
// left behind as a whole. After it the adapter gets no more calls, until enough returned.
func TestABurstOfCallsIsLeftBehindAsAWhole(t *testing.T) {
	const burst = 200
	synctest.Test(t, func(t *testing.T) {
		release := make(chan struct{})
		g := unbounded()
		persons := g.parts(hangingParts(release)).Identity.Persons
		ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
		defer cancel()
		errs := make(chan error, burst)
		for range burst {
			go func() { _, err := persons(ctx); errs <- err }()
		}
		for range burst {
			if err := <-errs; !errors.Is(err, errAdapterGone) || errors.Is(err, errNotCalled) {
				t.Fatalf("%v, want a call left behind", err)
			}
		}
		if g.left != burst {
			t.Errorf("%d left behind, want %d", g.left, burst)
		}
		for range 3 {
			if _, err := persons(t.Context()); !errors.Is(err, errNotCalled) {
				t.Errorf("after the burst: %v", err)
			}
		}
		close(release)
		synctest.Wait()
		if g.left != 0 || g.full {
			t.Errorf("%d left once all returned, full %v", g.left, g.full)
		}
		if _, err := persons(t.Context()); err != nil {
			t.Errorf("afterwards: %v", err)
		}
	})
}
