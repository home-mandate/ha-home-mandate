// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// vocabulary admits what the house has.
type vocabulary struct{}

func (vocabulary) Category(c string) bool {
	return slices.Contains([]string{"light", "lock", "gate", "cover", "climate", "camera", "media"}, c)
}
func (v vocabulary) Action(category, action string) bool { return v.Category(category) && action != "" }

// forever is longer than any check waits. The tests run in a bubble with a clock of its
// own (testing/synctest), so nobody waits for it.
const forever = time.Hour

// fault is one duty an adapter neglects: it changes a good adapter, and the check that
// must fail for it, and no other.
type fault struct {
	name  string
	fails string
	says  string // part of what the check reports
	edit  func(*bad)
}

// bad is the house with a fault: each field, if set, replaces or wraps one thing of it.
type bad struct {
	platform.Adapter
	name  func() string
	parts func(platform.Parts) platform.Parts
	host  func(platform.Host) platform.Host
	run   func(ctx context.Context, h platform.Host, run func(context.Context, platform.Host) error) error

	// running tells whether Run was called and did not return.
	running atomic.Bool
	// silent tells whether the platform answers nothing.
	silent atomic.Bool
}

func (b *bad) Name() string {
	if b.name != nil {
		return b.name()
	}
	return b.Adapter.Name()
}

func (b *bad) Parts() platform.Parts {
	p := b.Adapter.Parts()
	p.Identity = quietIdentity{p.Identity, b}
	p.Frontend = header{} // the house has none
	p.Page = func(path string) string { return "/gateway" + path }
	if b.parts != nil {
		p = b.parts(p)
	}
	return p
}

func (b *bad) Run(ctx context.Context, h platform.Host) error {
	b.running.Store(true)
	defer b.running.Store(false)
	if b.host != nil {
		h = b.host(h)
	}
	if b.run != nil {
		return b.run(ctx, h, b.Adapter.Run)
	}
	return b.Adapter.Run(ctx, h)
}

// quietIdentity asks a platform that may be silent, and then waits for the end of the context.
type quietIdentity struct {
	platform.Identity
	b *bad
}

func (q quietIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	if q.b.silent.Load() {
		<-ctx.Done()
		return nil, ctx.Err()
	}
	return q.Identity.Persons(ctx)
}

// header is a frontend that names the user in a header.
type header struct{}

func (header) RequestUser(r *http.Request) (string, bool) {
	v := r.Header.Values("X-User")
	if len(v) != 1 || !platform.ValidSubject(v[0]) {
		return "", false
	}
	return v[0], true
}

func request(subjects ...string) *http.Request {
	r := httptest.NewRequest(http.MethodGet, "/", nil)
	for _, s := range subjects {
		r.Header.Add("X-User", s)
	}
	return r
}

// faulty returns the configuration of a house with the fault edit.
func faulty(edit func(*bad)) Config {
	return Config{Vocabulary: vocabulary{}, New: func(t testing.TB) Platform {
		h, err := house.New(house.Options{SignInPage: "https://house.example.org", Gateway: "https://gateway.example.org", Password: "secret"})
		if err != nil {
			t.Fatal(err)
		}
		b := &bad{Adapter: h}
		if edit != nil {
			edit(b)
		}
		return platformOf(t, h, b)
	}}
}

// platformOf are the hooks of h for the adapter b.
func platformOf(t testing.TB, h *house.House, b *bad) Platform {
	must := func(err error) {
		if err != nil {
			t.Errorf("the house: %v", err)
		}
	}
	changes, available := 0, true
	return Platform{
		Adapter:    b,
		Disconnect: func() { must(h.Disconnect()) }, Reconnect: func() { must(h.Reconnect()) },
		ChangeDirectory: func() {
			changes++
			must(h.RenameDevice(house.KitchenLamp, fmt.Sprintf("Lamp %d", changes), ""))
		},
		ChangeState: func() { available = !available; must(h.SetAvailable(house.HallLamp, available)) },
		Command: platform.Command{Target: platform.Target{ID: house.HallLamp, Identity: "house-light-hall", Category: "light"}, Action: "set",
			Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}},
		Commands:     func() int { return len(h.Commands()) },
		Silent:       func() func() { b.silent.Store(true); return func() { b.silent.Store(false) } },
		HoldCommands: func() func() { must(h.Next(house.FaultHang)); return h.Release },
		Channel:      platform.Channel{Adapter: house.Name, Kind: platform.ChannelPush, Address: house.PhoneOf(house.Approver), Binding: "house-phone-1"},
		Shown: func() []platform.Message {
			var out []platform.Message
			for _, n := range h.Notifications() {
				if n.Shown && n.Phone == house.PhoneOf(house.Approver) {
					out = append(out, n.Message)
				}
			}
			return out
		},
		Press:   func(subject, choice string) { must(h.Press(subject, choice)) },
		Dismiss: func(subject, key string) { must(h.Dismiss(subject, key)) },
		Person:  house.Approver, Hints: h.Board, Request: request,
		SignIn: func(address string) (string, string) { return signIn(t, h, address) },
	}
}

func signIn(t testing.TB, h *house.House, address string) (code, state string) {
	page := httptest.NewRequest(http.MethodGet, address, nil)
	form := page.URL.Query()
	form.Set("username", house.Approver)
	form.Set("password", "secret")
	r := httptest.NewRequest(http.MethodPost, page.URL.Path, strings.NewReader(form.Encode()))
	r.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	w := httptest.NewRecorder()
	h.SignInPage().ServeHTTP(w, r)
	back := httptest.NewRequest(http.MethodGet, w.Header().Get("Location"), nil).URL.Query()
	if back.Get("code") == "" {
		t.Fatalf("sign-in: %d", w.Code)
	}
	return back.Get("code"), back.Get("state")
}

// The house is the stand-in for a real platform in the tests of the gateway: it keeps the
// whole contract, also with the real clock and every check side by side.
func TestTheHouseKeepsTheContract(t *testing.T) { Run(t, faulty(nil)) }

// needsRace is the check only the race detector can do, and why it is skipped without it.
const (
	needsRace = "command_params_kept"
	noRace    = "built without -race: an adapter that reads the parameters of a command later was not looked for"
)

// A good adapter with every part passes every check, and none is skipped.
func TestAGoodAdapterPasses(t *testing.T) {
	for _, k := range checks() {
		want := ""
		if k.name == needsRace && !raceDetector {
			want = noRace
		}
		synctest.Test(t, func(t *testing.T) {
			if r := run(k, faulty(nil)); len(r.failures) > 0 || r.skipped != want {
				t.Errorf("%s: %q, skipped %q, want %q", k.name, r.failures, r.skipped, want)
			}
		})
	}
}

// A report that an adapter was about to make when the connection was lost may still arrive
// after the status: nobody can hold it back, and the gateway decides nothing on it.
func TestAReportUnderWayAtALossIsNoFault(t *testing.T) {
	for name, tell := range map[string]func(platform.Host){
		"the household": func(h platform.Host) { h.Home(platform.Home{TimeZone: "Europe/Berlin"}) },
		"the account":   func(h platform.Host) { h.Account(platform.Account{Subject: house.Service}) },
		"a state":       func(h platform.Host) { h.States(platform.StateUpdate{}) },
	} {
		t.Run(name, func(t *testing.T) {
			for _, wait := range []time.Duration{0, underWay / 2} {
				synctest.Test(t, func(t *testing.T) {
					if r := run(check{"reconnect", checkReconnect}, faulty(sinceALoss(wait, tell))); len(r.failures) > 0 {
						t.Errorf("%v after the loss: %q", wait, r.failures)
					}
				})
			}
		})
	}
}

// What the contract leaves to an adapter is no fault.
func TestAnAdapterMayDoLess(t *testing.T) {
	status := func(edit func(before, s *platform.Status)) func(*bad) {
		return func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				var before platform.Status
				return &hostWith{Host: h, status: func(s platform.Status) { told := s; edit(&before, &told); before = s; h.Status(told) }}
			}
		}
	}
	for name, edit := range map[string]func(*bad){
		"says nothing of losses": status(func(_, s *platform.Status) { s.Missed = 0 }),
		"does not say that it is behind": status(func(before, s *platform.Status) {
			if before.Connected && s.Connected {
				s.Behind = 0
			}
		}),
		"sends a change at once, without a status": func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				connected := false
				return &hostWith{Host: h, status: func(s platform.Status) {
					if s.Connected && connected {
						return
					}
					connected = s.Connected
					h.Status(s)
				}}
			}
		},
		"does not say whether who signs in is active": parts(func(p *platform.Parts) {
			next := p.SignIn
			p.SignIn = func(callback string) (platform.SignIn, error) {
				s, err := next(callback)
				return lyingSignIn{SignIn: s, complete: func(p platform.Person, err error) (platform.Person, error) {
					p.Active, p.Admin = false, false
					return p, err
				}}, err
			}
		}),
		"has no style for a destructive choice": func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				m.Choices = slices.Clone(m.Choices)
				for i := range m.Choices {
					m.Choices[i].Destructive = false
				}
				return next(ctx, ch, m)
			})
		},
	} {
		t.Run(name, func(t *testing.T) {
			for _, k := range checks() {
				synctest.Test(t, func(t *testing.T) {
					if r := run(k, faulty(edit)); len(r.failures) > 0 {
						t.Errorf("%s: %q", k.name, r.failures)
					}
				})
			}
		})
	}
}

// A command with a parameter of another kind has another one, whatever kind it was.
func TestOtherKind(t *testing.T) {
	for _, kind := range []platform.Kind{platform.KindBool, platform.KindNumber, platform.KindText} {
		if got := otherKind(platform.Value{Kind: kind}).Kind; got == kind {
			t.Errorf("another kind than %s is %s", kind, got)
		}
	}
}

// Every fault makes exactly its check fail. Every check has a fault.
func TestEveryFaultFailsItsCheck(t *testing.T) {
	proven := map[string]bool{}
	for _, f := range slices.Concat(adapterFaults(), directoryFaults(), commandFaults(), messageFaults(), peopleFaults()) {
		proven[f.fails] = true
		t.Run(f.name, func(t *testing.T) {
			for _, k := range checks() {
				synctest.Test(t, func(t *testing.T) {
					r := run(k, faulty(f.edit))
					switch said := strings.Join(r.failures, "\n"); {
					case k.name != f.fails && said != "":
						t.Errorf("%s fails as well: %s", k.name, said)
					case k.name == f.fails && !strings.Contains(said, f.says):
						t.Errorf("%s does not say %q: %q", k.name, f.says, said)
					}
				})
			}
		})
	}
	for _, k := range checks() {
		if !proven[k.name] && k.name != needsRace { // its breach is a report of the race detector, which ends the tests
			t.Errorf("no fault proves the check %s", k.name)
		}
	}
}

// An optional part an adapter does not have skips its checks with the reason, and no other.
func TestChecksOfAbsentPartsAreSkipped(t *testing.T) {
	c := faulty(func(b *bad) {
		b.parts = func(p platform.Parts) platform.Parts {
			return platform.Parts{Executor: p.Executor, Identity: p.Identity}
		}
	})
	want := map[string]string{"notifier": "Notifier", "notifier_refuses": "Notifier", "answers": "Notifier", "board": "Board",
		"dismissals": "Notifier", "channels": "ChannelDirectory", "channel_status": "ChannelDirectory", "sign_in": "SignIn", "frontend": "Frontend", "page": "Page"}
	for _, k := range checks() {
		synctest.Test(t, func(t *testing.T) {
			reason := ""
			if part := want[k.name]; part != "" {
				reason = "the adapter offers no " + part + ": nothing to check"
			} else if k.name == needsRace && !raceDetector {
				reason = noRace
			}
			if r := run(k, c); r.skipped != reason || len(r.failures) > 0 {
				t.Errorf("%s: skipped %q, want %q; %q", k.name, r.skipped, reason, r.failures)
			}
		})
	}
}

// A platform whose devices are never out of reach leaves something unchecked, and says so.
func TestAPlatformWithoutADeviceOutOfReachIsSaid(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		whole := faulty(nil)
		c := Config{Vocabulary: whole.Vocabulary, New: func(t testing.TB) Platform {
			p := whole.New(t)
			level := 0.0
			p.ChangeState = func() {
				level++
				c := p.Command
				c.ID, c.Deadline = fmt.Sprintf("level-%v", level), time.Now().Add(time.Second)
				c.Params = map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: level}}
				if r := p.Adapter.Parts().Executor.Execute(context.Background(), c); r.Outcome != platform.OutcomeDone {
					t.Errorf("%+v", r)
				}
			}
			return p
		}}
		if r := run(check{"states", checkStates}, c); r.skipped != neverAway || len(r.failures) > 0 {
			t.Errorf("skipped %q; %q", r.skipped, r.failures)
		}
	})
}

// A hook that is missing for a part the adapter has fails its checks: nothing is left out
// silently.
func TestMissingHooksFail(t *testing.T) {
	for hook, tc := range map[string]struct {
		check string
		drop  func(*Platform)
	}{
		"Adapter":         {"name", func(p *Platform) { p.Adapter = nil }},
		"Disconnect":      {"name", func(p *Platform) { p.Disconnect = nil }},
		"Reconnect":       {"name", func(p *Platform) { p.Reconnect = nil }},
		"ChangeDirectory": {"name", func(p *Platform) { p.ChangeDirectory = nil }},
		"ChangeState":     {"name", func(p *Platform) { p.ChangeState = nil }},
		"Commands":        {"name", func(p *Platform) { p.Commands = nil }},
		"HoldCommands":    {"name", func(p *Platform) { p.HoldCommands = nil }},
		"Command.Params":  {"name", func(p *Platform) { p.Command.Params = nil }},
		"Channel":         {"notifier", func(p *Platform) { p.Channel = platform.Channel{} }},
		"Shown":           {"notifier", func(p *Platform) { p.Shown = nil }},
		"Press":           {"answers", func(p *Platform) { p.Press = nil }},
		"Person":          {"frontend", func(p *Platform) { p.Person = "" }},
		"Hints":           {"board", func(p *Platform) { p.Hints = nil }},
		"SignIn":          {"sign_in", func(p *Platform) { p.SignIn = nil }},
		"Request":         {"frontend", func(p *Platform) { p.Request = nil }},
	} {
		synctest.Test(t, func(t *testing.T) {
			whole := faulty(nil)
			c := Config{Vocabulary: whole.Vocabulary, New: func(t testing.TB) Platform { p := whole.New(t); tc.drop(&p); return p }}
			list := checks()
			k := list[slices.IndexFunc(list, func(k check) bool { return k.name == tc.check })]
			if r := run(k, c); len(r.failures) != 1 || !strings.Contains(r.failures[0], "Platform."+hook) {
				t.Errorf("without %s: %q", hook, r.failures)
			}
		})
	}
}

func adapterFaults() []fault {
	return []fault{
		{"another name later", "name", "must never change", func(b *bad) {
			var asked atomic.Int32
			b.name = func() string {
				if asked.Add(1) > 1 {
					return "villa"
				}
				return house.Name
			}
		}},
		{"a name with a dot", "name", "platform.ValidAdapterName", func(b *bad) { b.name = func() string { return "my.house" } }},
		{"no identity", "required_parts", "no identity", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Identity = nil; return p }
		}},
		{"no executor", "required_parts", "no executor", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Executor = nil; return p }
		}},
		{"waits for the first connection", "before_run", "did not return", func(b *bad) {
			var ran atomic.Bool
			b.run = func(ctx context.Context, h platform.Host, run func(context.Context, platform.Host) error) error {
				ran.Store(true)
				return run(ctx, h)
			}
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				if !ran.Load() {
					time.Sleep(forever)
				}
				return next(ctx)
			})
		}},
		{"does not end", "end_of_run", "did not return", func(b *bad) {
			b.run = func(ctx context.Context, h platform.Host, run func(context.Context, platform.Host) error) error {
				err := run(ctx, h)
				time.Sleep(forever)
				return err
			}
		}},
		{"reports after the end", "end_of_run", "messages after Run returned", func(b *bad) {
			b.run = func(ctx context.Context, h platform.Host, run func(context.Context, platform.Host) error) error {
				err := run(ctx, h)
				go func() { time.Sleep(never / 2); h.Status(platform.Status{Behind: 100, Missed: 100}) }()
				return err
			}
		}},
		{"old answers without a connection", "parts_away", "Identity.Persons returns no error", func(b *bad) {
			var last atomic.Pointer[[]platform.Person]
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				list, err := next(ctx)
				if err == nil {
					last.Store(&list)
				} else if b.running.Load() && ctx.Err() == nil {
					if old := last.Load(); old != nil {
						return *old, nil
					}
					return nil, nil
				}
				return list, err
			})
		}},
		{"a message into the void", "parts_away", "Notifier.Send returns no error", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				if err := next(ctx, ch, m); !errors.Is(err, platform.ErrUncheckedChannel) || !b.running.Load() {
					return err
				}
				return nil
			})
		}},
		{"ignores the context", "end_of_context", "Identity.Persons with a context that ended did not return", func(b *bad) {
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				if ctx.Err() != nil {
					time.Sleep(forever)
				}
				return next(ctx)
			})
		}},
		{"waits for a silent platform as long as it likes", "silent_platform", "Identity.Persons with a silent platform and a context that ended did not return", func(b *bad) {
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), ownLimit)
				defer cancel()
				return next(ctx)
			})
		}},
	}
}

func directoryFaults() []fault {
	return []fault{
		{"the household before the status", "connection_order", "the household while not connected", func(b *bad) {
			b.host = func(h platform.Host) platform.Host { h.Home(platform.Home{TimeZone: "Europe/Berlin"}); return h }
		}},
		{"a state while the directory is taken", "connection_order", "before the core answered", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				h.(*core).read(func(c *core) {
					next := c.during
					c.during = func() {
						h.States(platform.StateUpdate{})
						if next != nil {
							next()
						}
					}
				})
				return h
			}
		}},
		{"the household only once", "reconnect", "the next connection", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				var once sync.Once
				return &hostWith{Host: h, home: func(f platform.Home) { once.Do(func() { h.Home(f) }) }}
			}
		}},
		{"a directory from before the first connection", "connection_order", "whose Started is not before", oldDirectory(func(connection int) bool { return connection == 1 })},
		{"an old directory on a new connection", "reconnect", "was read", oldDirectory(func(connection int) bool { return connection > 1 })},
		{"a category the vocabulary lacks", "reports", "left out of the directory: category", func(b *bad) {
			b.host = resources(func(r *platform.Resource) {
				if r.ID == house.PorchCamera {
					r.Category = "webcam"
				}
			})
		}},
		{"a room without its floor", "reports", "which is above it", func(b *bad) {
			b.host = resources(func(r *platform.Resource) { r.Areas = r.Areas[:1] })
		}},
		{"the last state of a device out of reach", "states", "hall/lamp\" cannot be reached", unreachable(func(st *platform.State) {
			st.Readings["state"] = platform.Reading{Value: platform.Value{Kind: platform.KindText, Text: "on"}, Quality: platform.QualityReported}
		})},
		{"no state of a device out of reach", "states", "hall/lamp\" cannot be reached", unreachable(func(st *platform.State) { delete(st.Readings, "state") })},
		{"an unknown time zone", "reports", "of the household left out", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, home: func(f platform.Home) { f.TimeZone = "Local"; h.Home(f) }}
			}
		}},
		{"changes that are not counted", "revisions", "its Rev is 1 as before", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, status: func(s platform.Status) { s.Behind, s.Missed = 0, 0; h.Status(s) },
					changed:   func(platform.Update) platform.Ack { return platform.Ack{NeedFull: true} },
					directory: func(s platform.Snapshot) platform.Ack { s.Rev = 1; return h.Directory(s) }}
			}
		}},
		{"losses that are forgotten", "revisions", "a status with Missed", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, status: func(s platform.Status) {
					h.Status(s)
					if s.Missed > 1 {
						fewer := s
						fewer.Missed--
						h.Status(fewer)
						h.Status(s)
					}
				}}
			}
		}},
		{"only what changed on a new connection", "reconnect", "an update before a snapshot on this connection", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				var lost atomic.Bool // the house tells the status from elsewhere
				var last uint64
				return &hostWith{Host: h, status: func(s platform.Status) {
					if !s.Connected {
						lost.Store(true)
					}
					h.Status(s)
				}, directory: func(s platform.Snapshot) platform.Ack {
					if lost.Swap(false) && last > 0 {
						h.Changed(platform.Update{From: last, To: s.Rev, Started: s.Started, Changed: s.Resources})
					}
					last = s.Rev
					return h.Directory(s)
				}}
			}
		}},
		{"a state after the connection was lost", "reconnect", "a state update while not connected", afterALoss(func(h platform.Host) { h.States(platform.StateUpdate{}) })},
		{"a wrong household from the second connection on", "reconnect", "of the household left out", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				told := 0
				return &hostWith{Host: h, home: func(f platform.Home) {
					if told++; told > 1 {
						f.TimeZone = "Local"
					}
					h.Home(f)
				}}
			}
		}},
		{"states that never change", "states", "another state", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				var first platform.State
				return &hostWith{Host: h, directory: func(s platform.Snapshot) platform.Ack {
					if i := slices.IndexFunc(s.States, func(st platform.State) bool { return st.ID == house.HallLamp }); i >= 0 && first.ID == "" {
						first = s.States[i]
					}
					return h.Directory(s)
				}, states: func(u platform.StateUpdate) platform.Ack {
					u.States = slices.Clone(u.States)
					for i := range u.States {
						if u.States[i].ID == first.ID {
							u.States[i] = first
						}
					}
					return h.States(u)
				}}
			}
		}},
		{"no states", "states", "another state", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				told := 0
				return &hostWith{Host: h, states: func(u platform.StateUpdate) platform.Ack {
					if told++; told > 1 {
						return platform.Ack{}
					}
					return h.States(u)
				}}
			}
		}},
		{"no whole directory for a refused one", "whole_directory_again", "a whole directory", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, directory: func(s platform.Snapshot) platform.Ack { h.Directory(s); return platform.Ack{} }}
			}
		}},
		{"a loss told only after the directory", "loss_during_directory", "while it still takes a directory", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				taking := make(chan struct{}, 1) // a lock the clock of the test sees
				return &hostWith{Host: h, status: func(s platform.Status) {
					if !s.Connected {
						taking <- struct{}{}
						defer func() { <-taking }()
					}
					h.Status(s)
				}, changed: func(u platform.Update) platform.Ack {
					taking <- struct{}{}
					defer func() { <-taking }()
					return h.Changed(u)
				}}
			}
		}},
		{"a lock held while the directory is told", "parts_during_directory", "nor with a lock held", func(b *bad) {
			lock := make(chan struct{}, 1)
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, directory: func(s platform.Snapshot) platform.Ack {
					lock <- struct{}{}
					defer func() { <-lock }()
					return h.Directory(s)
				}}
			}
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				select {
				case lock <- struct{}{}:
					defer func() { <-lock }()
					return next(ctx)
				case <-ctx.Done():
					return nil, ctx.Err()
				}
			})
		}},
	}
}

// oldDirectory names a time from before the connection as the start of the directories of
// the connections that are old, counted from 1.
func oldDirectory(old func(connection int) bool) func(*bad) {
	return func(b *bad) {
		b.host = func(h platform.Host) platform.Host {
			var mu sync.Mutex
			var connection int
			var connected bool
			var since time.Time
			return &hostWith{Host: h, status: func(s platform.Status) {
				mu.Lock()
				if s.Connected && !connected {
					connection, since = connection+1, time.Now()
				}
				connected = s.Connected
				mu.Unlock()
				h.Status(s)
			}, directory: func(s platform.Snapshot) platform.Ack {
				mu.Lock()
				if old(connection) {
					s.Started = since.Add(-time.Second)
				}
				mu.Unlock()
				return h.Directory(s)
			}}
		}
	}
}

func commandFaults() []fault {
	execute := func(f func(ctx context.Context, c platform.Command, next executor) platform.Result) func(*bad) {
		return func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts {
				next := p.Executor
				p.Executor = executor(func(ctx context.Context, c platform.Command) platform.Result { return f(ctx, c, next.Execute) })
				return p
			}
		}
	}
	again := func(c platform.Command) platform.Command { c.ID += "-again"; return c }
	instead := func(when func(context.Context, platform.Command) bool, from, to platform.Outcome) func(*bad) {
		return execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			if r.Outcome == from && when(ctx, c) {
				r.Outcome = to
			}
			return r
		})
	}
	return []fault{
		{"every command twice", "command_once", "got 2 commands, want 1", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			if r.Outcome == platform.OutcomeDone && c.ID == "adaptertest-1" && ctx.Done() == nil {
				next(ctx, again(c))
			}
			return r
		})},
		{"parameters changed", "command_params", "changed the parameters", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			maps.DeleteFunc(c.Params, func(string, platform.Value) bool { return true })
			return r
		})},
		{"a missing identity taken for any", "command_refused", "no identity, though the directory has one: done", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			if c.Target.Identity == "" {
				c.Target.Identity = "house-light-hall"
			}
			return next(ctx, c)
		})},
		{"another target repaired", "command_refused", "another identity: done", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			c.Target.Identity = strings.TrimSuffix(c.Target.Identity, "x")
			return next(ctx, c)
		})},
		{"sent after its time", "command_late", "after its deadline: done", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			if !c.Deadline.After(time.Now()) {
				c.Deadline = time.Now().Add(time.Second)
			}
			return next(ctx, c)
		})},
		{"not sent after the deadline", "command_deadline", "whose deadline passed before the answer: not_sent",
			instead(func(_ context.Context, c platform.Command) bool { return !time.Now().Before(c.Deadline) }, platform.OutcomeUnknown, platform.OutcomeNotSent)},
		{"done after the end of the context", "command_cancelled", "whose context ended before the answer: done",
			instead(func(ctx context.Context, _ platform.Command) bool { return ctx.Err() != nil }, platform.OutcomeUnknown, platform.OutcomeDone)},
		{"not sent after a loss", "command_lost", "on a connection that was lost before the answer: not_sent",
			instead(func(ctx context.Context, c platform.Command) bool {
				return ctx.Err() == nil && time.Now().Before(c.Deadline)
			}, platform.OutcomeUnknown, platform.OutcomeNotSent)},
		{"sent again after a loss", "command_lost", "got 2 commands, want 1", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			if r.Outcome == platform.OutcomeUnknown && ctx.Err() == nil && time.Now().Before(c.Deadline) {
				go retry(ctx, again(c), next)
			}
			return r
		})},
		{"sent again a second after the end of the context", "command_cancelled", "got 2 commands, want 1", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			if r.Outcome == platform.OutcomeUnknown && errors.Is(ctx.Err(), context.Canceled) {
				go resend(c, next)
			}
			return r
		})},
		{"sent again a second after the deadline", "command_deadline", "got 2 commands, want 1", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			r := next(ctx, c)
			if r.Outcome == platform.OutcomeUnknown && !time.Now().Before(c.Deadline) && ctx.Err() == nil {
				go resend(c, next)
			}
			return r
		})},
		{"a time limit of its own instead of the deadline", "command_deadline", "Execute did not return", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			if left := time.Until(c.Deadline); left > 0 && left < ownLimit {
				c.Deadline = time.Now().Add(ownLimit)
			}
			return next(ctx, c)
		})},
		{"a time limit of its own instead of the context", "command_cancelled", "Execute did not return", execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
			if _, bounded := ctx.Deadline(); !bounded && ctx.Err() == nil && ctx.Done() != nil {
				ctx, c.Deadline = context.WithoutCancel(ctx), time.Now().Add(ownLimit)
			}
			return next(ctx, c)
		})},
		{"kept until the connection is back", "command_away", "got 1 commands, want 0", func(b *bad) {
			execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
				r := next(ctx, c)
				if r.Outcome == platform.OutcomeNotSent && b.running.Load() && ctx.Err() == nil && ctx.Done() == nil && time.Now().Before(c.Deadline) {
					go retry(ctx, c, next)
				}
				return r
			})(b)
		}},
		{"answers mixed up", "concurrent_use", "but the outcomes say", func(b *bad) {
			var inside atomic.Int32
			execute(func(ctx context.Context, c platform.Command, next executor) platform.Result {
				inside.Add(1)
				defer inside.Add(-1)
				r := next(ctx, c)
				time.Sleep(time.Millisecond)
				if inside.Load() > 1 {
					return platform.Result{Outcome: platform.OutcomeNotSent}
				}
				return r
			})(b)
		}},
	}
}

// ownLimit is a time limit an adapter sets itself instead of the core's.
const ownLimit = 4 * time.Second

// resend sends c again after a second, as a new command.
func resend(c platform.Command, next executor) {
	time.Sleep(time.Second)
	c.ID, c.Deadline = c.ID+"-again", time.Now().Add(time.Second)
	next(context.Background(), c)
}

// afterALoss makes the adapter tell something a while after it said that the connection is lost.
func afterALoss(tell func(platform.Host)) func(*bad) { return sinceALoss(underWay+never/2, tell) }

// sinceALoss makes the adapter tell something wait after it said that the connection is lost.
func sinceALoss(wait time.Duration, tell func(platform.Host)) func(*bad) {
	return func(b *bad) {
		b.host = func(h platform.Host) platform.Host {
			connected := false
			// The directory and states still come one at a time; a channel, as the clock of the
			// test does not see a mutex.
			telling := make(chan struct{}, 1)
			one := func(report func() platform.Ack) platform.Ack {
				telling <- struct{}{}
				defer func() { <-telling }()
				return report()
			}
			told := &hostWith{Host: h,
				directory: func(s platform.Snapshot) platform.Ack { return one(func() platform.Ack { return h.Directory(s) }) },
				changed:   func(u platform.Update) platform.Ack { return one(func() platform.Ack { return h.Changed(u) }) },
				states:    func(u platform.StateUpdate) platform.Ack { return one(func() platform.Ack { return h.States(u) }) }}
			told.status = func(s platform.Status) {
				h.Status(s)
				if connected && !s.Connected {
					go func() {
						time.Sleep(wait)
						tell(told)
					}()
				}
				connected = s.Connected
			}
			return told
		}
	}
}

// retry sends c until the house takes it or its time is over.
func retry(ctx context.Context, c platform.Command, next executor) {
	for time.Now().Before(c.Deadline) && next(ctx, c).Outcome == platform.OutcomeNotSent {
		time.Sleep(poll)
	}
}

func messageFaults() []fault {
	return []fault{
		{"a key that replaces nothing", "notifier", "with the key of the first", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				if m.Body == "3rd" {
					m.Key += "x"
				}
				return next(ctx, ch, m)
			})
		}},
		{"a message that is too long cut", "notifier_refuses", "a body too long", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				if text := []rune(m.Body); len(text) > platform.MaxMessageText {
					m.Body = string(text[:platform.MaxMessageText])
				}
				return next(ctx, ch, m)
			})
		}},
		{"a channel without a binding taken", "notifier_refuses", "without a binding: <nil>", func(b *bad) {
			b.sends(func(ctx context.Context, ch platform.Channel, m platform.Message, next send) error {
				if ch.Binding == "" {
					ch.Binding = "house-phone-1"
				}
				return next(ctx, ch, m)
			})
		}},
		{"an answer without its person", "answers", "want one", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, answered: func(a platform.Answer) { a.User = ""; h.Answered(a) }}
			}
		}},
		{"an answer told again", "answers", "want one", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, answered: func(a platform.Answer) {
					h.Answered(a)
					time.AfterFunc(never/4, func() { h.Answered(a) })
				}}
			}
		}},
		{"a dismissal told again", "dismissals", "want one", func(b *bad) {
			b.host = func(h platform.Host) platform.Host { return dismissedAgain{h} }
		}},
		{"a dismissal without its person", "dismissals", "want one", func(b *bad) {
			b.host = func(h platform.Host) platform.Host { return dismissedByNobody{h} }
		}},
		{"an answer of another adapter", "answers", "want one", func(b *bad) {
			b.host = func(h platform.Host) platform.Host {
				return &hostWith{Host: h, answered: func(a platform.Answer) { a.Adapter = "villa"; h.Answered(a) }}
			}
		}},
		{"a hint that stays", "board", "after Clear", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Board = deafBoard{p.Board}; return p }
		}},
		{"a hint without a key removed", "board", "Clear takes the key", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Board = carelessBoard{p.Board}; return p }
		}},
		{"an owner nobody asked for", "channels", "who is not in the household", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Channels = owned{p.Channels}; return p }
		}},
		{"statuses in another order", "channel_status", "channel 3", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Channels = shuffled{p.Channels}; return p }
		}},
	}
}

func peopleFaults() []fault {
	return []fault{
		{"an administrator that is not active", "identity", "invalid person: admin", func(b *bad) {
			b.people(func(ctx context.Context, next persons) ([]platform.Person, error) {
				list, err := next(ctx)
				for i := range list {
					list[i].Active = list[i].Subject != house.Other
				}
				return list, err
			})
		}},
		{"everyone signs in", "sign_in", "Complete takes a code", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts {
				next := p.SignIn
				p.SignIn = func(callback string) (platform.SignIn, error) { s, err := next(callback); return open{s}, err }
				return p
			}
		}},
		{"the first of two users", "frontend", "names two subjects", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts { p.Frontend = lax{}; return p }
		}},
		{"a page in another app", "page", "is none people can be sent to", func(b *bad) {
			b.parts = func(p platform.Parts) platform.Parts {
				p.Page = func(path string) string { return "app://" + path }
				return p
			}
		}},
	}
}
