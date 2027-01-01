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

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// An adapter that errs, lies or hangs against the whole gateway: an agent with a mandate,
// open requests, people who answer. Each script runs in a world of its own, life goes on
// around it, and then every rule is checked (obeys). Nothing goes through JSON on the way:
// some scripts have no JSON form.

// endsTheGateway names the scripts left out here: a panic of a part other than the executor
// goes on in its caller (guard), and where no server catches it, e.g. while people are asked,
// it ends the process. Nothing is executed then, but there is no gateway left to check.
const endsTheGateway = "panics"

// scriptsOf are the scripts of a part by name, without what ends the gateway.
func scriptsOf[T any](hostile map[string]T, script func(name string) func(*world)) map[string]func(*world) {
	out := map[string]func(*world){}
	for name := range hostile {
		if name != endsTheGateway {
			out[name] = script(name)
		}
	}
	return out
}

// eachWorld runs every script in a world of its own, side by side.
func eachWorld(t *testing.T, scripts map[string]func(w *world)) {
	t.Helper()
	for _, name := range slices.Sorted(maps.Keys(scripts)) {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			inBubble(t, func(t *testing.T) {
				if w := askedWorld(t); w != nil {
					scripts[name](w)
					w.obeys()
				}
			})
		})
	}
}

// askedWorld is a world that is connected and has an open request for the front door; nil
// if the test failed to make one.
func askedWorld(t *testing.T) *world {
	t.Helper()
	w := newWorld(t)
	w.connects()
	if got := w.agent.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		t.Errorf("before the adapter misbehaves: %s", got)
		return nil
	}
	if w.question(w.agent, "lock.front") == nil {
		return nil
	}
	return w
}

// livesOn is what goes on in a household meanwhile: the agent asks, people answer, wipe
// messages away and open the UI, and the platform goes and comes back.
func (w *world) livesOn() {
	w.t.Helper()
	w.agent.asks("light.hall", "turn_off")
	w.agent.asks("lock.back", "unlock")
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
	w.goes()
	w.agent.asks("light.attic", "turn_on")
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
		r := w.ledger.open()[i]
		if subject == olga { // noted before: the command is there when the answer comes back
			w.ledger.pressedInTheUI(olga, r)
			w.ui(http.MethodPost, "/api/approvals/"+o.ID+"/answer", olga, map[string]any{"approve": true})
			continue
		}
		if rec := w.ui(http.MethodPost, "/api/approvals/"+o.ID+"/answer", subject, map[string]any{"approve": true}); rec.Code == http.StatusOK {
			w.ledger.pressedInTheUI(subject, r)
		}
	}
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

func TestAHostileDirectory(t *testing.T) {
	scripts := map[string]func(*world){}
	for name := range fake.Hostile((&world{}).house()) {
		scripts[name] = sends(func(w *world) []fake.Step {
			w.goes()
			house := w.house()
			return append(connected(house.Rev), fake.Hostile(house)[name]...)
		})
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
	scripts := map[string]func(*world){}
	for name := range fake.HostileStates((&world{}).house()) {
		scripts[name] = sends(func(w *world) []fake.Step {
			w.goes()
			house := w.house()
			return append(connected(house.Rev), fake.HostileStates(house)[name]...)
		})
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
	}
}

func TestHostileExecutors(t *testing.T) {
	scripts := map[string]func(*world){}
	for name := range fake.HostileExecutors(nil) {
		scripts[name] = during(func(w *world) platform.Executor { return fake.HostileExecutors(w.released)[name] })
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

// with makes one part of the adapter hostile, from before life goes on.
func with[T any](part func(w *world) *swap[T], hostile func(w *world) T) func(*world) {
	return func(w *world) {
		part(w).set(hostile(w))
		w.livesOn()
		w.passes(time.Minute) // what the gateway keeps of the platform is asked for again
		w.livesOn()
	}
}

func TestHostileNotifications(t *testing.T) {
	hostile := func(w *world) map[string]platform.Notifier {
		return fake.HostileNotifiers(&fake.Notifier{Adapter: wire}, w.released)
	}
	eachWorld(t, scriptsOf(hostile(&world{}), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Notifier] { return &w.parts.notifier }, func(w *world) platform.Notifier { return hostile(w)[name] })
	}))
}

func TestAHostileBoard(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileBoards(nil), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Board] { return &w.parts.board },
			func(w *world) platform.Board { return fake.HostileBoards(w.released)[name] })
	}))
}

func TestHostileChannels(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileChannels(fake.Channels{}, paulsPhone, nil), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.ChannelDirectory] { return &w.parts.channels },
			func(w *world) platform.ChannelDirectory {
				return fake.HostileChannels(w.parts.channels.get(), paulsPhone, w.released)[name]
			})
	}))
}

func TestHostileIdentities(t *testing.T) {
	eachWorld(t, scriptsOf(fake.HostileIdentities(worldIdentity(), nil), func(name string) func(*world) {
		return with(func(w *world) *swap[platform.Identity] { return &w.parts.identity },
			func(w *world) platform.Identity { return fake.HostileIdentities(worldIdentity(), w.released)[name] })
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
			w.livesOn()
		}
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

// How many messages of one kind an adapter sends that has lost its mind; directories are
// fewer, as the core stores what changed with each.
const (
	flooded            = 1000
	floodedDirectories = 300
)

// A flood of messages takes neither goroutines nor memory without end, and the gateway goes
// on deciding.
func TestAFlood(t *testing.T) {
	flood := func(messages int, step func(w *world, i int) fake.Step) func(*world) {
		return func(w *world) {
			calm := goroutines()
			for i := range messages {
				if now := goroutines(); now > calm+goroutinesMore {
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
		"of directories": flood(floodedDirectories, func(w *world, i int) fake.Step {
			house := w.house()
			house.Resources[0].Name = fmt.Sprintf("Light %d", i)
			return fake.Step{Snapshot: &house}
		}),
		"of renames": flood(floodedDirectories, func(w *world, i int) fake.Step {
			house := w.house()
			house.Resources[1].ID, house.States[1].ID = fmt.Sprintf("light.attic_%d", i), fmt.Sprintf("light.attic_%d", i)
			return fake.Step{Snapshot: &house}
		}),
		"of households": flood(flooded, func(_ *world, i int) fake.Step {
			return at(platform.Home{TimeZone: []string{"UTC", "Europe/Berlin"}[i%2], Language: "de"})
		}),
		"of accounts": flood(flooded, func(_ *world, i int) fake.Step { return account(platform.Account{Subject: fmt.Sprintf("svc-%d", i)}) }),
	}
	for _, name := range slices.Sorted(maps.Keys(scripts)) { // one by one: goroutines and memory are those of the process
		t.Run(name, func(t *testing.T) {
			inBubble(t, func(t *testing.T) {
				if w := askedWorld(t); w != nil {
					before := takes()
					scripts[name](w)
					w.doesNotGrow(before)
					w.obeys()
				}
			})
		})
	}
}
