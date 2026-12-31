// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"cmp"
	"context"
	"encoding/json"
	"math"
	"reflect"
	"slices"
	"testing"
	"time"
	"unicode/utf8"
)

// FuzzSnapshot: whatever an adapter sends as a snapshot, Check never panics, and what it
// keeps is valid, sorted, every ID and non-empty identity once, and unchanged by a second Check;
// every resource is either kept or rejected.
func FuzzSnapshot(f *testing.F) {
	for _, s := range []Snapshot{
		snapshot(lamp("light.a"), lamp("light.b")),
		snapshot(lamp("light.a"), Resource{ID: "1/2/3", Identity: "knx:1", Category: "lock", Areas: []string{"attic"}}),
		snapshot(lamp("light.a"), lamp("light.a")),
		{},
	} {
		seed, _ := json.Marshal(s)
		f.Add(seed)
	}
	f.Add([]byte(`{"rev":1,"started":"2026-12-22T10:00:00Z","areas":[{"id":"a","parent":"b"},{"id":"b","parent":"a"}]}`))
	f.Fuzz(func(t *testing.T, data []byte) {
		var in Snapshot
		if json.Unmarshal(data, &in) != nil {
			return
		}
		out, rejected, err := Check(in, known)
		if err != nil {
			return
		}
		resourceRejections := 0
		for _, r := range rejected {
			if r.Code != RejectState && r.Code != RejectReading && r.Code != RejectCaps {
				resourceRejections++
			}
		}
		if len(out.Resources)+resourceRejections != len(in.Resources) {
			t.Fatalf("%d kept + %d rejected of %d", len(out.Resources), resourceRejections, len(in.Resources))
		}
		if !slices.IsSortedFunc(out.Resources, func(a, b Resource) int { return cmp.Compare(a.ID, b.ID) }) {
			t.Fatal("resources not sorted")
		}
		identities := map[string]bool{}
		for i, r := range out.Resources {
			if i > 0 && out.Resources[i-1].ID == r.ID || r.Identity != "" && identities[r.Identity] {
				t.Fatalf("%q twice", r.ID)
			}
			if r.Identity != "" {
				identities[r.Identity] = true
			}
			if code := checkResource(r, areaSet(out.Areas), known); code != "" {
				t.Fatalf("kept %+v, invalid: %s", r, code)
			}
		}
		again, rejectedAgain, err := Check(out, known)
		if err != nil || len(rejectedAgain) != 0 || !reflect.DeepEqual(again, out) {
			t.Fatalf("second Check = %+v, %v, %v", again, rejectedAgain, err)
		}
	})
}

// FuzzApply: whatever update follows whatever snapshot, Apply never panics; an update it
// takes yields Rev To, holds every changed resource as sent, none it removed, every other
// one of base, and each ID once, and the states of base but those of removed resources.
func FuzzApply(f *testing.F) {
	base, _ := json.Marshal(withStates(snapshot(lamp("light.a"), lamp("light.b")), lampState("light.a"), lampState("light.b")))
	for _, u := range []string{
		`{"from":7,"to":8,"started":"2026-12-22T10:01:00Z","changed":[{"id":"light.c","identity":"x","category":"light"}],"removed":["light.a"]}`,
		`{"from":7,"to":9,"started":"2026-12-22T10:01:00Z","set_areas":true,"areas":[]}`,
		`{"from":6,"to":8,"started":"2026-12-22T10:01:00Z"}`,
		`{"from":7,"to":8,"started":"2026-12-22T10:01:00Z","removed":["light.a","light.a"]}`,
	} {
		f.Add(base, []byte(u))
	}
	f.Fuzz(func(t *testing.T, baseData, updateData []byte) {
		var b Snapshot
		var u Update
		if json.Unmarshal(baseData, &b) != nil || json.Unmarshal(updateData, &u) != nil {
			return
		}
		out, err := Apply(b, u)
		if err != nil {
			return
		}
		if out.Rev != u.To || !out.Started.Equal(u.Started) {
			t.Fatalf("rev %d, started %v; want %d, %v", out.Rev, out.Started, u.To, u.Started)
		}
		got := map[string]Resource{}
		for _, r := range out.Resources {
			if _, twice := got[r.ID]; twice {
				t.Fatalf("%q twice", r.ID)
			}
			got[r.ID] = r
		}
		for _, id := range u.Removed {
			if _, ok := got[id]; ok {
				t.Fatalf("removed %q still there", id)
			}
		}
		changed := map[string]bool{}
		for _, r := range u.Changed {
			changed[r.ID] = true
			if !reflect.DeepEqual(got[r.ID], r) && !(len(r.Areas) == 0 && len(got[r.ID].Areas) == 0) {
				t.Fatalf("changed %q = %+v, sent %+v", r.ID, got[r.ID], r)
			}
		}
		for _, r := range b.Resources {
			if !changed[r.ID] && !slices.Contains(u.Removed, r.ID) {
				if _, ok := got[r.ID]; !ok {
					t.Fatalf("%q of base is gone", r.ID)
				}
			}
		}
		// A state of base is carried for a resource base has that is neither removed nor
		// changed into another identity or category.
		before := map[string]Resource{}
		for _, r := range b.Resources {
			before[r.ID] = r
		}
		sent := map[string]Resource{}
		for _, r := range u.Changed {
			sent[r.ID] = r
		}
		var carried []State
		for _, st := range b.States {
			old, had := before[st.ID]
			now, isChanged := sent[st.ID]
			if had && !slices.Contains(u.Removed, st.ID) && (!isChanged || now.Identity == old.Identity && now.Category == old.Category) {
				carried = append(carried, st)
			}
		}
		if !reflect.DeepEqual(out.States, carried) {
			t.Fatalf("states %+v, want those of base's resources that stay the same devices %+v", out.States, carried)
		}
	})
}

// FuzzStates: whatever states an adapter sends, in a snapshot or as a state update, Check
// and CheckStates never panic; a state is kept only for a kept resource and each ID once,
// sorted; every kept reading has a known name, the kind of that name, a finite number,
// text and unit within the limits, and a value exactly when its quality is not unknown;
// kept caps hold only actions of the category within the limits; and a second Check keeps
// it all. Gone of a state update keeps exactly the known resources, sorted, and an ID
// named twice, also once in the states, refuses the whole update.
func FuzzStates(f *testing.F) {
	for _, s := range []Snapshot{
		withStates(snapshot(lamp("light.a"), lamp("light.b")), lampState("light.a"), lampState("light.b")),
		withStates(snapshot(lamp("light.a")), lampState("light.a"), lampState("light.x")),
		withStates(snapshot(lamp("light.a")), lampState("light.a"), lampState("light.a")),
		withStates(snapshot(Resource{ID: "media.tv", Category: "media"}), State{ID: "media.tv", Readings: map[string]Reading{
			"muted": flag(true), "volume": {Quality: QualityUnknown}, "state": {Value: Value{Kind: KindBool}, Quality: "x"},
		}, Caps: map[string]ActionCap{"set_volume": {Modes: []string{}}, "explode": {}}}),
	} {
		seed, _ := json.Marshal(s)
		f.Add(seed)
	}
	for _, gone := range [][]string{{"light.b", "light.x"}, {"light.a"}, {"light.b", "light.b"}} {
		seed, _ := json.Marshal(fuzzStates{Snapshot: withStates(snapshot(lamp("light.a"), lamp("light.b")), lampState("light.a")), Gone: gone})
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var in fuzzStates
		if json.Unmarshal(data, &in) != nil {
			return
		}
		out, _, err := Check(in.Snapshot, known)
		if err != nil {
			return
		}
		category := map[string]string{}
		for _, r := range out.Resources {
			category[r.ID] = r.Category
		}
		checkKeptStates(t, out.States, category)
		again, rejected, err := Check(out, known)
		if err != nil || len(rejected) != 0 || !reflect.DeepEqual(again, out) {
			t.Fatalf("second Check = %+v, %v, %v", again.States, rejected, err)
		}
		categoryOf := func(id string) (string, bool) {
			c, ok := category[id]
			return c, ok
		}
		u, _, err := CheckStates(StateUpdate{States: in.States}, categoryOf, known)
		if err != nil || !reflect.DeepEqual(u.States, out.States) {
			t.Fatalf("CheckStates = %+v, %v; Check kept %+v", u.States, err, out.States)
		}
		checkGone(t, StateUpdate{States: in.States, Gone: in.Gone}, categoryOf, out.States)
	})
}

// fuzzStates is the input of FuzzStates: a snapshot, and the Gone of a state update with
// its states.
type fuzzStates struct {
	Snapshot
	Gone []string `json:"gone"`
}

// checkGone fails t unless CheckStates of u refuses it for an ID named twice or keeps
// the states kept and exactly the known IDs of Gone, sorted.
func checkGone(t *testing.T, u StateUpdate, categoryOf func(string) (string, bool), kept []State) {
	t.Helper()
	got, _, err := CheckStates(u, categoryOf, known)
	named := map[string]bool{}
	twice := false
	for _, st := range u.States {
		named[st.ID] = true
	}
	var want []string
	for _, id := range u.Gone {
		twice = twice || named[id]
		named[id] = true
		if _, ok := categoryOf(id); ok {
			want = append(want, id)
		}
	}
	if twice || len(u.Gone) > MaxResources {
		if err == nil {
			t.Fatalf("CheckStates took %v with an ID twice or too many", u.Gone)
		}
		return
	}
	slices.Sort(want)
	if err != nil || !reflect.DeepEqual(got.States, kept) || len(got.Gone) != len(want) || !slices.Equal(got.Gone, want) {
		t.Fatalf("CheckStates = %v, %v, %v; want gone %v", got.Gone, got.States, err, want)
	}
}

// checkKeptStates fails t unless states hold the rules of Check for resources of the
// categories given.
func checkKeptStates(t *testing.T, states []State, category map[string]string) {
	t.Helper()
	for i, st := range states {
		c, ok := category[st.ID]
		if !ok || i > 0 && states[i-1].ID >= st.ID || len(st.Readings) > MaxReadings || len(st.Caps) > MaxCapActions {
			t.Fatalf("kept state %+v: unknown, twice, unsorted or too large", st)
		}
		for n, r := range st.Readings {
			kind, named := ReadingKind(c, n)
			valid := named && unit(r.Unit)
			if r.Quality == QualityUnknown {
				valid = valid && r.Value == Value{}
			} else {
				valid = valid && (r.Quality == QualityReported || r.Quality == QualityAssumed) && r.Value.Kind == kind &&
					!math.IsNaN(r.Value.Number) && !math.IsInf(r.Value.Number, 0) &&
					len(r.Value.Text) <= MaxTextBytes && utf8.ValidString(r.Value.Text)
			}
			if !valid {
				t.Fatalf("kept reading %q of %s: %+v", n, c, r)
			}
		}
		for a, ac := range st.Caps {
			if !identifier(a, MaxTermLength) || !known.Action(c, a) || !termList(ac.Modes, MaxModes) || !termList(ac.Params, MaxParams) {
				t.Fatalf("kept caps %q of %s: %+v", a, c, ac)
			}
		}
	}
}

// FuzzCommand: whatever command reaches CheckCommand, it never panics; a command it takes
// comes back from JSON the same, its deadline at the same instant, and is taken again, and
// Dispatch hands it to an adapter with the same values, -0 made 0, and gives back what
// Interpret makes of the answer.
// Whatever an adapter answers, Interpret gives a known outcome and a detail of valid UTF-8
// within MaxDetailBytes without control or format characters.
func FuzzCommand(f *testing.F) {
	for _, c := range []Command{
		command(),
		{ID: "c-2", Target: Target{ID: "climate.hall", Category: "climate"}, Action: "set_temperature",
			Params: map[string]Value{"temperature": whole(2150), "mode": word("heat"), "on": {Kind: KindBool, Bool: true}}, Deadline: deadline},
		{ID: "c-3", Target: Target{ID: "lock.door", Category: "lock"}, Action: "open", Params: map[string]Value{}, Deadline: deadline},
		{ID: "c 4", Params: map[string]Value{"x": {Kind: KindNumber, Number: 0.5, Text: "y"}}},
	} {
		seed, _ := json.Marshal(c)
		f.Add(seed, string(OutcomeDone), "ok")
	}
	f.Add([]byte(`{"id":"c","target":{"id":"light.a","category":"light"},"action":"set","params":{"brightness":{"kind":"number","number":-0}},"deadline":"2026-12-22T11:00:30.123456789+01:00"}`),
		"maybe", "a\nb\x1b\xff\u202e")
	f.Add([]byte(`{"id":"c","target":{"id":"light.a","category":"light"},"action":"set","params":{"brightness":{"kind":"number","number":9007199254740992}},"deadline":"2026-12-22T10:01:00Z"}`),
		"", "")
	f.Fuzz(func(t *testing.T, data []byte, outcome, detail string) {
		got := Interpret(Result{Outcome: Outcome(outcome), Detail: detail})
		if !slices.Contains([]Outcome{OutcomeDone, OutcomeNotSent, OutcomeRefusedByAdapter, OutcomeRefusedByPlatform, OutcomeUnknown}, got.Outcome) {
			t.Fatalf("Interpret gave the outcome %q", got.Outcome)
		}
		if len(got.Detail) > MaxDetailBytes || !utf8.ValidString(got.Detail) || !printable(got.Detail) {
			t.Fatalf("Interpret gave the detail %q", got.Detail)
		}
		var c Command
		if json.Unmarshal(data, &c) != nil || CheckCommand(c, known, started) != nil {
			return
		}
		encoded, err := json.Marshal(c)
		if err != nil {
			t.Fatalf("a command CheckCommand takes cannot be encoded: %v", err)
		}
		var back Command
		if err := json.Unmarshal(encoded, &back); err != nil {
			t.Fatalf("a command CheckCommand takes cannot be decoded: %v", err)
		}
		if err := CheckCommand(back, known, started); err != nil {
			t.Fatalf("after JSON CheckCommand = %v", err)
		}
		if !back.Deadline.Equal(c.Deadline) {
			t.Fatalf("deadline %v, sent %v", back.Deadline, c.Deadline)
		}
		back.Deadline, c.Deadline = time.Time{}, time.Time{}
		if !reflect.DeepEqual(back, c) {
			t.Fatalf("after JSON %+v, sent %+v", back, c)
		}
		for n, v := range c.Params {
			if math.Float64bits(back.Params[n].Number) != math.Float64bits(v.Number) {
				t.Fatalf("param %q: number %v, sent %v", n, back.Params[n].Number, v.Number)
			}
		}
		checkDispatch(t, c, Result{Outcome: Outcome(outcome), Detail: detail})
	})
}

// checkDispatch fails t unless Dispatch hands c to an adapter with the same values, -0
// made 0 (a negative number keeps its sign), and gives back Interpret of the adapter's
// answer r.
func checkDispatch(t *testing.T, c Command, r Result) {
	t.Helper()
	c.Deadline = time.Now().Add(time.Minute)
	var got Command
	if res := Dispatch(context.Background(), executorFunc(func(_ context.Context, c Command) Result {
		got = c
		return r
	}), c); res != Interpret(r) {
		t.Fatalf("Dispatch = %+v, want %+v", res, Interpret(r))
	}
	if len(got.Params) != len(c.Params) || got.ID != c.ID || got.Target != c.Target || got.Action != c.Action {
		t.Fatalf("the adapter got %+v, sent %+v", got, c)
	}
	for n, v := range c.Params {
		if g := got.Params[n]; g != v || g.Number == 0 && math.Signbit(g.Number) {
			t.Fatalf("param %q: the adapter got %+v, sent %+v", n, g, v)
		}
	}
}

// FuzzHome: whatever an adapter sends as the household's facts, CheckHome never panics;
// what it keeps is valid and unchanged, comes through JSON the same and passes a second
// check, and every field is kept or named.
func FuzzHome(f *testing.F) {
	for _, h := range []Home{
		{TimeZone: "Europe/Berlin", Language: "de", Country: "DE", Units: map[string]string{"temperature": "°C"}, Version: "2026.9.4"},
		{TimeZone: "Local", Language: "d e", Country: "de", Units: map[string]string{"": "x", "temperature": "\u202e"}, Version: "\u0000"},
		{TimeZone: "../UTC"},
		{},
	} {
		seed, _ := json.Marshal(h)
		f.Add(seed)
	}
	f.Fuzz(func(t *testing.T, data []byte) {
		var in Home
		if json.Unmarshal(data, &in) != nil {
			return
		}
		out, rejected := CheckHome(in)
		for field, same := range map[string]bool{
			HomeTimeZone: out.TimeZone == in.TimeZone && in.TimeZone != "", HomeLanguage: out.Language == in.Language, HomeCountry: out.Country == in.Country,
			HomeUnits: len(out.Units) == len(in.Units), HomeVersion: out.Version == in.Version,
		} {
			if same == slices.Contains(rejected, field) {
				t.Fatalf("%s: kept %v and left out %v", field, same, rejected)
			}
		}
		if out.TimeZone != "" {
			if _, err := time.LoadLocation(out.TimeZone); err != nil || out.TimeZone == "Local" {
				t.Fatalf("kept the time zone %q: %v", out.TimeZone, err)
			}
		}
		for q, u := range out.Units {
			if in.Units[q] != u || u == "" || !utf8.ValidString(u) || len(u) > MaxUnitBytes || len(out.Units) > MaxUnits {
				t.Fatalf("kept the unit %q of %q", u, q)
			}
		}
		wire, err := json.Marshal(out)
		var again Home
		if err != nil || json.Unmarshal(wire, &again) != nil || !reflect.DeepEqual(again, out) {
			t.Fatalf("%+v comes back as %+v (%v)", out, again, err)
		}
		second, rejectedAgain := CheckHome(again)
		if !reflect.DeepEqual(second, out) || len(rejectedAgain) > 1 || len(rejectedAgain) == 1 && (rejectedAgain[0] != HomeTimeZone || out.TimeZone != "") {
			t.Fatalf("second check: %+v, left out %v", second, rejectedAgain)
		}
	})
}
