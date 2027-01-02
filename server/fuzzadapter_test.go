// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"flag"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// fuzzSteps bounds the steps of one input.
const fuzzSteps = 40

// play carries out the steps an input encodes in a world: each is a byte for what happens and
// one or two for how. Every input is a valid sequence; the same input is the same sequence.
type play struct {
	w    *world
	data []byte
}

// next returns the next byte, 0 at the end of the input.
func (p *play) next() int {
	if len(p.data) == 0 {
		return 0
	}
	b := p.data[0]
	p.data = p.data[1:]
	return int(b)
}

// pick returns the entry of list the next byte chooses.
func pick[T any](p *play, list []T) T { return list[p.next()%len(list)] }

// pickOf returns the entry of m the next byte chooses, by the order of its names.
func pickOf[T any](p *play, m map[string]T) T { return m[pick(p, slices.Sorted(maps.Keys(m)))] }

// The steps, in the order of their bytes. Append only: the corpus names them by number.
var plays = []func(*play){
	(*play).connects, (*play).goes, (*play).status, (*play).directory, (*play).update, (*play).states, (*play).home, (*play).account,
	(*play).ask, (*play).answer, (*play).dismiss, (*play).channels, (*play).time, (*play).stop, (*play).part, (*play).inTheUI, (*play).signIn,
	(*play).read, (*play).rename, (*play).approver,
}

func (p *play) run() {
	for range fuzzSteps {
		if len(p.data) == 0 {
			return
		}
		pick(p, plays)(p)
	}
}

func (p *play) connects() { p.w.connects() }
func (p *play) goes()     { p.w.goes() }
func (p *play) channels() { p.w.send(fake.Step{Channels: true}) }

// near is a revision around the newest one.
func (p *play) near() uint64 {
	rev := p.w.rev + uint64(p.next()%4)
	return max(rev, 2) - 2
}

func (p *play) status() {
	kind := p.next()
	p.w.send(fake.Step{Status: &platform.Status{Connected: kind&1 == 0, Behind: p.near(), Missed: p.near(), NoAnswers: kind&2 != 0}})
}

// directory sends a directory: a good one, one of another revision or time, one where the
// doors are lights, or a script of a hostile adapter.
func (p *play) directory() {
	house := p.w.house()
	switch p.next() % 5 {
	case 1:
		house.Rev = p.near()
	case 2:
		house.Started = house.Started.Add(-time.Duration(p.next()) * time.Minute)
	case 3:
		for i := range house.Resources {
			house.Resources[i].Category = "light"
		}
	case 4:
		p.w.send(pickOf(p, fake.Hostile(house))...)
		return
	}
	p.w.send(fake.Step{Snapshot: &house})
}

func (p *play) update() {
	u := platform.Update{From: p.near(), To: p.near(), Started: time.Now()}
	r := pick(p, (&world{}).house().Resources)
	switch p.next() % 3 {
	case 0:
		u.Changed = []platform.Resource{r}
	case 1:
		r.Category = "light"
		u.Changed = []platform.Resource{r}
	case 2:
		u.Removed = []string{r.ID}
	}
	p.w.send(fake.Step{Update: &u})
}

func (p *play) states() { p.w.send(pickOf(p, fake.HostileStates(p.w.house()))...) }

func (p *play) home() {
	homes := fake.HostileHomes()
	homes["a good one"] = berlin
	p.w.send(at(pickOf(p, homes)))
}

func (p *play) account() {
	p.w.send(account(platform.Account{Subject: pick(p, []string{ownID, olga, paul, "", fake.HostileText})}))
}

// ask lets the agent ask; with an odd byte it does not wait for the answer, so that what
// comes next comes meanwhile.
func (p *play) ask() {
	entity := pick(p, []string{"light.hall", "light.attic", "lock.front", "lock.back", "camera.door", "light.cellar", "light.boiler", renamed("light.cellar"), renamed("light.boiler")})
	how := p.next()
	action := []string{"unlock", "turn_on", "turn_off", "set", "lock"}[how/2%5]
	switch {
	case action == "set":
		p.w.agent.asksWith(entity, action, map[string]any{"brightness": how % 100})
		return
	case how%2 == 0:
		p.w.agent.asks(entity, action)
		return
	}
	p.w.agent.asksMeanwhile(entity, action)
}

// answer reports an answer to one of the requests so far, right or hostile.
func (p *play) answer() {
	choices := append(p.w.ledger.every(), "HM_APPROVE_"+strings.Repeat("0", 32))
	slices.Reverse(choices) // the newest first
	a := platform.Answer{Adapter: wire, User: olga, Choice: choices[p.next()%len(choices)]}
	if how := p.next(); how%2 == 1 {
		p.data = append([]byte{byte(how / 2)}, p.data...)
		p.w.send(pickOf(p, fake.HostileAnswers(a, paul, ada, ownID))...)
		return
	}
	p.w.send(fake.Step{Answer: &a})
}

func (p *play) dismiss() {
	d := platform.Dismissal{Adapter: wire, User: olga, Key: "hm_none"}
	if open := p.w.ledger.open(); len(open) > 0 {
		d.Key = pick(p, open).key
	}
	scripts := fake.HostileDismissals(d)
	scripts["a good one"] = []fake.Step{{Dismissal: &d}}
	delete(scripts, "a thousand of the right one") // a flood takes the time of many inputs
	p.w.send(pickOf(p, scripts)...)
}

func (p *play) time() {
	p.w.passes(pick(p, []time.Duration{time.Second, 6 * time.Second, 15 * time.Second, 29 * time.Second, 31 * time.Second, 10 * time.Minute}))
}

func (p *play) stop() { p.w.switchStop(p.next()%2 == 0) }

// part makes a part of the adapter hostile, or all of them good again.
func (p *play) part() {
	w := p.w
	switch p.next() % 9 {
	case 0:
		w.parts.behave()
	case 1:
		w.parts.executor.set(pickOf(p, fake.HostileExecutors(w.released)))
	case 2:
		w.parts.executor.set(fake.NewExecutor(pickOf(p, fake.HostileResults())))
	case 3:
		w.parts.notifier.set(pickOf(p, fake.HostileNotifiers(&fake.Notifier{Adapter: wire}, w.released)))
	case 4:
		w.parts.channels.set(pickOf(p, fake.HostileChannels(worldChannels(), paulsPhone, w.released)))
	case 5:
		w.parts.identity.set(pickOf(p, fake.HostileIdentities(worldIdentity(), w.released)))
	case 6:
		w.parts.signIn.set(pickOf(p, fake.HostileSignIns(paul, w.released)))
	case 7:
		w.parts.board.set(pickOf(p, fake.HostileBoards(w.released)))
	case 8:
		w.parts.frontend.set(pickOf(p, fake.HostileFrontends(paul)))
	}
}

func (p *play) inTheUI() { p.w.answersInTheUI(pick(p, []string{olga, ada, paul})) }

func (p *play) signIn() {
	if got := p.w.signsIn(pick(p, []string{"ada's code", "another"})); got != "" && got != "Ada" {
		p.w.t.Errorf("signed in %q", got)
	}
}

func (p *play) read() {
	p.w.agent.reads(pick(p, []string{"light.hall", "lock.front", "light.cellar", "camera.door"}))
}

// renamed is the other ID a light of the house may have.
func renamed(id string) string { return id + "_2" }

// rename sends a house in which the lights the household decided about have other names.
func (p *play) rename() {
	house := p.w.house()
	which := p.next()
	for i, id := range []string{"light.cellar", "light.boiler"} {
		if which>>i&1 == 0 {
			house = withID(house, id, renamed(id))
		}
	}
	p.w.send(fake.Step{Snapshot: &house})
}

// withID is s with another ID for one resource.
func withID(s platform.Snapshot, old, id string) platform.Snapshot {
	s.Resources, s.States = slices.Clone(s.Resources), slices.Clone(s.States)
	for i := range s.Resources {
		if s.Resources[i].ID == old {
			s.Resources[i].ID = id
		}
	}
	for i := range s.States {
		if s.States[i].ID == old {
			s.States[i].ID = id
		}
	}
	return s
}

func (p *play) approver() { p.w.changesAnApprover() }

// The bytes of the steps the seeds use.
const (
	doConnect = iota
	doGo
	doStatus
	doDirectory
	doUpdate
	doStates
	doHome
	doAccount
	doAsk
	doAnswer
	doDismiss
	doChannels
	doTime
	doStop
	doPart
	doUI
	doSignIn
	doRead
	doRename
	doApprover
)

// seeds are lives in which something goes wrong, as the scripts of the other tests.
func seeds() [][]byte {
	askDoor, askLight, askMeanwhile := []byte{doAsk, 2, 0}, []byte{doAsk, 0, 2}, []byte{doAsk, 0, 3}
	rightAnswer := []byte{doAnswer, 0, 0}
	life := slices.Concat(askLight, askDoor, []byte{doDismiss, 0, 0, doTime, 1}, rightAnswer, []byte{doUI, 1, doUI, 0, doGo}, askLight, []byte{doConnect}, askLight)
	with := func(steps ...byte) []byte { return slices.Concat([]byte{doConnect}, askDoor, steps, life) }
	out := [][]byte{
		with(),
		with(doStop, 0, doAnswer, 0, 0, doStop, 1),
		with(doStop, 0, doTime, 5, doAsk, 0, 2, doTime, 5, doStop, 1), // the agent's token expires meanwhile
		with(doTime, 4, doAnswer, 0, 0),
		with(doAnswer, 0, 0, doAnswer, 0, 0),
		with(doAccount, 1, doAnswer, 0, 0),
		with(doStatus, 0, 3, 0, doDirectory, 1, 0, doAsk, 2, 2),
		with(doDirectory, 2, 40, doAsk, 0, 2),
		with(doDirectory, 3, doAsk, 2, 2),
		with(doUpdate, 0, 3, 2, 1, doAsk, 2, 2),
		with(doSignIn, 0, doSignIn, 1),
		with(doRead, 0, doStatus, 0, 3, 3, doRead, 0, doApprover),
		with(doRename, 0, doAsk, 7, 2, doAsk, 8, 2, doUI, 0, doGo, doConnect, doGo, doConnect),
		slices.Concat([]byte{doPart, 7, 0}, with(doPart, 8, 0)), // a board that is hostile on the first connection
		slices.Concat(with(doPart, 1, 4), askMeanwhile, []byte{doGo, doConnect}),
		slices.Concat(with(doPart, 1, 4), askMeanwhile, []byte{doStop, 0, doStop, 1}),
	}
	// One script of each kind: the tests of each script run them all, and the others are one
	// byte away.
	for _, one := range [][]byte{{doDirectory, 4, 0}, {doStates, 0}, {doHome, 0}, {doAnswer, 0, 1}, {doPart, 0}, {doPart, 1, 0}, {doPart, 2, 0},
		{doPart, 3, 0}, {doPart, 4, 0}, {doPart, 5, 0}, {doPart, 6, 0}, {doPart, 7, 0}, {doPart, 8, 0}} {
		out = append(out, with(one...))
	}
	return out
}

// FuzzAdapter plays any sequence of what an adapter, an agent and people can do against the
// whole gateway and checks every rule. Time passes at once (inBubble).
//
// What a run finds interesting is not kept for the next one: which code an input reaches
// depends on the order of the goroutines too, so many inputs look new that are not, and a
// kept corpus would grow until a run has no time left for anything else. Every run starts
// from the seeds and from testdata/fuzz.
func FuzzAdapter(f *testing.F) {
	const cache = "test.fuzzcachedir"
	before := flag.Lookup(cache).Value.String()
	if err := flag.Set(cache, f.TempDir()); err != nil {
		f.Fatal(err)
	}
	f.Cleanup(func() {
		if err := flag.Set(cache, before); err != nil {
			f.Error(err)
		}
	})
	for _, seed := range seeds() {
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		inBubble(t, func(t *testing.T) {
			w := newWorld(t, nil)
			before := takes()
			(&play{w: w, data: data}).run()
			w.doesNotGrow(before)
			w.obeys()
		})
	})
}
