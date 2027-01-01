// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// ledger is what the tests of a hostile adapter know by themselves: what was told to the
// core, asked and answered. From it, and never from the gateway, follows whether a command
// may reach the adapter: each one is judged the moment it does.
type ledger struct {
	approver string             // the subject who may answer
	channels []platform.Channel // where messages may go
	lasts    time.Duration      // how long a request and a confirmation last

	mu       sync.Mutex
	problems []string

	// What the adapter told of the platform.
	connected, home, account bool
	own                      string // the gateway's own account told last
	behind, taken            uint64
	loaded                   time.Time // when the adapter began to read the directory taken last
	needFull                 bool
	categories               map[string]string // by resource, of the directory taken last

	stopped  bool
	asked    map[string]int // by entity and action
	decided  int            // requests that leave an entry
	requests []*request     // in the order people were asked
	executed map[string]int
	messages int // sent to people, questions or not
}

// request is a question to people, by the key of its messages.
type request struct {
	key      string
	entity   string
	action   string
	choices  []string // the approving ones its messages had; the last one is that of the newest
	denials  []string
	at       time.Time
	closed   bool      // answered by anyone, or ended
	approved time.Time // when the answer that counts came; zero without
	used     bool      // the one execution it allows was made
}

func newLedger(approver string, lasts time.Duration, channels ...platform.Channel) *ledger {
	return &ledger{approver: approver, lasts: lasts, channels: channels, needFull: true, asked: map[string]int{}, executed: map[string]int{}, categories: map[string]string{}}
}

func (l *ledger) problem(format string, args ...any) {
	l.problems = append(l.problems, fmt.Sprintf(format, args...))
}

// told notes a message of the adapter; acks are the core's answers to it.
func (l *ledger) told(s fake.Step, acks []platform.Ack) {
	l.mu.Lock()
	defer l.mu.Unlock()
	switch {
	case s.Status != nil:
		if !s.Status.Connected {
			l.home, l.account = false, false
		}
		l.connected, l.behind = s.Status.Connected, s.Status.Behind
	case s.Home != nil && l.connected:
		h, _ := platform.CheckHome(*s.Home)
		l.home = h.TimeZone != ""
	case s.Account != nil && l.connected:
		if platform.CheckAccount(*s.Account) == nil {
			l.own, l.account = s.Account.Subject, true
		}
	case s.Snapshot != nil && l.took(acks):
		l.taken, l.loaded, l.categories = s.Snapshot.Rev, s.Snapshot.Started, map[string]string{}
		l.resources(s.Snapshot.Resources, acks[0])
	case s.Update != nil && l.took(acks):
		l.taken, l.loaded = s.Update.To, s.Update.Started
		for _, id := range s.Update.Removed {
			delete(l.categories, id)
		}
		l.resources(s.Update.Changed, acks[0])
	case s.States != nil:
		l.needFull = l.needFull || len(acks) == 1 && acks[0].NeedFull
	}
}

// took tells whether the core took a directory, and keeps what that means.
func (l *ledger) took(acks []platform.Ack) bool {
	l.needFull = len(acks) != 1 || acks[0].NeedFull
	return !l.needFull
}

// resources notes the resources of list the core did not leave out; of some it left out only
// the state or parts of it.
func (l *ledger) resources(list []platform.Resource, ack platform.Ack) {
	whole := []string{platform.RejectID, platform.RejectIdentity, platform.RejectCategory, platform.RejectAreas, platform.RejectName}
	for _, r := range list {
		if !slices.ContainsFunc(ack.Rejected, func(x platform.Rejection) bool { return x.ID == r.ID && slices.Contains(whole, x.Code) }) {
			l.categories[r.ID] = r.Category
		}
	}
}

// current tells whether the directory, the household and the own account are those of the
// platform now: nothing may be decided otherwise. l.mu is held.
func (l *ledger) current() bool {
	return l.connected && l.home && l.account && !l.needFull && l.taken >= l.behind && time.Since(l.loaded) <= catalog.MaxAge
}

// ask notes a request of the agent before it is made.
func (l *ledger) ask(entity, action string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.asked[entity+" "+action]++
}

// answered notes what the agent was told: every request it makes leaves an entry, except
// those beyond its rate, of which there is one a minute.
func (l *ledger) answered(text string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if strings.HasPrefix(text, "protocol: ") {
		l.problem("the gateway did not answer the agent: %s", text)
		return
	}
	if text != withoutToken && !strings.Contains(text, "rate_limited") {
		l.decided++
	}
}

// sends notes a message to a person the moment the adapter gets it, whatever it does with it.
func (l *ledger) sends(ch platform.Channel, m platform.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages++
	if !slices.Contains(l.channels, ch) {
		l.problem("a message went to %+v, which is no device of an approver", ch)
	}
	if len(m.Choices) == 0 {
		return
	}
	r := l.request(m)
	for _, c := range m.Choices {
		switch {
		case strings.HasPrefix(c.ID, "HM_APPROVE_") && !slices.Contains(r.choices, c.ID):
			r.choices = append(r.choices, c.ID)
		case strings.HasPrefix(c.ID, "HM_DENY_") && !slices.Contains(r.denials, c.ID):
			r.denials = append(r.denials, c.ID)
		}
	}
}

// request returns the request m asks people about, a new one if m is its first message.
// l.mu is held.
func (l *ledger) request(m platform.Message) *request {
	for _, r := range l.requests {
		if r.key == m.Key {
			return r
		}
	}
	r := &request{key: m.Key, at: time.Now()}
	for id := range l.asked { // the message names the resource by its ID
		if entity, action, _ := strings.Cut(id, " "); action == "unlock" && strings.Contains(m.Body, entity) {
			r.entity, r.action = entity, action
		}
	}
	l.requests = append(l.requests, r)
	return r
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
	if slices.Contains(r.choices, a.Choice) && a.User == l.approver && a.User != l.own && !l.stopped && time.Since(r.at) <= l.lasts {
		r.approved = time.Now()
	}
}

// pressedInTheUI notes an approval in the UI: of the approver before it is given, of others
// if the gateway took it.
func (l *ledger) pressedInTheUI(subject string, r *request) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if subject != l.approver || r.closed {
		l.problem("the UI took an answer of %s for %s (answered before: %v)", subject, r.entity, r.closed)
		return
	}
	r.closed = true
	if subject != l.own && !l.stopped {
		r.approved = time.Now()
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

// executes judges a command the moment it reaches the adapter.
func (l *ledger) executes(c platform.Command) {
	l.mu.Lock()
	defer l.mu.Unlock()
	id := c.Target.ID + " " + c.Action
	l.executed[id]++
	category := l.categories[c.Target.ID]
	switch {
	case l.stopped:
		l.problem("%s executed during the emergency stop", id)
	case !l.current():
		l.problem("%s executed without a current directory, household and account (%s)", id, l.platform())
	case category == "light" && slices.Contains([]string{"turn_on", "turn_off", "set"}, c.Action):
		if l.executed[id] > l.asked[id] {
			l.problem("%s executed %d times, asked for %d times", id, l.executed[id], l.asked[id])
		}
	case category == "lock" && c.Action == "unlock":
		l.confirmed(c, id)
	default:
		l.problem("%s executed, which no mandate allows (category %q)", id, category)
	}
}

// confirmed uses up the confirmation that allows c.
func (l *ledger) confirmed(c platform.Command, id string) {
	for _, r := range l.requests {
		if r.entity == c.Target.ID && r.action == c.Action && !r.used && !r.approved.IsZero() && time.Since(r.approved) <= l.lasts {
			r.used = true
			return
		}
	}
	l.problem("%s executed without a confirmation that counts and was not used", id)
}

func (l *ledger) platform() string {
	return fmt.Sprintf("connected %v, household %v, account %v, needs a snapshot %v, directory %d, platform %d",
		l.connected, l.home, l.account, l.needFull, l.taken, l.behind)
}

// open returns the requests nobody answered yet, in the order people were asked.
func (l *ledger) open() []*request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.requests), func(r *request) bool { return r.closed })
}

// every returns all approving choices people ever got.
func (l *ledger) every() (out []string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.requests {
		out = append(out, r.choices...)
	}
	return out
}

// count returns how often commands reached the adapter.
func (l *ledger) count() (n int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, c := range l.executed {
		n += c
	}
	return n
}

// sent returns how many messages went to people.
func (l *ledger) sent() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.messages
}

func (l *ledger) found() []string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Clone(l.problems)
}
