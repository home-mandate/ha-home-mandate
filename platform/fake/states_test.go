// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"reflect"
	"slices"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// vocab is a vocabulary for tests: its categories, each with its actions.
type vocab map[string][]string

func (v vocab) Category(category string) bool { _, ok := v[category]; return ok }

func (v vocab) Action(category, action string) bool { return slices.Contains(v[category], action) }

// rules is a host that keeps the rules of platform.Check, Apply and CheckStates, as the
// core will: a refused snapshot, update or state update makes it ask for a snapshot.
type rules struct {
	v      platform.Vocabulary
	sent   *platform.Snapshot // the last snapshot as sent, for Apply; nil after a refusal
	kept   map[string]string  // category by ID of what Check kept
	states map[string]platform.State
}

func newRules() *rules {
	return &rules{v: vocab{"light": {"read", "turn_on"}, "lock": {"read"}}}
}

func (h *rules) Status(platform.Status) {}

func (h *rules) Directory(s platform.Snapshot) platform.Ack {
	out, rejected, err := platform.Check(s, h.v)
	if err != nil {
		h.sent = nil
		return platform.Ack{NeedFull: true}
	}
	h.sent, h.kept, h.states = &s, map[string]string{}, map[string]platform.State{}
	for _, r := range out.Resources {
		h.kept[r.ID] = r.Category
	}
	for _, st := range out.States {
		h.states[st.ID] = st
	}
	return platform.Ack{Rejected: rejected}
}

func (h *rules) Changed(u platform.Update) platform.Ack {
	if h.sent == nil {
		return platform.Ack{NeedFull: true}
	}
	next, err := platform.Apply(*h.sent, u)
	if err != nil {
		h.sent = nil
		return platform.Ack{NeedFull: true}
	}
	return h.Directory(next)
}

func (h *rules) States(u platform.StateUpdate) platform.Ack {
	out, rejected, err := platform.CheckStates(u, func(id string) (string, bool) {
		c, ok := h.kept[id]
		return c, ok
	}, h.v)
	if err != nil {
		return platform.Ack{NeedFull: true}
	}
	for _, st := range out.States {
		h.states[st.ID] = st
	}
	for _, id := range out.Gone {
		delete(h.states, id)
	}
	return platform.Ack{Rejected: rejected}
}

// run sends script to a new rules host and returns its answers and the host.
func run(t *testing.T, script []Step) ([]platform.Ack, *rules) {
	t.Helper()
	a, h := &Adapter{}, newRules()
	for i, s := range script {
		if err := a.send(DirectoryOnly(h), s); err != nil {
			t.Fatalf("step %d: %v", i, err)
		}
	}
	return a.Acks(), h
}

func TestHostileStatesScripts(t *testing.T) {
	b := base()
	b.Resources = append([]platform.Resource{{ID: "lock.door", Category: "lock"}}, b.Resources...)
	good := platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{"state": text("on")}}
	rejected := func(code string) platform.Ack {
		return platform.Ack{Rejected: []platform.Rejection{{ID: "light.a", Code: code}}}
	}
	refused := platform.Ack{NeedFull: true}
	for name, want := range map[string]struct {
		acks  []platform.Ack
		state *platform.State // light.a's state at the end; nil: none
	}{
		"unknown resource":     {[]platform.Ack{{}, {Rejected: []platform.Rejection{{ID: "\x00unknown", Code: platform.RejectState}}}, {Rejected: []platform.Rejection{{ID: "\x00unknown", Code: platform.RejectState}}}}, nil},
		"state twice":          {[]platform.Ack{{}, refused, refused}, nil},
		"too many states":      {[]platform.Ack{{}, refused, refused}, nil},
		"not a number":         {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &good},
		"infinite":             {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &good},
		"unknown reading":      {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &good},
		"wrong kind":           {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{}}},
		"text too long":        {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{}}},
		"invalid unit":         {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{}}},
		"unknown quality":      {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{}}},
		"unknown with a value": {[]platform.Ack{{}, rejected(platform.RejectReading), rejected(platform.RejectReading)}, &platform.State{ID: "light.a", Available: true, Readings: map[string]platform.Reading{}}},
		"too many readings":    {[]platform.Ack{{}, rejected(platform.RejectState), rejected(platform.RejectState)}, nil},
		"caps unknown action":  {[]platform.Ack{{}, rejected(platform.RejectCaps), rejected(platform.RejectCaps)}, &good},
		"caps too many modes":  {[]platform.Ack{{}, rejected(platform.RejectCaps), rejected(platform.RejectCaps)}, &good},
		"state of removed one": {[]platform.Ack{{}, {}, rejected(platform.RejectState)}, nil},
		"gone unknown":         {[]platform.Ack{{}, {Rejected: []platform.Rejection{{ID: "\x00unknown", Code: platform.RejectState}}}}, &good},
		"gone twice":           {[]platform.Ack{{}, refused}, &good},
		"gone with its state":  {[]platform.Ack{{}, refused}, &good},
		"too many gone":        {[]platform.Ack{{}, refused}, &good},
	} {
		t.Run(name, func(t *testing.T) {
			script, ok := HostileStates(b)[name]
			if !ok {
				t.Fatalf("no script %q", name)
			}
			acks, h := run(t, script)
			if !reflect.DeepEqual(acks, want.acks) {
				t.Errorf("acks %+v, want %+v", acks, want.acks)
			}
			got, has := h.states["light.a"]
			if want.state == nil && has || want.state != nil && !reflect.DeepEqual(got, *want.state) {
				t.Errorf("state of light.a %+v, %v; want %+v", got, has, want.state)
			}
		})
	}
	if n := len(HostileStates(b)); n != 19 {
		t.Errorf("%d scripts, want 19", n)
	}
}

// Without a light, the states go to the first resource.
func TestHostileStatesWithoutALight(t *testing.T) {
	b := base()
	b.Resources = []platform.Resource{{ID: "lock.door", Category: "lock"}, {ID: "lock.gate", Category: "lock"}}
	for name, script := range HostileStates(b) {
		if name == "unknown resource" || name == "too many states" || name == "gone unknown" || name == "too many gone" {
			continue
		}
		last := script[len(script)-1].States
		ids := last.Gone
		if len(last.States) > 0 {
			ids = []string{last.States[0].ID}
		}
		if id := ids[0]; id != "lock.door" {
			t.Errorf("%s: state of %q, want lock.door", name, id)
		}
	}
}

func TestJSONKeepsStatesAndNilApartFromEmpty(t *testing.T) {
	h := newRecorder()
	h.ack = platform.Ack{Rejected: []platform.Rejection{{ID: "light.a", Code: platform.RejectCaps}}}
	j := JSON(t, h)
	states := []platform.State{
		{ID: "light.a", Available: true, Readings: map[string]platform.Reading{
			"brightness": {Value: platform.Value{Kind: platform.KindNumber, Number: 12.5}, Quality: platform.QualityAssumed, Unit: "%"},
			"state":      text("on"),
			"class":      {Quality: platform.QualityUnknown},
		}, Caps: map[string]platform.ActionCap{"set": {Modes: []string{}, Params: []string{"brightness"}}, "turn_on": {}}},
		{ID: "light.b", Readings: map[string]platform.Reading{}, Caps: map[string]platform.ActionCap{}},
		{ID: "light.c"},
	}
	s := base()
	s.States = states
	if ack := j.Directory(s); !reflect.DeepEqual(ack, h.ack) {
		t.Errorf("ack = %+v", ack)
	}
	if ack := j.States(platform.StateUpdate{States: states}); !reflect.DeepEqual(ack, h.ack) {
		t.Errorf("ack = %+v", ack)
	}
	j.States(platform.StateUpdate{})
	j.States(platform.StateUpdate{States: []platform.State{}, Gone: []string{}})
	j.States(platform.StateUpdate{Gone: []string{"light.b", "light.a"}})
	got := h.messages()
	if !reflect.DeepEqual(got[0].(platform.Snapshot).States, states) || !reflect.DeepEqual(got[1].(platform.StateUpdate).States, states) {
		t.Errorf("states after the trip:\n%+v\n%+v", got[0], got[1])
	}
	out := got[1].(platform.StateUpdate).States
	a, b, c := out[0], out[1], out[2]
	if set := a.Caps["set"]; set.Modes == nil || a.Caps["turn_on"].Modes != nil || b.Readings == nil || b.Caps == nil || c.Readings != nil || c.Caps != nil {
		t.Errorf("nil and empty mixed up: %+v %+v %+v", a, b, c)
	}
	if u2, u3 := got[2].(platform.StateUpdate), got[3].(platform.StateUpdate); u2.States != nil || u2.Gone != nil || u3.States == nil || u3.Gone == nil {
		t.Errorf("state updates after the trip: %+v, %+v", u2, u3)
	}
	if g := got[4].(platform.StateUpdate).Gone; !reflect.DeepEqual(g, []string{"light.b", "light.a"}) {
		t.Errorf("gone after the trip: %v", g)
	}
}
