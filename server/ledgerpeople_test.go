// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"slices"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
	"github.com/home-mandate/ha-home-mandate/platform/textclean"
)

// What the ledger knows of people: whom the adapter calls an administrator, what they were
// asked and how often.

// toldPeople are the platform's people as the adapter told them last.
type toldPeople struct {
	asked int             // the calls so far
	admin map[string]bool // who is an administrator; nil while the adapter does not say
	// until is when the approver was an administrator last; zero while they are one.
	until time.Time
}

// request is a question to people, by the key of its messages.
type request struct {
	*asking
	key       string
	choices   []string // the approving ones its messages had; the last one is that of the newest
	denials   []string
	at        time.Time
	delivered map[platform.Channel]int // how often it reached a phone
	dismissed bool                     // the approver wiped it away
	closed    bool                     // answered by anyone, or ended
	approved  time.Time                // when the answer that counts came; zero without
	used      bool                     // the one execution it allows was made
}

// asksForPeople notes that the core asks who the people are: it forgot the last answer, and
// until it has a new one in time nobody is an administrator.
func (l *ledger) asksForPeople() (answered func([]platform.Person, error)) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.people.asked++
	call, start := l.people.asked, time.Now()
	l.administrators(nil)
	return func(list []platform.Person, err error) {
		l.mu.Lock()
		defer l.mu.Unlock()
		if err != nil || call != l.people.asked || time.Since(start) > people.Timeout+adapterGrace {
			return
		}
		admin := map[string]bool{}
		for _, p := range list { // of two with one subject the later one counts
			admin[p.Subject] = p.Admin && p.Active && platform.ValidSubject(p.Subject)
		}
		l.administrators(admin)
	}
}

// administrators notes who they are now. l.mu is held.
func (l *ledger) administrators(admin map[string]bool) {
	switch was := l.people.admin[olga]; {
	case admin[olga]:
		l.people.until = time.Time{}
	case was:
		l.people.until = time.Now()
	}
	l.people.admin = admin
}

// isAdmin tells whether the newest answer of the adapter makes subject an administrator.
func (l *ledger) isAdmin(subject string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.people.admin[subject]
}

// rings judges a hint on the board, which every user of the platform sees: nothing of what
// is asked, and only while the approver may answer in the UI. They could when the request was
// made; its messages go out first, which may take a while.
func (l *ledger) rings(m platform.Message) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if !l.people.admin[olga] && (l.people.until.IsZero() || time.Since(l.people.until) > deliveryLasts) {
		l.problem("a hint that the UI can answer, while no approver is an administrator")
	}
	for _, a := range l.asked {
		if len(m.Choices) > 0 || strings.Contains(m.Title+m.Body, a.entity) || strings.Contains(m.Title+m.Body, a.agent) {
			l.problem("the hint on the board tells of the request: %+v", m)
			return
		}
	}
}

// deliveryLasts bounds how long the messages of one request are on their way.
const deliveryLasts = 45 * time.Second

// sends judges a message to a person the moment the adapter gets it, whatever it does with
// it; delivered notes that it said the message arrived.
func (l *ledger) sends(ch platform.Channel, m platform.Message) (delivered func()) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages++
	l.clean(m)
	warns := slices.Contains([]string{i18n.T(i18n.DE, i18n.ApprovalInvalidTitle, nil), i18n.T(i18n.EN, i18n.ApprovalInvalidTitle, nil)}, m.Title)
	if warns {
		l.warnings++
	}
	// Ada is an approver of the household, but of no rule of these mandates.
	if ch != olgasPhone && (ch != adasPhone || warns || len(m.Choices) > 0) {
		l.problem("%q went to %+v, which is no device of an approver of it", m.Title, ch)
	}
	if len(m.Choices) == 0 {
		return func() {}
	}
	r := l.request(m)
	if r == nil {
		l.problem("people were asked what no agent asks for: %+v", m)
		return func() {}
	}
	for _, c := range m.Choices {
		switch {
		case strings.HasPrefix(c.ID, "HM_APPROVE_") && !slices.Contains(r.choices, c.ID):
			r.choices = append(r.choices, c.ID)
		case strings.HasPrefix(c.ID, "HM_DENY_") && !slices.Contains(r.denials, c.ID):
			r.denials = append(r.denials, c.ID)
		}
	}
	return func() {
		l.mu.Lock()
		defer l.mu.Unlock()
		r.delivered[ch]++
		// Once, once more after the connection was gone, and once more if it was wiped away.
		most := 2
		if r.dismissed {
			most++
		}
		if r.delivered[ch] > most {
			l.problem("%s was asked %d times about %s", ch.Address, r.delivered[ch], r.entity)
		}
	}
}

// clean judges the text of a message: its lines are the gateway's own, whatever names the
// adapter gave. l.mu is held.
func (l *ledger) clean(m platform.Message) {
	texts := []string{m.Title}
	for _, c := range m.Choices {
		texts = append(texts, c.Label)
	}
	for line := range strings.SplitSeq(m.Body, "\n") {
		texts = append(texts, line)
		if strings.HasPrefix(line, "level=") {
			l.problem("a name made a line of its own in a message: %q", m.Body)
		}
	}
	for _, t := range texts {
		if strings.ContainsFunc(t, textclean.IsHidden) {
			l.problem("a hidden character in a message: %.300q", t)
		}
	}
}

// request returns the request m asks people about; if m is its first message, a new one for
// what an agent asks for just now, nil if none does. l.mu is held.
func (l *ledger) request(m platform.Message) *request {
	for _, r := range l.requests {
		if r.key == m.Key {
			return r
		}
	}
	var of *asking
	for _, a := range l.asked { // the message names the agent and the device; one ID may begin another
		if !a.over && strings.Contains(m.Title, a.agent) && strings.Contains(m.Body, a.entity) && (of == nil || len(a.entity) >= len(of.entity)) {
			of = a
		}
	}
	if of == nil {
		return nil
	}
	r := &request{asking: of, key: m.Key, at: time.Now(), delivered: map[platform.Channel]int{}}
	l.requests = append(l.requests, r)
	return r
}

// wipedAway notes a dismissal before the adapter reports it.
func (l *ledger) wipedAway(s fake.Step) {
	l.mu.Lock()
	defer l.mu.Unlock()
	for _, r := range l.requests {
		if *s.Dismissal == (platform.Dismissal{Adapter: wire, User: olga, Key: r.key}) {
			r.dismissed = true
		}
	}
}

// open returns the requests nobody answered yet, in the order people were asked.
func (l *ledger) open() []*request {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.DeleteFunc(slices.Clone(l.requests), func(r *request) bool { return r.closed || time.Since(r.at) >= l.lasts })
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

// sent returns how many messages went to people.
func (l *ledger) sent() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.messages
}

// warned returns how many messages said that somebody else answered.
func (l *ledger) warned() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.warnings
}
