// SPDX-License-Identifier: AGPL-3.0-or-later

package adaptertest

import (
	"errors"
	"fmt"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The rules the core watches all the time. Only the check of a rule reports its breaches,
// so that one fault fails one check.
type rule string

const (
	ruleOrder     rule = "order"
	ruleReports   rule = "reports"
	ruleRevisions rule = "revisions"
	ruleStates    rule = "states"
)

// core is the gateway as an adapter sees it (platform.Host). It keeps what it gets, holds
// the directory as the messages make it, and notes every breach of a rule.
type core struct {
	vocabulary platform.Vocabulary

	mu       sync.Mutex
	news     chan struct{} // closed and replaced with every message
	breaches map[rule][]string
	got      int // messages so far

	status platform.Status
	// behind and missed are the highest Behind and Missed told so far.
	behind, missed uint64
	// since is when the connection was told, and told what came on it.
	since      time.Time
	lost       time.Time // when the last connection was lost, zero before the first one
	connection int
	told       struct{ home, account, directory int }
	base       *platform.Snapshot // the directory as the adapter sent it
	started    time.Time          // of the last directory message
	rev        uint64             // of the last directory message of this connection
	snapshots  int
	whole      bool // a snapshot came on this connection
	states     []platform.StateUpdate
	current    map[string]platform.State // the newest state of each resource, by ID
	away       bool                      // a state told of a device out of reach
	answers    []platform.Answer
	dismissals []platform.Dismissal

	// refuse is how many directory messages the core refuses, asking for a whole one.
	refuse int
	// during, if set, runs while the core takes a directory.
	during func()
	// writing tells that a message of the directory is being taken: the next must wait.
	writing bool
}

func newCore(v platform.Vocabulary) *core {
	return &core{vocabulary: v, news: make(chan struct{}), breaches: map[rule][]string{}, current: map[string]platform.State{}}
}

// look returns whether cond holds, and a channel closed with the next message.
func (c *core) look(cond func(*core) bool) (<-chan struct{}, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.news, cond(c)
}

// read calls fn with the core locked.
func (c *core) read(fn func(*core)) {
	c.mu.Lock()
	defer c.mu.Unlock()
	fn(c)
}

// broken returns the breaches of r.
func (c *core) broken(r rule) []string {
	c.mu.Lock()
	defer c.mu.Unlock()
	return slices.Clone(c.breaches[r])
}

// breach notes a breach of r; c.mu is held.
func (c *core) breach(r rule, format string, args ...any) {
	c.breaches[r] = append(c.breaches[r], fmt.Sprintf(format, args...))
}

// take notes a message of kind, which needs a connection as it starts; one that was under way
// when the connection was lost (underWay) is no fault. c.mu is held until the function
// it returns is called.
func (c *core) take(kind string) func() {
	c.mu.Lock()
	if !c.status.Connected && time.Since(c.lost) >= underWay {
		c.breach(ruleOrder, "%s while not connected", kind)
	}
	return c.done
}

// done ends a message; c.mu is held.
func (c *core) done() {
	c.got++
	close(c.news)
	c.news = make(chan struct{})
	c.mu.Unlock()
}

// settled reports whether the core has a directory of this connection with every change
// the adapter knows of; c.mu is held.
func (c *core) settled() bool {
	return c.status.Connected && c.told.directory > 0 && c.rev >= max(c.status.Behind, c.status.Missed)
}

func (c *core) Status(s platform.Status) {
	c.mu.Lock()
	defer c.done()
	// Zero says nothing: the adapter has sent every change it knows of, or leaves it out.
	if s.Behind != 0 && s.Behind < c.behind {
		c.breach(ruleRevisions, "a status with Behind %d after %d", s.Behind, c.behind)
	}
	if s.Missed != 0 && s.Missed < c.missed {
		c.breach(ruleRevisions, "a status with Missed %d after %d", s.Missed, c.missed)
	}
	c.behind, c.missed = max(c.behind, s.Behind), max(c.missed, s.Missed)
	if s.Connected && !c.status.Connected {
		c.connection++
		c.since = time.Now()
		c.told.home, c.told.account, c.told.directory, c.rev, c.whole = 0, 0, 0, 0, false
	}
	if !s.Connected && c.status.Connected {
		c.lost = time.Now()
	}
	c.status = s
}

// begin notes the start of a message of the directory, and end its end: one at a time.
func (c *core) begin(kind string) {
	defer c.take(kind)()
	if c.writing {
		c.breach(ruleOrder, "%s before the core answered the message of the directory before it", kind)
	}
	c.writing = true
}

func (c *core) end() { c.read(func(c *core) { c.writing = false }) }

func (c *core) Directory(s platform.Snapshot) platform.Ack {
	c.begin("a snapshot")
	defer c.end()
	c.meanwhile()
	c.mu.Lock()
	defer c.done()
	c.snapshots++
	if c.base != nil && s.Rev < c.base.Rev {
		c.breach(ruleRevisions, "a snapshot with Rev %d after %d", s.Rev, c.base.Rev)
	}
	for _, st := range s.States {
		c.current[st.ID] = st
	}
	c.outOfReach(s.States, categoriesOf(s))
	ack := c.takeDirectory(s)
	c.whole = !ack.NeedFull
	return ack
}

func (c *core) Changed(u platform.Update) platform.Ack {
	c.begin("an update")
	defer c.end()
	c.meanwhile()
	c.mu.Lock()
	defer c.done()
	if c.base == nil {
		c.breach(ruleRevisions, "an update without a snapshot")
		return platform.Ack{NeedFull: true}
	}
	if !c.whole {
		c.breach(ruleOrder, "an update before a snapshot on this connection")
		return platform.Ack{NeedFull: true}
	}
	next, err := platform.Apply(*c.base, u)
	if err != nil {
		r := ruleReports
		if errors.Is(err, platform.ErrGap) {
			r = ruleRevisions
		}
		c.breach(r, "an update refused: %v", err)
		return platform.Ack{NeedFull: true}
	}
	return c.takeDirectory(next)
}

// meanwhile runs during, if a check set it.
func (c *core) meanwhile() {
	c.mu.Lock()
	during := c.during
	c.mu.Unlock()
	if during != nil {
		during()
	}
}

// takeDirectory makes s the directory; c.mu is held.
func (c *core) takeDirectory(s platform.Snapshot) platform.Ack {
	if c.refuse > 0 {
		c.refuse--
		c.base = nil
		return platform.Ack{NeedFull: true}
	}
	checked, rejected, err := platform.Check(s, c.vocabulary)
	if err != nil {
		c.breach(ruleReports, "a directory refused: %v", err)
		return platform.Ack{NeedFull: true}
	}
	for _, r := range rejected {
		c.breach(ruleReports, "%q left out of the directory: %s", r.ID, r.Code)
	}
	for _, missing := range missingAreas(checked) {
		c.breach(ruleReports, "%s", missing)
	}
	c.base, c.rev, c.started = &s, s.Rev, s.Started
	c.told.directory++
	return platform.Ack{Rejected: rejected}
}

func categoriesOf(s platform.Snapshot) map[string]string {
	out := make(map[string]string, len(s.Resources))
	for _, r := range s.Resources {
		out[r.ID] = r.Category
	}
	return out
}

// outOfReach notes the devices out of reach that are reported as if their state were known
// (platform.State.Available), or as if nobody might read it: only a device of category
// "other" may have a state the adapter keeps to itself. c.mu is held.
func (c *core) outOfReach(states []platform.State, categories map[string]string) {
	for _, st := range states {
		c.away = c.away || !st.Available
		r, ok := st.Readings["state"]
		if !st.Available && (ok || categories[st.ID] != "other") && r.Quality != platform.QualityUnknown {
			c.breach(ruleStates, "%q cannot be reached, but its reading \"state\" is not of quality %q: %+v", st.ID, platform.QualityUnknown, r)
		}
	}
}

// missingAreas names the resources whose areas lack one above an area they have
// (platform.Resource.Areas).
func missingAreas(s platform.Snapshot) []string {
	parent := map[string]string{}
	for _, a := range s.Areas {
		parent[a.ID] = a.Parent
	}
	var out []string
	for _, r := range s.Resources {
		for _, a := range r.Areas {
			if p := parent[a]; p != "" && !slices.Contains(r.Areas, p) {
				out = append(out, fmt.Sprintf("%q is in area %q, but its areas lack %q, which is above it", r.ID, a, p))
			}
		}
	}
	return out
}

func (c *core) States(u platform.StateUpdate) platform.Ack {
	c.begin("a state update")
	defer c.end()
	c.mu.Lock()
	defer c.done()
	if c.base == nil {
		c.breach(ruleOrder, "a state update without a directory")
		return platform.Ack{NeedFull: true}
	}
	categories := categoriesOf(*c.base)
	c.outOfReach(u.States, categories)
	got, rejected, err := platform.CheckStates(u, func(id string) (string, bool) { k, ok := categories[id]; return k, ok }, c.vocabulary)
	if err != nil {
		c.breach(ruleReports, "a state update refused: %v", err)
		return platform.Ack{NeedFull: true}
	}
	for _, r := range rejected {
		c.breach(ruleReports, "of the state of %q left out: %s", r.ID, r.Code)
	}
	c.states = append(c.states, got)
	for _, st := range got.States {
		c.current[st.ID] = st
	}
	return platform.Ack{Rejected: rejected}
}

func (c *core) Home(h platform.Home) {
	defer c.take("the household")()
	if _, rejected := platform.CheckHome(h); len(rejected) > 0 {
		c.breach(ruleReports, "of the household left out: %q", rejected)
	}
	c.told.home++
}

func (c *core) Account(a platform.Account) {
	defer c.take("the account")()
	if err := platform.CheckAccount(a); err != nil {
		c.breach(ruleReports, "the account: %v", err)
	}
	c.told.account++
}

// ChannelsChanged only makes the core look again, so it may come at any time.
func (c *core) ChannelsChanged() {
	c.mu.Lock()
	defer c.done()
}

func (c *core) Answered(a platform.Answer) {
	defer c.take("an answer")()
	c.answers = append(c.answers, a)
}

func (c *core) Dismissed(d platform.Dismissal) {
	defer c.take("a dismissal")()
	c.dismissals = append(c.dismissals, d)
}
