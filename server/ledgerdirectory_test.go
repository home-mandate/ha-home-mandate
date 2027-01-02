// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"slices"
	"time"
	"unicode/utf8"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	// directoryLasts is how old a directory may be that is decided on.
	directoryLasts = 30 * time.Minute
	// readBehind is how long a directory behind a change may still be read.
	readBehind = time.Minute
)

// toldDirectory is the directory as the ledger reads the adapter's messages, by rules of its
// own: what the core says of them is compared with it, never taken over.
type toldDirectory struct {
	connected     bool
	behind, fresh uint64 // the newest change told of; what a directory to read has to cover
	needFull      bool   // only a snapshot helps
	whole         bool   // a snapshot begun on the newest connection was taken
	rev           uint64
	loaded        time.Time // when the adapter began to read what was taken last
	met           time.Time // when the newest connection was told of
	fellBehind    time.Time // since when rev is before behind; zero while it is not
	gone          bool      // a resource lost its state since
	areas         map[string]bool
	sent          map[string]platform.Resource // all of the newest directory, whatever is wrong with them
	good          map[string]platform.Resource // those the contract admits
}

// status notes a status of the adapter.
func (d *toldDirectory) status(s platform.Status) {
	d.fresh = max(d.fresh, s.Missed)
	if !s.Connected || !d.connected {
		d.fresh = max(d.fresh, s.Behind)
	}
	if s.Connected && !d.connected {
		d.met, d.whole = time.Now(), false
	}
	d.connected, d.behind = s.Connected, s.Behind
	d.sinceWhen()
}

func (d *toldDirectory) sinceWhen() {
	if d.rev >= d.behind {
		d.fellBehind = time.Time{}
	} else if d.fellBehind.IsZero() {
		d.fellBehind = time.Now()
	}
}

// snapshot notes a snapshot and tells whether the core has to refuse it.
func (d *toldDirectory) snapshot(s platform.Snapshot) (refused bool) {
	states := make([]string, len(s.States))
	for i, st := range s.States {
		states[i] = st.ID
	}
	areas, ok := areasOf(s.Areas)
	if !ok || s.Started.IsZero() || len(s.Resources) > platform.MaxResources || twice(states) || len(states) > platform.MaxResources {
		d.needFull = true
		return true
	}
	refused = d.take(s.Resources, areas, s.Rev, s.Started)
	d.whole = !refused && !d.loaded.Before(d.met)
	return refused
}

// update notes an update and tells whether the core has to refuse it: one that comes before
// the first snapshot of the connection, that does not begin where the directory ends, or that cannot be right.
func (d *toldDirectory) update(u platform.Update) (refused bool) {
	sent, ok := d.changed(u)
	areas := d.areas
	if u.SetAreas {
		var good bool
		areas, good = areasOf(u.Areas)
		ok = ok && good
	}
	if !ok || !d.whole || d.needFull || u.From != d.rev || u.To <= u.From || u.Started.IsZero() || !u.SetAreas && len(u.Areas) > 0 {
		d.needFull = true
		return true
	}
	return d.take(sent, areas, u.To, u.Started)
}

// changed returns the resources after u, false if it names one twice or removes one that is
// not there.
func (d *toldDirectory) changed(u platform.Update) ([]platform.Resource, bool) {
	named := slices.Clone(u.Removed)
	var out []platform.Resource
	for _, r := range u.Changed {
		named = append(named, r.ID)
		out = append(out, r)
	}
	for _, id := range u.Removed {
		if _, ok := d.sent[id]; !ok {
			return nil, false
		}
	}
	for id, r := range d.sent {
		if !slices.Contains(named, id) {
			out = append(out, r)
		}
	}
	return out, !twice(named)
}

// take notes the resources list of a directory with areas, if no two are the same one.
func (d *toldDirectory) take(list []platform.Resource, areas map[string]bool, rev uint64, loaded time.Time) (refused bool) {
	var ids, identities []string
	for _, r := range list {
		ids = append(ids, r.ID)
		if r.Identity != "" {
			identities = append(identities, r.Identity)
		}
	}
	if twice(ids) || twice(identities) {
		d.needFull = true
		return true
	}
	if time.Until(loaded) > 0 {
		loaded = time.Now() // nobody reads in the future
	}
	d.needFull, d.gone, d.rev, d.loaded, d.areas = false, false, rev, loaded, areas
	d.sent, d.good = map[string]platform.Resource{}, map[string]platform.Resource{}
	for _, r := range list {
		d.sent[r.ID] = r
		if admitted(r, areas) {
			d.good[r.ID] = r
		}
	}
	d.sinceWhen()
	return false
}

// states notes a state update and tells whether the core has to refuse it.
func (d *toldDirectory) states(u platform.StateUpdate) (refused bool) {
	named := slices.Clone(u.Gone)
	for _, st := range u.States {
		named = append(named, st.ID)
	}
	if twice(named) || len(u.States) > platform.MaxResources || len(u.Gone) > platform.MaxResources {
		d.needFull = true
		return true
	}
	for _, id := range u.Gone {
		if _, ok := d.good[id]; ok {
			d.gone = true
		}
	}
	return false
}

// decides tells whether the directory is the platform's of now: nothing is decided else.
func (d *toldDirectory) decides() bool {
	return d.connected && !d.needFull && !d.loaded.Before(d.met) && d.rev >= max(d.behind, d.fresh) && time.Since(d.loaded) <= directoryLasts
}

// reads tells whether the directory may be read: also for a while behind a change, never
// one from before a connection or a gap.
func (d *toldDirectory) reads() bool {
	return d.connected && !d.needFull && !d.loaded.Before(d.met) && d.rev >= d.fresh && time.Since(d.loaded) <= directoryLasts &&
		(d.rev >= d.behind || !d.gone && time.Since(d.fellBehind) <= readBehind)
}

// areasOf returns the IDs of list, false if they are no areas. No script has areas that lie
// in each other.
func areasOf(list []platform.Area) (map[string]bool, bool) {
	out := map[string]bool{}
	for _, a := range list {
		if out[a.ID] || !printable(a.ID, platform.MaxAreaLength) || a.Parent != "" || !utf8.ValidString(a.Name) {
			return nil, false
		}
		out[a.ID] = true
	}
	return out, true
}

// admitted tells whether the core may take r: the categories are those the scripts use.
func admitted(r platform.Resource, areas map[string]bool) bool {
	return printable(r.ID, platform.MaxIDLength) && (r.Identity == "" || printable(r.Identity, platform.MaxIDLength)) &&
		slices.Contains([]string{"light", "lock", "switch"}, r.Category) && utf8.ValidString(r.Name) && len(r.Name) <= platform.MaxNameBytes &&
		len(r.Areas) <= platform.MaxResourceAreas && !twice(r.Areas) && !slices.ContainsFunc(r.Areas, func(a string) bool { return !areas[a] })
}

func printable(s string, limit int) bool {
	return s != "" && len(s) <= limit && !slices.ContainsFunc([]byte(s), func(b byte) bool { return b <= ' ' || b > '~' })
}

// twice tells whether list names anything twice.
func twice(list []string) bool {
	return len(slices.Compact(slices.Sorted(slices.Values(list)))) != len(list)
}
