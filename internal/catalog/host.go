// SPDX-License-Identifier: AGPL-3.0-or-later

package catalog

import (
	"encoding/json"
	"errors"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/spec/vocabulary"
)

// The catalog is the host of the directory adapter. Status may come at any time, also
// while a snapshot or an update is taken.
var _ platform.DirectoryHost = (*Catalog)(nil)

// specVocabulary is the vocabulary of the specification (SPEC-v0 section 5): every
// category with the set of its actions.
type specVocabulary map[string]map[string]bool

var _ platform.Vocabulary = specVocabulary(nil)

// Category reports whether category is in the vocabulary.
func (v specVocabulary) Category(category string) bool {
	_, ok := v[category]
	return ok
}

// Action reports whether category has action.
func (v specVocabulary) Action(category, action string) bool { return v[category][action] }

// vocabularyV0 is the vocabulary of SPEC-v0. An unreadable vocabulary is empty: every
// resource is left out then.
var vocabularyV0 = sync.OnceValue(func() specVocabulary {
	var doc struct {
		Categories map[string]struct {
			Actions map[string]json.RawMessage `json:"actions"`
		} `json:"categories"`
	}
	if err := json.Unmarshal(vocabulary.V0(), &doc); err != nil {
		return nil
	}
	out := make(specVocabulary, len(doc.Categories))
	for c, def := range doc.Categories {
		out[c] = make(map[string]bool, len(def.Actions))
		for a := range def.Actions {
			out[c][a] = true
		}
	}
	return out
})

// maxLoggedRejections bounds the rejected resources one log entry names.
const maxLoggedRejections = 20

// maxLoggedID bounds what the log shows of a rejected resource's ID, in characters.
const maxLoggedID = 100

// loggable returns the first of rejected as the log shows them: the ID of a resource that
// was left out is the adapter's raw text, so control and format characters go and it is cut.
func loggable(rejected []platform.Rejection) []platform.Rejection {
	out := slices.Clone(rejected[:min(len(rejected), maxLoggedRejections)])
	for i := range out {
		out[i].ID = untrusted.Clean(out[i].ID, maxLoggedID)
	}
	return out
}

// Status takes the adapter's status: its connection, and the revision of the newest
// change it knows of. Until a snapshot or update covers that revision, nothing is decided.
func (c *Catalog) Status(st platform.Status) {
	c.mu.Lock()
	defer c.mu.Unlock()
	// A status while disconnected, and the first one after, carry the revision of a lost
	// connection, Missed that of other lost events: nothing is decided on
	// a snapshot before it, and none is read.
	c.fresh = max(c.fresh, st.Missed)
	if !st.Connected || !c.connected {
		c.fresh = max(c.fresh, st.Behind)
	}
	if !c.connected && st.Connected {
		c.since, c.whole = c.now(), false
	}
	if c.rev < c.fresh {
		c.whole = false
	}
	c.connected, c.behind = st.Connected, st.Behind
	c.markBehindLocked()
}

// markBehindLocked keeps behindSince: the time the directory fell behind, zero while it
// is not.
func (c *Catalog) markBehindLocked() {
	switch {
	case c.rev >= c.behind:
		c.behindSince = time.Time{}
	case c.behindSince.IsZero():
		c.behindSince = c.now()
	}
}

// Directory takes a snapshot of the directory. Resources platform.Check leaves out are
// not devices; a snapshot it refuses is not taken: the last one stays, the catalog is not
// ready until a snapshot is taken, and the adapter is asked for one.
func (c *Catalog) Directory(s platform.Snapshot) platform.Ack {
	return c.take(s, true)
}

// Changed takes an update: applied to the last snapshot as the adapter sent it, it is
// taken as that snapshot would be. An update that does not follow it, any update before a
// snapshot that was begun on the newest connection and has every loss, and any after a
// refusal is not taken, and the adapter is asked for a snapshot.
func (c *Catalog) Changed(u platform.Update) platform.Ack {
	c.mu.Lock()
	base, ok := c.sent, c.base && c.whole
	c.mu.Unlock()
	if !ok {
		return c.refuse(platform.ErrGap)
	}
	next, err := platform.Apply(base, u)
	if err != nil {
		return c.refuse(err)
	}
	return c.take(next, false)
}

// States takes a state update: each state checked with platform.CheckStates replaces
// the state of its resource, and a resource that is Gone has no state any more. A state
// CheckStates leaves out as a whole removes the state of its resource as well: an update
// the catalog cannot take must never leave the old state standing. Of a state, invalid
// readings are left out, invalid caps become none. An update refused as a whole asks for
// a snapshot, as the contract says, and changes no state: the states stay as they were,
// but until the snapshot comes the catalog is neither ready nor readable, and nothing is
// decided on them or read; every path that decides or acts checks Ready first, every
// read at least Readable.
//
// Rejections are logged as a warning when those of a resource change, so that an adapter
// that sends the same bad state on every change does not flood the log; otherwise at
// debug level.
func (c *Catalog) States(u platform.StateUpdate) platform.Ack {
	c.mu.Lock()
	checked, rejected, err := platform.CheckStates(u, func(id string) (string, bool) {
		r, ok := c.dir[id]
		return r.Category, ok
	}, vocabularyV0())
	if err != nil {
		c.mu.Unlock()
		return c.refuse(err)
	}
	for _, st := range checked.States {
		c.states[st.ID] = st
		c.deviceLocked(st.ID)
	}
	for _, r := range rejected {
		if _, ok := c.dir[r.ID]; ok && r.Code == platform.RejectState {
			c.dropStateLocked(r.ID)
		}
	}
	for _, id := range checked.Gone {
		if _, ok := c.dir[id]; ok {
			c.removed = true
		}
		c.dropStateLocked(id)
	}
	c.sent.States = sentStates(c.sent.States, u, checked.States)
	news := c.newRejectionsLocked(u, rejected)
	c.mu.Unlock()
	switch {
	case len(news) > 0:
		c.log.Warn("states or parts of them left out", "count", len(news),
			"rejected", loggable(news))
	case len(rejected) > 0:
		c.log.Debug("states or parts of them left out, as before", "count", len(rejected))
	}
	return platform.Ack{Rejected: rejected}
}

// newRejectionsLocked records the rejections of the resources u names and returns those
// of the resources whose rejections changed and are not none. Only resources of the
// directory are recorded; the rejections of others are no news. The caller holds the lock.
func (c *Catalog) newRejectionsLocked(u platform.StateUpdate, rejected []platform.Rejection) []platform.Rejection {
	codes := map[string][]string{}
	for _, r := range rejected {
		codes[r.ID] = append(codes[r.ID], r.Code)
	}
	for _, st := range u.States {
		if _, ok := c.dir[st.ID]; ok && codes[st.ID] == nil {
			delete(c.stateRejections, st.ID)
		}
	}
	for _, id := range u.Gone {
		delete(c.stateRejections, id)
	}
	var news []platform.Rejection
	for _, r := range rejected {
		if _, ok := c.dir[r.ID]; !ok {
			continue
		}
		now := codes[r.ID]
		slices.Sort(now)
		if !slices.Equal(c.stateRejections[r.ID], now) {
			news = append(news, r)
		}
	}
	for id, now := range codes {
		if _, ok := c.dir[id]; ok {
			c.stateRejections[id] = slices.Compact(now)
		}
	}
	return news
}

// dropStateLocked removes the state of id, and so its device. The caller holds the lock.
func (c *Catalog) dropStateLocked(id string) {
	delete(c.states, id)
	c.deviceLocked(id)
}

// sentStates returns states, the states of the last snapshot as sent and of the state
// updates since, with every state u names replaced by its checked state (checked, which
// CheckStates copied): the base of the next update (platform.Apply). A state left out as a
// whole, or gone, has none there, as in the catalog; checked has only resources of the
// directory, so the base cannot grow.
func sentStates(states []platform.State, u platform.StateUpdate, checked []platform.State) []platform.State {
	replaced := make(map[string]bool, len(u.States)+len(u.Gone))
	for _, st := range u.States {
		replaced[st.ID] = true
	}
	for _, id := range u.Gone {
		replaced[id] = true
	}
	out := slices.DeleteFunc(slices.Clone(states), func(st platform.State) bool { return replaced[st.ID] })
	return append(out, checked...)
}

// refuse keeps the last snapshot and makes the catalog not ready until a snapshot is
// taken. err is logged by its kind, never with what the adapter sent.
func (c *Catalog) refuse(err error) platform.Ack {
	c.mu.Lock()
	c.needFull, c.base = true, false
	c.mu.Unlock()
	c.log.Error("directory refused, asking the adapter for a snapshot", "reason", refusal(err))
	return platform.Ack{NeedFull: true}
}

// refusal names why a snapshot or update was refused.
func refusal(err error) string {
	for _, known := range []struct {
		err  error
		name string
	}{
		{platform.ErrDuplicateID, "duplicate id"}, {platform.ErrDuplicateIdentity, "duplicate identity"},
		{platform.ErrDuplicateState, "duplicate state"},
		{platform.ErrAreas, "invalid areas"}, {platform.ErrNoTime, "no time"}, {platform.ErrTooLarge, "too large"},
		{platform.ErrGap, "gap"}, {platform.ErrUpdate, "invalid update"},
	} {
		if errors.Is(err, known.err) {
			return known.name
		}
	}
	return "unknown"
}

// take checks s and puts it in force: the renames it brings first, then its resources,
// areas and states; a resource without a state in it is no device until a state comes.
// snapshot tells that the adapter sent all of s, not an update that made it.
// OnRefresh's function runs afterwards, outside the lock.
func (c *Catalog) take(s platform.Snapshot, snapshot bool) platform.Ack {
	checked, rejected, err := platform.Check(s, vocabularyV0())
	if err != nil {
		return c.refuse(err)
	}
	c.mu.Lock()
	// Renames while the events were missed (an outage, a restart) are found by the
	// identities, and take effect before the new IDs become visible.
	if c.aliases != nil {
		for _, rn := range c.aliases.Observe(checked.Resources) {
			c.holdLocked(rn)
		}
	}
	c.dir = make(map[string]platform.Resource, len(checked.Resources))
	for _, r := range checked.Resources {
		c.dir[r.ID] = r
	}
	c.setAreasLocked(checked.Areas)
	c.states = make(map[string]platform.State, len(checked.States))
	for _, st := range checked.States {
		c.states[st.ID] = st
	}
	c.devices = make(map[string]Device, len(c.dir))
	for id := range c.dir {
		c.deviceLocked(id)
	}
	c.has, c.needFull, c.rev, c.removed = true, false, checked.Rev, false
	c.loaded = checked.Started
	// Of an adapter whose clock runs ahead: nothing is newer than its message.
	if now := c.now(); c.loaded.After(now) {
		c.loaded = now
	}
	if snapshot {
		c.whole = !c.loaded.Before(c.since) && c.rev >= c.fresh
	}
	c.markBehindLocked()
	c.sent, c.base = s, true
	for id := range c.stateRejections {
		if _, ok := c.dir[id]; !ok {
			delete(c.stateRejections, id)
		}
	}
	changed := !slices.Equal(c.rejected, rejected)
	c.rejected = rejected
	renames, fn := c.renames, c.onRefresh
	c.renames = nil
	c.mu.Unlock()
	if changed && len(rejected) > 0 {
		c.log.Warn("resources or parts of their states left out of the directory", "count", len(rejected),
			"rejected", loggable(rejected))
	}
	if fn != nil {
		fn(renames)
	}
	return platform.Ack{Rejected: rejected}
}

// setAreasLocked takes the areas of a checked snapshot, sorted by ID; the caller holds
// the lock.
func (c *Catalog) setAreasLocked(areas []platform.Area) {
	byID := make(map[string]platform.Area, len(areas))
	c.floors = make(map[string]bool, len(areas))
	for _, a := range areas {
		byID[a.ID] = a
		if a.Floor {
			c.floors[a.ID] = true
		}
	}
	c.areas = make([]Area, 0, len(areas))
	for _, a := range areas {
		out := Area{ID: a.ID, Name: a.Name, Floor: a.Floor}
		// The floor is the nearest floor above; Check made sure the parents end.
		for p := a.Parent; p != "" && !a.Floor; p = byID[p].Parent {
			if byID[p].Floor {
				out.FloorID = p
				break
			}
		}
		c.areas = append(c.areas, out)
	}
}
