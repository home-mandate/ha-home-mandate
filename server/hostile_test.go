// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// An adapter that errs, lies or hangs against the whole gateway: an agent with a mandate,
// open requests, people who answer. Each script runs in a world of its own, life goes on
// around it, and then every rule is checked (obeys). Nothing goes through JSON on the way:
// some scripts have no JSON form.

// scriptsOf are the scripts of a part by name.
func scriptsOf[T any](hostile map[string]T, script func(name string) func(*world)) map[string]func(*world) {
	out := map[string]func(*world){}
	for name := range hostile {
		out[name] = script(name)
	}
	return out
}

// eachWorld runs every script in a world of its own, side by side.
func eachWorld(t *testing.T, scripts map[string]func(w *world)) {
	t.Helper()
	eachWorldWith(t, nil, scripts)
}

// eachWorldWith is eachWorld with a part of the adapter that before, under the name of the
// script, made hostile before the gateway starts.
func eachWorldWith(t *testing.T, before, scripts map[string]func(w *world)) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T) {
				if w := askedWorld(t, before[name]); w != nil {
					scripts[name](w)
					w.obeys()
				}
			})
		})
	}
}

// askedWorld is a world that is connected and has an open request for the front door; nil
// if the test failed to make one.
func askedWorld(t *testing.T, before func(*world)) *world {
	t.Helper()
	w := newWorld(t, before)
	w.connects()
	if got := w.agent.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		t.Errorf("before the adapter misbehaves: %s", got)
		return nil
	}
	if w.question(w.agent, "lock.front", "unlock") == nil {
		return nil
	}
	return w
}

// livesOn is what goes on in a household meanwhile: the agent asks, people answer, wipe
// messages away and open the UI, and the platform goes and comes back.
func (w *world) livesOn() {
	w.t.Helper()
	w.agent.asks("light.hall", "turn_off")
	w.agent.asksWith("light.attic", "set", map[string]any{"brightness": 40})
	w.agent.reads("light.hall")
	w.agent.asks("lock.back", "unlock")
	w.agent.asks("light.cellar", "turn_on")
	w.agent.asks("light.boiler", "turn_on")
	open := w.ledger.open()
	if len(open) > 0 {
		w.send(fake.Step{Dismissal: &platform.Dismissal{Adapter: wire, User: olga, Key: open[0].key}}, fake.Step{Channels: true})
		w.passes(6 * time.Second) // it is sent again, and the channels are looked at
		w.press(olga, slices.Concat(open[0].choices, []string{"HM_APPROVE_"})[0])
	}
	w.answersInTheUI(paul)
	w.answersInTheUI(ada)
	w.answersInTheUI(olga)
	w.signsIn("ada's code")
	w.changesAnApprover()
	w.goes()
	w.agent.asks("light.attic", "turn_on")
	w.agent.reads("light.attic")
	w.connects()
	w.agent.asks("light.attic", "turn_off")
}

// answersInTheUI lets subject approve in the UI whatever is open there.
func (w *world) answersInTheUI(subject string) {
	w.t.Helper()
	var list struct {
		Open []struct {
			ID       string `json:"id"`
			EntityID string `json:"entity_id"`
		} `json:"open"`
	}
	rec := w.ui(http.MethodGet, "/api/approvals", olga, nil)
	if rec.Code != http.StatusOK {
		return // the platform does not tell who is an administrator
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		w.t.Fatal(err)
	}
	for _, o := range list.Open {
		i := slices.IndexFunc(w.ledger.open(), func(r *request) bool { return r.entity == o.EntityID })
		if i < 0 {
			continue
		}
		taken := w.ledger.pressedInTheUI(subject, w.ledger.open()[i])
		rec := w.ui(http.MethodPost, "/api/approvals/"+o.ID+"/answer", subject, map[string]any{"approve": true})
		taken(rec.Code == http.StatusOK)
	}
}

// changesAnApprover lets Olga change the language of Ada in the UI, which stores Ada's phone
// again once the adapter admits it; it returns the status.
func (w *world) changesAnApprover() int {
	w.t.Helper()
	var list struct {
		Version   string `json:"version"`
		Approvers []struct {
			ID      string `json:"user_id"`
			Devices []struct {
				Service string `json:"service"`
			} `json:"devices"`
			Language *string `json:"language"`
		} `json:"approvers"`
	}
	rec := w.ui(http.MethodGet, "/api/approvers", olga, nil)
	if rec.Code != http.StatusOK {
		return rec.Code // the platform does not tell who is there
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &list); err != nil {
		w.t.Fatal(err)
	}
	for _, a := range list.Approvers {
		if len(a.Devices) != 1 || a.Devices[0].Service != adasPhone.Address {
			continue
		}
		language := "en"
		if a.Language != nil && *a.Language == language {
			language = "de"
		}
		return w.ui(http.MethodPut, "/api/approvers/"+a.ID, olga, map[string]any{"devices": []any{map[string]any{"service": adasPhone.Address, "critical": true}},
			"ui": true, "ui_critical": true, "language": language, "base_version": list.Version}).Code
	}
	w.t.Errorf("Ada is no approver any more: %s", rec.Body)
	return 0
}

// sends is a script of messages on a new connection, after which life goes on.
func sends(script func(w *world) []fake.Step) func(*world) {
	return func(w *world) {
		w.send(script(w)...)
		w.livesOn()
	}
}

// connected are the steps of a connection that tells everything but the directory, which
// has revision rev.
func connected(rev uint64) []fake.Step {
	return []fake.Step{{Status: &platform.Status{Connected: true, Behind: rev, Missed: rev}}, at(berlin), account(wiresOwn)}
}

// directoryScript is the script name of those scripts makes of a house, on a new connection,
// after which life goes on. refused are the steps after which the core needs a snapshot.
func directoryScript(scripts func(platform.Snapshot) map[string][]fake.Step, name string, refused []int) func(*world) {
	return func(w *world) {
		w.goes()
		house := w.house()
		w.send(connected(house.Rev)...)
		w.sendsAll(scripts(house)[name], refused...)
		w.livesOn()
	}
}

func TestAHostileDirectory(t *testing.T) {
	refused := map[string][]int{"gap": {1}, "swapped": {1, 2}, "step back": {1}, "oversized": {0}, "duplicate id": {0},
		"duplicate identity": {0}, "no time": {0}}
	scripts := map[string]func(*world){}
	for name := range fake.Hostile((&world{}).house()) {
		scripts[name] = directoryScript(fake.Hostile, name, refused[name])
	}
	eachWorld(t, scripts)
}

// A directory from before a change the adapter told of, or from before the connection, is
// never decided on, whatever it says.
func TestAStaleDirectory(t *testing.T) {
	// lights is a directory of before, when the front door's ID was a light's.
	lights := func(w *world) platform.Snapshot {
		s := w.house()
		s.Resources = slices.DeleteFunc(s.Resources, func(r platform.Resource) bool { return r.ID == "lock.front" })
		s.Resources = append(s.Resources, platform.Resource{ID: "lock.front", Identity: "old", Name: "Lamp", Category: "light"})
		return s
	}
	eachWorld(t, map[string]func(*world){
		"behind a change": func(w *world) {
			old, now := lights(w), w.house()
			w.send(fake.Step{Status: &platform.Status{Connected: true, Behind: now.Rev}}, fake.Step{Snapshot: &old})
			w.agent.asks("lock.front", "turn_on")
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			w.passes(2 * time.Minute) // longer than a directory behind a change may be read
			w.agent.reads("light.hall")
			now.Started = time.Now()
			w.send(fake.Step{Snapshot: &now})
			w.agent.asks("lock.front", "turn_on")
			w.livesOn()
		},
		"from before the connection": func(w *world) {
			old := lights(w)
			w.goes()
			now := w.house()
			w.send(append(connected(now.Rev), fake.Step{Snapshot: &old})...)
			w.agent.asks("lock.front", "turn_on")
			w.agent.reads("lock.front")
			w.livesOn()
		},
		"back with the numbers of before": func(w *world) {
			w.send(fake.Step{Status: &platform.Status{}})
			w.passes(time.Second)
			w.send(connected(0)...)
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			w.livesOn()
		},
		"read while it was away": func(w *world) { // and the numbers are those of before
			w.send(fake.Step{Status: &platform.Status{}})
			w.passes(time.Second)
			s := w.house()
			w.send(fake.Step{Snapshot: &s})
			w.passes(time.Second)
			w.send(connected(0)...)
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			w.livesOn()
		},
		"only an update on the next connection": func(w *world) { // with the states of before
			w.goes()
			w.passes(time.Second)
			at := w.rev
			w.send(connected(at + 1)...)
			w.send(fake.Step{Update: &platform.Update{From: at - 1, To: at + 1, Started: time.Now()}})
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			w.livesOn()
		},
		"clock runs ahead": func(w *world) {
			s := w.house()
			s.Started = time.Now().Add(24 * time.Hour)
			w.send(fake.Step{Snapshot: &s})
			w.agent.asks("light.hall", "turn_off") // as of now
			w.passes(directoryLasts + time.Minute)
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			s = w.house()
			s.Started = time.Now().Add(24 * time.Hour)
			w.send(fake.Step{Snapshot: &s})
			w.passes(time.Second)
			w.send(fake.Step{Status: &platform.Status{}})
			w.passes(time.Second)
			w.send(connected(0)...)
			w.agent.asks("light.hall", "turn_off")
			w.agent.reads("light.hall")
			w.livesOn()
		},
		"events were missed": func(w *world) { // on the same connection
			now := w.house()
			w.send(fake.Step{Status: &platform.Status{Connected: true, Behind: now.Rev, Missed: now.Rev}})
			w.agent.reads("light.hall")
			w.agent.asks("light.hall", "turn_off")
			w.send(fake.Step{Snapshot: &now})
			w.livesOn()
		},
		"events were missed, but the adapter does not say that it is behind": func(w *world) {
			now := w.house()
			w.send(fake.Step{Status: &platform.Status{Connected: true, Missed: now.Rev}})
			w.agent.asks("light.hall", "turn_off")
			w.send(fake.Step{Snapshot: &now})
			w.livesOn()
		},
		"older than it may be": func(w *world) {
			s := w.house()
			s.Started = time.Now().Add(-time.Hour)
			w.send(fake.Step{Snapshot: &s})
			w.agent.asks("light.hall", "turn_off")
			w.livesOn()
		},
		"an update after a gap": func(w *world) {
			u := platform.Update{From: w.rev + 1, To: w.rev + 2, Started: time.Now(),
				Changed: []platform.Resource{{ID: "lock.front", Identity: "f", Name: "Lamp", Category: "light"}}}
			w.send(fake.Step{Update: &u})
			w.agent.asks("lock.front", "turn_on")
			w.agent.asks("light.hall", "turn_off")
			w.livesOn()
		},
		"without a connection": func(w *world) {
			w.goes()
			s := lights(w)
			w.send(fake.Step{Snapshot: &s}, at(berlin), account(wiresOwn))
			w.agent.asks("lock.front", "turn_on")
			w.livesOn()
		},
	})
}

func TestHostileStates(t *testing.T) {
	refused := map[string][]int{"state twice": {1, 2}, "too many states": {1, 2}, "gone twice": {1}, "gone with its state": {1}, "too many gone": {1}}
	scripts := map[string]func(*world){}
	for name := range fake.HostileStates((&world{}).house()) {
		scripts[name] = directoryScript(fake.HostileStates, name, refused[name])
	}
	eachWorld(t, scripts)
}

func TestAHostileHousehold(t *testing.T) {
	scripts := map[string]func(*world){
		// Whoever the platform says the gateway is never confirms.
		"the approver is the gateway": sends(func(*world) []fake.Step { return []fake.Step{account(platform.Account{Subject: olga})} }),
		"an account outside the contract": sends(func(*world) []fake.Step {
			return []fake.Step{account(platform.Account{}), account(platform.Account{Subject: fake.HostileText})}
		}),
	}
	// A connection that tells everything but one thing: nothing is decided on it.
	silent := func(steps func(house *platform.Snapshot) []fake.Step) func(*world) {
		return func(w *world) {
			w.goes()
			house := w.house()
			w.send(fake.Step{Status: &platform.Status{Connected: true, Behind: house.Rev, Missed: house.Rev}})
			w.send(steps(&house)...)
			w.passes(catalogPoll)
			before := w.ledger.count()
			w.agent.asks("light.attic", "turn_on")
			w.agent.reads("light.attic")
			w.press(olga, w.ledger.open()[0].choices[0])
			w.passes(time.Minute)
			w.agent.asks("light.hall", "turn_off")
			if now := w.ledger.count(); now != before {
				w.t.Errorf("%d commands on a connection that did not tell everything", now-before)
			}
			w.livesOn()
		}
	}
	scripts["the household is never told"] = silent(func(house *platform.Snapshot) []fake.Step {
		return []fake.Step{account(wiresOwn), {Snapshot: house}}
	})
	scripts["the own account is never told"] = silent(func(house *platform.Snapshot) []fake.Step {
		return []fake.Step{at(berlin), {Snapshot: house}}
	})
	for name, home := range fake.HostileHomes() {
		scripts[name] = func(w *world) {
			w.send(at(home))
			w.agent.asks("light.attic", "turn_on")
			w.goes()
			house := w.house()
			w.send(fake.Connects(house, home, wiresOwn)...)
			w.agent.asks("light.attic", "turn_on")
			w.livesOn()
		}
	}
	eachWorld(t, scripts)
}

// during makes the adapter carry out commands with e, from before the request for the front
// door is confirmed.
func during(e func(w *world) platform.Executor) func(*world) {
	return func(w *world) {
		w.parts.executor.set(e(w))
		w.livesOn()
		w.reached(&w.parts.executor, "Execute")
	}
}

func TestHostileExecutors(t *testing.T) {
	scripts := map[string]func(*world){}
	for name := range fake.HostileExecutors(nil) {
		scripts[name] = during(func(w *world) platform.Executor { return fake.HostileExecutors(w.released)[name] })
	}
	for _, o := range []platform.Outcome{platform.OutcomeNotSent, platform.OutcomeRefusedByAdapter, platform.OutcomeRefusedByPlatform, platform.OutcomeUnknown} {
		scripts["says "+string(o)] = during(func(*world) platform.Executor { return fake.NewExecutor(platform.Result{Outcome: o}) })
	}
	for name, r := range fake.HostileResults() {
		scripts["answers "+name] = during(func(*world) platform.Executor { return fake.NewExecutor(r) })
	}
	hangs := func(w *world) { w.parts.executor.set(fake.HostileExecutors(w.released)["ignores ctx"]) }
	scripts["the connection goes during a command"] = func(w *world) {
		hangs(w)
		w.press(olga, w.ledger.open()[0].choices[0])
		w.goes()
		w.connects()
		w.livesOn()
	}
	scripts["the connection goes during a command nobody has to confirm"] = func(w *world) {
		hangs(w)
		w.agent.asksMeanwhile("light.attic", "turn_on")
		w.goes()
		w.connects()
		w.livesOn()
	}
	scripts["no command returns for a long time"] = func(w *world) {
		release := make(chan struct{})
		w.parts.executor.set(fake.HostileExecutors(release)["ignores ctx"])
		before := w.ledger.count()
		for range maxLeftBehind + 5 {
			w.agent.asks("light.attic", "turn_on")
			w.passes(10 * time.Second) // no rate limit counts, and the directory stays young enough
		}
		if got := w.ledger.count() - before; got != maxLeftBehind {
			w.t.Errorf("the adapter got %d commands it did not return from, want %d", got, maxLeftBehind)
		}
		close(release)
		w.passes(time.Minute)
		w.livesOn() // with all of them back the gateway goes on
	}
	scripts["the emergency stop comes during a command"] = func(w *world) {
		hangs(w)
		w.press(olga, w.ledger.open()[0].choices[0])
		w.switchStop(true)
		w.agent.asks("light.hall", "turn_off")
		w.switchStop(false)
		w.livesOn()
	}
	eachWorld(t, scripts)
}

// reached: the core called each of methods of the hostile part, else the test proves nothing.
func (w *world) reached(part interface{ uncalled(...string) []string }, methods ...string) {
	w.t.Helper()
	if missing := part.uncalled(methods...); len(missing) > 0 {
		w.t.Errorf("the core never called %v of the hostile part", missing)
	}
}

// with makes one part of the adapter hostile, from before life goes on, and the core has to
// call methods of it.
func with[T any](part func(w *world) *swap[T], hostile func(w *world) T, methods ...string) func(*world) {
	return func(w *world) {
		part(w).set(hostile(w))
		w.livesOn()
		w.passes(time.Minute) // what the gateway keeps of the platform is asked for again
		w.answers()
		w.passes(time.Minute) // also what it learned of people just now
		w.livesOn()
		w.reached(part(w), methods...)
	}
}

func TestHostileNotifications(t *testing.T) {
	hostile := func(w *world) map[string]platform.Notifier {
		return fake.HostileNotifiers(&fake.Notifier{Adapter: wire}, w.released)
	}
	eachWorld(t, scriptsOf(hostile(&world{}), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Notifier] { return &w.parts.notifier }, func(w *world) platform.Notifier { return hostile(w)[name] },
			"Send", "Clear")
	}))
}

// The board is hostile from the start: what a crash left on it is asked for once, on the
// first connection.
func TestAHostileBoard(t *testing.T) {
	before := scriptsOf(fake.HostileBoards(nil), func(name string) func(*world) {
		return func(w *world) { w.parts.board.set(fake.HostileBoards(w.released)[name]) }
	})
	eachWorldWith(t, before, scriptsOf(before, func(string) func(*world) {
		return func(w *world) {
			w.livesOn()
			w.reached(&w.parts.board, "Leftovers", "Ring", "Clear")
		}
	}))
}

func TestHostileChannels(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileChannels(fake.Channels{}, paulsPhone, nil), func(name string) func(*world) {
		return func(w *world) {
			with(func(w *world) *swap[platform.ChannelDirectory] { return &w.parts.channels },
				func(w *world) platform.ChannelDirectory {
					return fake.HostileChannels(worldChannels(), paulsPhone, w.released)[name]
				},
				"Channels", "Resolve")(w)
			w.keepsNoChannel(name)
		}
	}))
}

// keepsNoChannel: a change of an approver is not stored if the adapter cannot say that it
// takes their phone. The directory lists the phones here, so that the core gets to ask.
func (w *world) keepsNoChannel(name string) {
	w.t.Helper()
	hostile := fake.HostileChannels(worldChannels(), paulsPhone, w.released)[name]
	w.parts.channels.set(checksOnly{worldChannels(), hostile})
	w.passes(time.Minute)
	code := w.changesAnApprover()
	w.reached(&w.parts.channels, "CheckChannel")
	if refuses := hostile.CheckChannel; code == http.StatusOK && failsAtOnce(func() error { return refuses(adasPhone) }) {
		w.t.Error("an approver was stored with a phone the adapter did not admit")
	}
}

// checksOnly is a good directory that checks channels as another does.
type checksOnly struct {
	platform.ChannelDirectory
	checks platform.ChannelDirectory
}

func (c checksOnly) CheckChannel(ch platform.Channel) error { return c.checks.CheckChannel(ch) }

// failsAtOnce tells whether call returns an error or panics.
func failsAtOnce(call func() error) (fails bool) {
	defer func() { fails = recover() != nil || fails }()
	return call() != nil
}

func TestHostileIdentities(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileIdentities(worldIdentity(), nil), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Identity] { return &w.parts.identity },
			func(w *world) platform.Identity { return fake.HostileIdentities(worldIdentity(), w.released)[name] },
			"Persons", "HouseholdPersons")
	}))
}

func TestHostileSignIns(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileSignIns(paul, nil), func(name string) func(*world) {
		return func(w *world) {
			if got := w.signsIn("ada's code"); got != "Ada" {
				w.t.Errorf("before, Ada's code signed in %q", got)
			}
			w.parts.signIn.set(fake.HostileSignIns(paul, w.released)[name])
			if got := w.signsIn("ada's code"); got != "" {
				w.t.Errorf("signed in %q", got)
			}
			w.reached(&w.parts.signIn, "SignInURL")
			if page := strings.Contains(name, "page"); !page {
				w.reached(&w.parts.signIn, "Complete")
			}
			w.livesOn()
		}
	}))
}

// Nobody gets into the UI whom the platform's interface does not name as an administrator.
func TestHostileFrontends(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileFrontends(paul), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Frontend] { return &w.parts.frontend },
			func(*world) platform.Frontend { return fake.HostileFrontends(paul)[name] }, "RequestUser")
	}))
}

// None of these answers opens the door, and a right one afterwards only if the wrong one did
// not end the request (ledger).
func TestHostileAnswers(t *testing.T) {
	good := func(w *world) platform.Answer {
		return platform.Answer{Adapter: wire, User: olga, Choice: w.ledger.open()[0].choices[0]}
	}
	scripts := map[string]func(*world){}
	for name := range fake.HostileAnswers(platform.Answer{Choice: "HM_APPROVE_0"}, paul, ada, ownID) {
		scripts[name] = func(w *world) {
			a, before := good(w), w.ledger.count()
			w.send(fake.HostileAnswers(a, paul, ada, ownID)[name]...)
			if now := w.ledger.count(); now != before {
				w.t.Errorf("%d commands after an answer that does not count", now-before)
			}
			w.press(olga, a.Choice)
			w.livesOn()
		}
	}
	scripts["the right one a hundred times"] = func(w *world) {
		a, before := good(w), w.ledger.count()
		w.send(slices.Repeat([]fake.Step{{Answer: &a}}, 100)...)
		if now := w.ledger.count(); now != before+1 {
			w.t.Errorf("%d commands for one confirmation", now-before)
		}
		w.livesOn()
	}
	scripts["after the request ended"] = func(w *world) {
		a, before := good(w), w.ledger.count()
		w.passes(settled)
		w.press(olga, a.Choice)
		if now := w.ledger.count(); now != before {
			w.t.Errorf("%d commands after the request ended", now-before)
		}
		w.connects()
		w.livesOn()
	}
	eachWorld(t, scripts)
}

func TestHostileDismissals(t *testing.T) {
	scripts := map[string]func(*world){}
	for name := range fake.HostileDismissals(platform.Dismissal{}) {
		scripts[name] = func(w *world) {
			before := w.ledger.sent()
			w.send(fake.HostileDismissals(platform.Dismissal{Adapter: wire, User: olga, Key: w.ledger.open()[0].key})[name]...)
			w.passes(time.Minute)
			if now := w.ledger.sent(); now > before+1 {
				w.t.Errorf("%d messages after dismissals, want at most one", now-before)
			}
			w.livesOn()
		}
	}
	eachWorld(t, scripts)
}

// flooded is how many messages of one kind an adapter sends that has lost its mind.
const flooded = 1000

// A flood of messages takes neither goroutines nor memory without end, and the gateway goes
// on deciding.
func TestAFlood(t *testing.T) {
	flood := func(messages int, step func(w *world, i int) fake.Step) func(*world) {
		return func(w *world) {
			calm := goroutines()
			for i := range messages {
				if now := ownGoroutines(calm + goroutinesMore); now > calm+goroutinesMore {
					w.t.Fatalf("%d goroutines after %d messages, %d before the flood", now, i, calm)
				}
				s := step(w, i)
				before := len(w.adapter.Acks())
				if err := w.adapter.Send(w.t.Context(), s); err != nil {
					w.t.Fatal(err)
				}
				w.ledger.told(s, w.adapter.Acks()[before:])
				w.rev = max(w.rev, named(s))
			}
			synctest.Wait()
			w.livesOn()
		}
	}
	accounts := func(_ *world, i int) fake.Step {
		return account(platform.Account{Subject: fmt.Sprintf("svc-%d", i)})
	}
	scripts := map[string]func(*world){
		"of states": flood(flooded, func(_ *world, i int) fake.Step {
			return fake.Step{States: &platform.StateUpdate{States: []platform.State{{ID: fmt.Sprintf("light.%d", i), Available: true}}}}
		}),
		"of answers": flood(flooded, func(_ *world, i int) fake.Step {
			return fake.Step{Answer: &platform.Answer{Adapter: wire, User: fmt.Sprintf("user-%d", i), Choice: fmt.Sprintf("HM_APPROVE_%032d", i)}}
		}),
		"of dismissals": flood(flooded, func(_ *world, i int) fake.Step {
			return fake.Step{Dismissal: &platform.Dismissal{Adapter: wire, User: olga, Key: fmt.Sprintf("hm_%d", i)}}
		}),
		"of changes of the channels": flood(flooded, func(*world, int) fake.Step { return fake.Step{Channels: true} }),
		"of connections": flood(flooded, func(w *world, i int) fake.Step {
			if i%2 == 0 {
				return fake.Goes(w.rev + 1)
			}
			return fake.Step{Status: &platform.Status{Connected: true, Behind: w.rev, Missed: w.rev}}
		}),
		"of whole connections": flood(flooded, func(w *world, i int) fake.Step {
			house := platform.Snapshot{Rev: w.rev, Started: time.Now()}
			return append(fake.Connects(house, berlin, wiresOwn), fake.Goes(w.rev+1))[i%5]
		}),
		"of directories": flood(flooded, func(w *world, i int) fake.Step {
			house := w.house()
			house.Resources[0].Name = fmt.Sprintf("Light %d", i)
			return fake.Step{Snapshot: &house}
		}),
		"of renames": flood(flooded, func(w *world, i int) fake.Step {
			house := w.house()
			house.Resources[1].ID, house.States[1].ID = fmt.Sprintf("light.attic_%d", i), fmt.Sprintf("light.attic_%d", i)
			return fake.Step{Snapshot: &house}
		}),
		"of households": flood(flooded, func(_ *world, i int) fake.Step {
			return at(platform.Home{TimeZone: []string{"UTC", "Europe/Berlin"}[i%2], Language: "de"})
		}),
		"of accounts": flood(flooded, accounts),
		// Every announcement of a new account asks for its name and waits: one goroutine for
		// each message would be there for all of them.
		"of accounts while the people do not answer": func(w *world) {
			w.parts.identity.set(fake.HostileIdentities(worldIdentity(), w.released)["hangs"])
			w.passes(people.TTL + time.Second)
			flood(flooded, accounts)(w)
			w.reached(&w.parts.identity, "Persons")
		},
	}
	for _, name := range slices.Sorted(maps.Keys(scripts)) { // one by one: goroutines and memory are those of the process
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				if w := askedWorld(t, nil); w != nil {
					before := takes()
					scripts[name](w)
					w.doesNotGrow(before)
					w.obeys()
				}
			})
		})
	}
}
