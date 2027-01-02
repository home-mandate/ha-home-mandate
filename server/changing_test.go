// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"net/http"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// What changes between a decision and its execution, against the whole gateway; the ledger
// judges every command as in the tests of a hostile adapter.

// gate is an executor whose commands wait until it opens, or until their time is over.
type gate chan struct{}

func (g gate) Execute(ctx context.Context, _ platform.Command) platform.Result {
	select {
	case <-g:
		return platform.Result{Outcome: platform.OutcomeDone}
	case <-ctx.Done():
		return platform.Result{Outcome: platform.OutcomeUnknown}
	}
}

// inState is s with the reading state for the resource id.
func inState(id, state string) platform.State {
	return platform.State{ID: id, Available: true, Readings: map[string]platform.Reading{
		"state": {Value: platform.Value{Kind: platform.KindText, Text: state}, Quality: platform.QualityReported}}}
}

// changes sends a directory in which change was done to entity.
func (w *world) changes(entity string, change func(*platform.Resource)) {
	w.t.Helper()
	house := w.house()
	for i := range house.Resources {
		if house.Resources[i].ID == entity {
			change(&house.Resources[i])
		}
	}
	w.send(fake.Step{Snapshot: &house})
}

// changes are what may happen while a command of a for entity waits for its turn.
func changes() map[string]func(w *world, a *worldAgent, entity string) {
	directory := func(change func(*platform.Resource)) func(*world, *worldAgent, string) {
		return func(w *world, _ *worldAgent, entity string) {
			w.changes(entity, change)
		}
	}
	ui := func(w *world, method, path string, body any) {
		if rec := w.ui(method, path, olga, body); rec.Code != http.StatusOK {
			w.t.Errorf("%s %s: %d %s", method, path, rec.Code, rec.Body)
		}
	}
	return map[string]func(*world, *worldAgent, string){
		"the emergency stop comes": func(w *world, _ *worldAgent, _ string) { w.switchStop(true) },
		"the mandate is revoked": func(w *world, a *worldAgent, _ string) {
			w.ledger.revokes(a.name)
			ui(w, http.MethodPost, "/api/mandates/"+mandateOf(a.id)+"/revoke", nil)
		},
		"the agent is revoked": func(w *world, a *worldAgent, _ string) {
			w.ledger.revokes(a.name)
			ui(w, http.MethodPost, "/api/agents/revoke", map[string]any{"client_id": a.id})
		},
		"the platform goes": func(w *world, _ *worldAgent, _ string) { w.goes() },
		"the directory falls behind": func(w *world, _ *worldAgent, _ string) {
			w.send(fake.Step{Status: &platform.Status{Connected: true, Behind: w.rev + 1}})
		},
		"the device is of another category": directory(func(r *platform.Resource) {
			r.Category = map[string]string{"light": "lock", "lock": "light"}[r.Category]
		}),
		"another device has the ID": directory(func(r *platform.Resource) { r.Identity += "-new" }),
		"the device has another ID": directory(func(r *platform.Resource) { r.ID += "_2" }),
	}
}

// The command of another agent keeps the device busy, and what allowed the one that waits
// behind it changes meanwhile: it is not sent.
func TestWhatChangesWhileACommandWaits(t *testing.T) {
	scripts := map[string]func(*world){}
	add := func(how, entity string, more map[string]func(*world, *worldAgent, string), asks func(*world, *worldAgent) (sends func())) {
		for name, change := range more {
			scripts[how+": "+name] = func(w *world) { w.changesWhileWaiting(entity, change, asks) }
		}
	}
	direct := func(w *world, a *worldAgent) func() {
		return func() { a.asksBeside("light.attic", "turn_on") }
	}
	confirms := func(entity, action string) func(*world, *worldAgent) func() {
		return func(w *world, a *worldAgent) func() {
			r := w.question(a, entity, action)
			if r == nil {
				w.t.FailNow()
			}
			return func() { w.press(olga, r.choices[0]) }
		}
	}
	confirmed := confirms("lock.back", "unlock")
	add("direct", "light.attic", changes(), direct)
	add("confirmed", "lock.back", changes(), confirmed)
	marked := func(w *world, _ *worldAgent, entity string) {
		if rec := w.ui(http.MethodPut, "/api/devices/critical", olga, map[string]any{"entity_id": entity, "critical": true}); rec.Code >= http.StatusMultipleChoices {
			w.t.Errorf("marked: %d %s", rec.Code, rec.Body)
		}
	}
	add("direct", "light.attic", map[string]func(*world, *worldAgent, string){"the device is marked as critical": marked}, direct)
	// The mandate says of this one what it said before: only that it is another device than
	// the one decided on, or shown to the approver, holds the command back.
	becomesASwitch := func(w *world, _ *worldAgent, entity string) {
		w.changes(entity, func(r *platform.Resource) { r.Category = "switch" })
	}
	add("direct, by a rule for the device", "light.porch", map[string]func(*world, *worldAgent, string){"the device is a switch": becomesASwitch},
		func(w *world, a *worldAgent) func() { return func() { a.asksBeside("light.porch", "turn_off") } })
	add("confirmed, by a rule for the device", "light.porch", map[string]func(*world, *worldAgent, string){
		"the device is a switch":           becomesASwitch,
		"the device is marked as critical": marked,
	}, confirms("light.porch", "turn_on"))
	add("confirmed", "lock.back", map[string]func(*world, *worldAgent, string){
		"the door is in another state": func(w *world, _ *worldAgent, entity string) {
			w.send(fake.Step{States: &platform.StateUpdate{States: []platform.State{inState(entity, "jammed")}}})
		},
	}, confirmed)
	eachWorld(t, scripts)
}

func (w *world) changesWhileWaiting(entity string, change func(*world, *worldAgent, string), asks func(*world, *worldAgent) (sends func())) {
	w.t.Helper()
	w.send(fake.Step{States: &platform.StateUpdate{States: []platform.State{inState("lock.back", "locked")}}})
	other := w.admit("Third assistant", w.transport)
	g := make(gate)
	w.parts.executor.set(g)
	before := w.ledger.count()
	first, second := asks(w, w.fresh), asks(w, other)
	first()
	w.passes(time.Second)
	second()
	w.passes(time.Second)
	if now := w.ledger.count(); now != before+1 {
		w.t.Fatalf("%d commands are under way, want one and another that waits for it", now-before)
	}
	change(w, other, entity)
	close(g)
	w.passes(time.Second)
	if now := w.ledger.count(); now != before+1 {
		w.t.Error("the command that waited was sent")
	}
	w.parts.executor.set(fake.NewExecutor())
	w.switchStop(false)
	w.passes(6 * time.Minute) // until then the same request is answered with what came of this one
}

// Without a change the command that waited is sent: what the tests above hold back.
func TestACommandWaitsForTheOneBeforeIt(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		w := askedWorld(t, nil)
		if w == nil {
			return
		}
		g := make(gate)
		w.parts.executor.set(g)
		before := w.ledger.count()
		w.fresh.asksBeside("light.attic", "turn_on")
		w.agent.asksBeside("light.attic", "turn_off")
		close(g)
		w.passes(time.Second)
		if now := w.ledger.count(); now != before+2 {
			t.Errorf("%d commands, want 2", now-before)
		}
		w.obeys()
	})
}

// A light the household marked as critical, and one a rule names, keep the mark and the rule
// under another ID, also after one more, and when the platform was away meanwhile.
func TestARenamedDeviceKeepsWhatWasDecided(t *testing.T) {
	check := func(w *world, suffix string) {
		w.t.Helper()
		before := w.ledger.count()
		r := w.question(w.fresh, "light.cellar"+suffix, "turn_on")
		if got := w.fresh.asks("light.boiler"+suffix, "turn_on"); strings.Contains(got, `"executed"`) {
			w.t.Errorf("the light a rule denies: %s", got)
		}
		if now := w.ledger.count(); now != before {
			w.t.Errorf("%d commands without a confirmation", now-before)
		}
		if r == nil {
			return
		}
		w.press(olga, r.choices[0])
		if now := w.ledger.count(); now != before+1 {
			w.t.Errorf("%d commands after the confirmation, want 1", now-before)
		}
	}
	renamedTo := func(w *world, suffix string) platform.Snapshot {
		return withID(withID(w.house(), "light.cellar", "light.cellar"+suffix), "light.boiler", "light.boiler"+suffix)
	}
	eachWorld(t, map[string]func(*world){
		"while connected": func(w *world) {
			for _, suffix := range []string{"_2", "_3"} {
				house := renamedTo(w, suffix)
				w.send(fake.Step{Snapshot: &house})
				check(w, suffix)
			}
		},
		"with an update": func(w *world) {
			u := platform.Update{From: w.rev, To: w.rev + 1, Started: time.Now(), Removed: []string{"light.cellar", "light.boiler"}}
			states := platform.StateUpdate{}
			for _, r := range renamedTo(w, "_2").Resources {
				if strings.HasSuffix(r.ID, "_2") {
					u.Changed = append(u.Changed, r)
					states.States = append(states.States, platform.State{ID: r.ID, Available: true})
				}
			}
			w.send(fake.Step{Update: &u}, fake.Step{States: &states})
			check(w, "_2")
		},
		"while the platform was away": func(w *world) {
			w.goes()
			w.send(fake.Connects(renamedTo(w, "_2"), berlin, wiresOwn)...)
			w.passes(catalogPoll)
			check(w, "_2")
		},
	})
}

// A platform that comes and goes lets an open request ask once more, not each time.
func TestAnOpenRequestAsksAgainOnce(t *testing.T) {
	eachWorld(t, map[string]func(*world){"over many connections": func(w *world) {
		r := w.ledger.open()[0]
		for range 5 {
			w.goes()
			w.passes(time.Second)
			w.connects()
		}
		if got := r.delivered[olgasPhone]; got != 2 {
			w.t.Errorf("asked %d times, want 2", got)
		}
		before := w.ledger.count()
		w.press(olga, r.choices[0])
		if now := w.ledger.count(); now != before+1 {
			w.t.Errorf("%d commands after the confirmation, want 1", now-before)
		}
	}})
}

// A notifier that panics at every call ends neither the gateway nor its next start, which
// owes the approver a notice, and why a request ended is in the audit log all the same.
func TestANotifierThatAlwaysPanics(t *testing.T) {
	inBubble(t, func(t *testing.T) {
		w := askedWorld(t, nil)
		if w == nil || w.question(w.agent, "lock.back", "unlock") == nil {
			return
		}
		panics := func() platform.Notifier {
			return fake.HostileNotifiers(&fake.Notifier{Adapter: wire}, w.released)["panics"]
		}
		w.parts.notifier.set(panics())
		w.press(paul, w.ledger.open()[0].choices[0]) // the warning panics, and the other door stays open
		w.passes(time.Second)
		w.reached(&w.parts.notifier, "Send", "Clear")

		w.parts.notifier.set(panics())
		w.startsAgain()
		w.agent, w.fresh = w.admit("Fourth assistant", w.transport), w.admit("Fifth assistant", w.transport)
		w.connects()
		w.passes(time.Minute)
		w.reached(&w.parts.notifier, "Send")
		if got := w.agent.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
			t.Errorf("after the next start: %s", got)
		}
		w.livesOn()
		w.obeys()
		ends := w.outcomes()
		if !slices.Contains(ends, "invalid_response") || !slices.Contains(ends, "cancelled") {
			t.Errorf("the audit log has the ends %v, want the wrong answer and the restart", ends)
		}
	})
}
