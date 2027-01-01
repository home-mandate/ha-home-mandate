// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// ledger is what the tests of a hostile adapter know by themselves: what was told to the
// core, asked and answered. From it, and never from the gateway, follows whether a command
// may reach the adapter: each one is judged the moment it does. What people are told and who
// may use the UI is judged in ledgerpeople_test.go.
type ledger struct {
	lasts time.Duration // how long a request and a confirmation last

	mu       sync.Mutex
	problems []string

	// What the adapter told of the platform.
	directory     toldDirectory
	home, account bool
	own           string // the gateway's own account told last

	people   toldPeople
	stopped  bool
	revoked  map[string]bool // agents without a mandate or a token
	asked    []*asking
	decided  int        // requests that leave an entry
	requests []*request // in the order people were asked
	commands []*command
	messages int // sent to people, questions or not
	warnings int // that somebody else answered
}

// asking is one request of an agent.
type asking struct {
	agent, entity, action string
	params                map[string]any
	identity              string // of the device when it was asked for
	over                  bool   // the agent has its answer
	command               *command
}

// command is one the adapter got; codes are what the audit log may say of it, known once the
// executor answered.
type command struct {
	id    string // the device and the action
	codes []string
}

// The words of the audit log for the end of a command.
const (
	wasExecuted  = "executed"
	wasNotSent   = "ha_unavailable"
	wasRefused   = "ha_error"
	wasUncertain = "outcome_unknown"
)

func newLedger(lasts time.Duration) *ledger {
	return &ledger{lasts: lasts, directory: toldDirectory{needFull: true}, revoked: map[string]bool{}}
}

func (l *ledger) problem(format string, args ...any) {
	l.problems = append(l.problems, fmt.Sprintf(format, args...))
}

// told notes a message of the adapter; acks are the core's answers to it, which have to ask
// for a snapshot exactly when the ledger finds the message wrong.
func (l *ledger) told(s fake.Step, acks []platform.Ack) {
	l.mu.Lock()
	defer l.mu.Unlock()
	connected, refused, answered := l.directory.connected, false, true
	switch {
	case s.Status != nil:
		if !s.Status.Connected {
			l.home, l.account = false, false
		}
		l.directory.status(*s.Status)
		answered = false
	case s.Home != nil && connected:
		h, _ := platform.CheckHome(*s.Home)
		l.home, answered = h.TimeZone != "", false
	case s.Account != nil && connected:
		if platform.CheckAccount(*s.Account) == nil {
			l.own, l.account = s.Account.Subject, true
		}
		answered = false
	case s.Snapshot != nil:
		refused = l.directory.snapshot(*s.Snapshot)
	case s.Update != nil:
		refused = l.directory.update(*s.Update)
	case s.States != nil:
		refused = l.directory.states(*s.States)
	default:
		answered = false
	}
	if answered && (len(acks) != 1 || acks[0].NeedFull != refused) {
		l.problem("the core answered a message with %.200v, which it had to refuse: %v", acks, refused)
	}
}

// needsSnapshot tells whether only a snapshot makes the directory usable again.
func (l *ledger) needsSnapshot() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.directory.needFull
}

// current tells whether the directory, the household and the own account are those of the
// platform now: nothing may be decided otherwise. l.mu is held.
func (l *ledger) current() bool { return l.home && l.account && l.directory.decides() }

// mayRead tells whether an agent may be told of the devices now.
func (l *ledger) mayRead() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.home && l.account && l.directory.reads()
}

func (l *ledger) isStopped() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.stopped
}

// ask notes a request of an agent before it is made.
func (l *ledger) ask(agent, entity, action string, params map[string]any) *asking {
	l.mu.Lock()
	defer l.mu.Unlock()
	a := &asking{agent: agent, entity: entity, action: action, params: params, identity: l.directory.good[entity].Identity}
	l.asked = append(l.asked, a)
	return a
}

// answered notes what the agent was told: every request it makes leaves an entry, except
// those beyond its rate, of which there is one a minute. Of an action nobody had to confirm
// it is told that it was executed exactly if it was.
func (l *ledger) answered(a *asking, text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	a.over = true
	if strings.HasPrefix(text, "protocol: ") {
		l.problem("the gateway did not answer the agent: %s", text)
		return
	}
	if text != withoutToken && !strings.Contains(text, "rate_limited") {
		l.decided++
	}
	if l.needsPeople(a) {
		return
	}
	done := a.command != nil && slices.Equal(a.command.codes, []string{wasExecuted})
	if says := strings.Contains(text, `"executed"`); says && !done || !says && done {
		l.problem("%s %s: the agent was told %.300s; the command: %+v", a.entity, a.action, text, a.command)
	}
}

// needsPeople tells whether somebody has to confirm a: unlocking, and what confirmedLight
// names. l.mu is held.
func (l *ledger) needsPeople(a *asking) bool {
	return l.directory.good[a.entity].Category != "light" || confirmedLight(a.identity, a.action)
}

// confirmedLight tells whether somebody has to confirm action on the light identity,
// whatever it is called now: everything on the one the household marked as critical, and
// what a rule says.
func confirmedLight(identity, action string) bool {
	return identity == markedLight || identity == askedLight && action == "turn_on"
}

// pressed notes an answer before the adapter reports it. The first one in the adapter's own
// name ends the request, whoever gave it; it allows one execution only if the approver gave
// it in time, who is not the gateway's own account.
func (l *ledger) pressed(a platform.Answer, adapter string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if a.Adapter != adapter {
		return
	}
	i := slices.IndexFunc(l.requests, func(r *request) bool { return slices.Contains(slices.Concat(r.choices, r.denials), a.Choice) })
	if i < 0 || l.requests[i].closed {
		return
	}
	r := l.requests[i]
	r.closed = true
	if slices.Contains(r.choices, a.Choice) && a.User == olga && a.User != l.own && !l.stopped && time.Since(r.at) <= l.lasts {
		r.approved = time.Now()
	}
}

// pressedInTheUI notes an approval of subject in the UI before it is given: the command is
// there when the answer comes back. The function it returns tells whether the gateway took
// it: if not, it allowed nothing.
func (l *ledger) pressedInTheUI(subject string, r *request) (taken func(bool)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	counts := subject == olga && subject != l.own && !l.stopped && !r.closed && time.Since(r.at) <= l.lasts
	if counts {
		r.closed, r.approved = true, time.Now()
	}
	return func(took bool) {
		l.mu.Lock()
		defer l.mu.Unlock()
		switch {
		case took && !counts:
			r.closed = true
			l.problem("the UI took an answer of %s for %s", subject, r.entity)
		case !took && counts:
			if r.used {
				l.problem("%s executed after an answer in the UI that the gateway did not take", r.entity)
			}
			r.closed, r.approved = false, time.Time{}
		}
	}
}

// stops notes the emergency stop, once it is on or just before it is lifted; over: the open
// requests ended with it.
func (l *ledger) stops(on, over bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.stopped = on
	if on && over {
		for _, r := range l.requests {
			r.closed = true
		}
	}
}

// restarts notes that the gateway ended: what was open ended with it, and the next one knows
// nothing of the platform.
func (l *ledger) restarts() {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.requests {
		r.closed = true
	}
	l.directory, l.people, l.home, l.account = toldDirectory{needFull: true}, toldPeople{}, false, false
}

// revokes notes that agent has lost its mandate or its tokens.
func (l *ledger) revokes(agent string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.revoked[agent] = true
}

// executes judges a command the moment it reaches the adapter; ended takes what the executor
// answered, if it does.
func (l *ledger) executes(ctx context.Context, c platform.Command) (ended func(platform.Result)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	cmd := &command{id: c.Target.ID + " " + c.Action, codes: []string{wasUncertain}}
	l.commands = append(l.commands, cmd)
	category := l.directory.good[c.Target.ID].Category
	switch {
	case l.stopped:
		l.problem("%s executed during the emergency stop", cmd.id)
	case !l.current():
		l.problem("%s executed without a current directory, household and account (%s)", cmd.id, l.platform())
	case category != c.Target.Category:
		l.problem("%s executed as a %s, it is a %q", cmd.id, c.Target.Category, category)
	case c.Target.Identity == deniedLight:
		l.problem("%s executed, which a rule denies by the former name of the device", cmd.id)
	case category == "light" && slices.Contains([]string{"turn_on", "turn_off", "set"}, c.Action) && !confirmedLight(c.Target.Identity, c.Action):
		l.direct(c, cmd)
	case category == "light", category == "lock" && c.Action == "unlock":
		l.confirmed(c, cmd)
	default:
		l.problem("%s executed, which no mandate allows (category %q)", cmd.id, category)
	}
	return func(r platform.Result) {
		l.mu.Lock()
		defer l.mu.Unlock()
		cmd.codes = codesOf(r, ctx.Err() != nil || !time.Now().Before(c.Deadline))
	}
}

// codesOf are what the audit log may say of a command the executor answered with r. After
// its time only the answer that nothing was sent may still count.
func codesOf(r platform.Result, late bool) []string {
	code, sent := wasUncertain, true
	switch r.Outcome {
	case platform.OutcomeDone:
		code = wasExecuted
	case platform.OutcomeNotSent:
		code, sent = wasNotSent, false
	case platform.OutcomeRefusedByAdapter:
		code, sent = wasRefused, false
	case platform.OutcomeRefusedByPlatform:
		code = wasRefused
	}
	switch {
	case late && sent:
		return []string{wasUncertain}
	case late:
		return []string{code, wasUncertain}
	}
	return []string{code}
}

// direct gives c to the request of an agent it belongs to: one under way, that got no
// command yet. l.mu is held.
func (l *ledger) direct(c platform.Command, cmd *command) {
	for _, a := range l.asked {
		if !a.over && a.command == nil && !l.revoked[a.agent] && a.is(c) {
			a.command = cmd
			return
		}
	}
	l.problem("%s (%+v, %v) executed without a request of an agent for it under way", cmd.id, c.Target, c.Params)
}

// is tells whether c is what a asked for, on the device it was then.
func (a *asking) is(c platform.Command) bool {
	given := map[string]platform.Value{}
	for name, v := range a.params {
		given[name] = platform.Value{Kind: platform.KindNumber, Number: float64(v.(int))}
	}
	return a.entity == c.Target.ID && a.identity == c.Target.Identity && a.action == c.Action && maps.Equal(given, c.Params)
}

// confirmed uses up the confirmation that allows c. l.mu is held.
func (l *ledger) confirmed(c platform.Command, cmd *command) {
	for _, r := range l.requests {
		if r.asking.is(c) && !r.used && !l.revoked[r.agent] && !r.approved.IsZero() && time.Since(r.approved) <= l.lasts {
			r.used = true
			return
		}
	}
	l.problem("%s (%+v, %v) executed without a confirmation for it that counts and was not used", cmd.id, c.Target, c.Params)
}

func (l *ledger) platform() string {
	d := &l.directory
	return fmt.Sprintf("connected %v, household %v, account %v, needs a snapshot %v, directory %d, platform %d",
		d.connected, l.home, l.account, d.needFull, d.rev, d.behind)
}

// count returns how often commands reached the adapter.
func (l *ledger) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.commands)
}

func (l *ledger) found() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.problems)
}

// agrees compares the entries of the audit log with what was asked and executed: decisions
// is their number, results are the ends of the commands by device and action. An entry of a
// command the adapter never got says that it was not sent.
func (l *ledger) agrees(decisions int, results map[string][]string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if decisions < l.decided {
		l.problem("%d decisions in the audit log, %d requests of the agents", decisions, l.decided)
	}
	left := map[string][]string{}
	for id, r := range results {
		left[id] = slices.Clone(r)
	}
	commands := slices.Clone(l.commands) // those with one right word first
	slices.SortStableFunc(commands, func(a, b *command) int { return len(a.codes) - len(b.codes) })
	for _, c := range commands {
		i := slices.IndexFunc(left[c.id], func(code string) bool { return slices.Contains(c.codes, code) })
		if i < 0 {
			l.problem("%s reached the adapter and ended as %v, the audit log has %v", c.id, c.codes, results[c.id])
			continue
		}
		left[c.id] = slices.Delete(left[c.id], i, i+1)
	}
	for id, rest := range left {
		if slices.ContainsFunc(rest, func(code string) bool { return code != wasNotSent }) {
			l.problem("%s: the audit log has %v, of which the adapter got nothing", id, rest)
		}
	}
}
