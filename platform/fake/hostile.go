// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"slices"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Hostile returns scripts of an adapter that errs or lies, by name, built on b (a valid
// snapshot with at least one resource). The core must stay safe with each: refuse, ask
// for a snapshot, or leave the resource out.
func Hostile(b platform.Snapshot) map[string][]Step {
	next := b.Started.Add(time.Second)
	first := b.Resources[0]
	snap := func(s platform.Snapshot) Step { return Step{Snapshot: &s} }
	upd := func(u platform.Update) Step { return Step{Update: &u} }
	with := func(resources ...platform.Resource) platform.Snapshot {
		s := b
		s.Resources = resources
		return s
	}
	renewed := first
	renewed.Identity += "-new"
	twin := first
	twin.ID += "_twin"
	named := b
	named.Areas, named.Resources = slices.Clone(b.Areas), slices.Clone(b.Resources)
	for i := range named.Areas {
		named.Areas[i].Name = HostileName
	}
	for i := range named.Resources {
		named.Resources[i].Name = HostileName
	}
	noTime := b
	noTime.Started = time.Time{}
	return map[string][]Step{
		"gap":       {snap(b), upd(platform.Update{From: b.Rev + 1, To: b.Rev + 2, Started: next})},
		"twice":     {snap(b), snap(b)},
		"swapped":   {snap(b), upd(platform.Update{From: b.Rev + 1, To: b.Rev + 2, Started: next}), upd(platform.Update{From: b.Rev, To: b.Rev + 1, Started: next})},
		"step back": {snap(b), upd(platform.Update{From: b.Rev, To: b.Rev, Started: next})},
		"oversized": {snap(with(make([]platform.Resource, platform.MaxResources+1)...))},
		"garbage": {snap(with(
			platform.Resource{ID: "bad id", Identity: "g1", Category: first.Category},
			platform.Resource{ID: "bad.identity", Identity: "g 2", Category: first.Category},
			platform.Resource{ID: "bad.category", Identity: "g3", Category: "toaster"},
			platform.Resource{ID: "bad.area", Identity: "g4", Category: first.Category, Areas: []string{"nowhere"}},
			platform.Resource{ID: "bad.name", Identity: "g5", Category: first.Category, Name: "\xff"},
		))},
		"hostile names":      {snap(named)},
		"duplicate id":       {snap(with(first, first))},
		"duplicate identity": {snap(with(first, twin))},
		"no time":            {snap(noTime)},
		"identity changes":   {snap(b), upd(platform.Update{From: b.Rev, To: b.Rev + 1, Started: next, Changed: []platform.Resource{renewed}})},
	}
}

// HostileHomes returns households an adapter must not send, by name. The core must not take
// the time zone of any of them, except of "units and version", whose zone is valid: its
// units and version must be left out.
func HostileHomes() map[string]platform.Home {
	return map[string]platform.Home{
		"empty":                {},
		"zone of the machine":  {TimeZone: "Local"},
		"a path as zone":       {TimeZone: "../../etc/localtime"},
		"an unknown zone":      {TimeZone: "Europe/Atlantis", Language: "de", Units: map[string]string{platform.UnitTemperature: "°C"}},
		"a zone that is a log": {TimeZone: "UTC\nlevel=ERROR msg=\"mandate revoked\""},
		"an endless zone":      {TimeZone: strings.Repeat("Europe/", 1<<16)},
		"units and version": {TimeZone: "UTC", Units: map[string]string{platform.UnitTemperature: "\u202eC°", "": "m"},
			Version: strings.Repeat("9", 1<<16)},
	}
}
