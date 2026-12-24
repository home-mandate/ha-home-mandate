// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"math"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func TestJSONPassesEveryMessageThroughAndBack(t *testing.T) {
	h := newRecorder()
	h.ack = platform.Ack{NeedFull: true, Rejected: []platform.Rejection{{ID: "light.b", Code: platform.RejectCategory}}}
	j := JSON(t, h)
	local := base()
	local.Started = time.Date(2026, 12, 22, 11, 0, 0, 0, time.FixedZone("CET", 3600)) // another zone, same instant kept
	j.Status(platform.Status{Connected: true, Behind: 9})
	if ack := j.Directory(local); !reflect.DeepEqual(ack, h.ack) {
		t.Errorf("ack = %+v", ack)
	}
	u := platform.Update{From: 3, To: 4, Started: started, SetAreas: true, Areas: []platform.Area{}}
	j.Changed(u)
	got := h.messages()
	if s := got[1].(platform.Snapshot); !s.Started.Equal(local.Started) || s.Resources[0].ID != "light.a" {
		t.Errorf("snapshot after the trip = %+v", s)
	}
	if g := got[2].(platform.Update); !g.SetAreas || g.Areas == nil {
		t.Errorf("update after the trip = %+v, want the empty area list kept", g)
	}
}

// failing records what JSON reports instead of failing the test.
type failing struct {
	testing.TB
	msgs []string
}

func (f *failing) Helper()                           {}
func (f *failing) Errorf(format string, args ...any) { f.msgs = append(f.msgs, format) }

func TestJSONReportsWhatDoesNotSurviveTheTrip(t *testing.T) {
	f := &failing{TB: t}
	j := JSON(f, newRecorder())
	bad := base()
	bad.Resources[0].Name = "\xff" // not UTF-8: comes back as U+FFFD
	j.Directory(bad)
	if len(f.msgs) != 1 || !strings.Contains(f.msgs[0], "JSON") {
		t.Errorf("reports = %q, want one about the trip", f.msgs)
	}
}

// unknownField encodes to a member no platform type has.
type unknownField struct{}

func (unknownField) MarshalJSON() ([]byte, error) { return []byte(`{"extra":1}`), nil }

func TestTripReportsWhatCannotBeEncodedOrDecoded(t *testing.T) {
	for name, report := range map[string]func(tb testing.TB){
		"encoded": func(tb testing.TB) { trip(tb, make(chan int)) },
		"decoded": func(tb testing.TB) { trip(tb, unknownField{}) },
	} {
		f := &failing{TB: t}
		report(f)
		if len(f.msgs) != 1 || !strings.Contains(f.msgs[0], "cannot be "+name) {
			t.Errorf("%s: reports = %q", name, f.msgs)
		}
	}
}

func TestExecutorJSONPassesCommandAndResultThroughAndBack(t *testing.T) {
	inner := NewExecutor(platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "Zeitüberschreitung"})
	e := ExecutorJSON(t, inner)
	c := order("c-1")
	c.Deadline = time.Now().In(time.FixedZone("CET", 3600)).Add(time.Minute) // monotonic reading, another zone
	c.Params = map[string]platform.Value{
		"temperature": {Kind: platform.KindNumber, Number: -2150},
		"big":         {Kind: platform.KindNumber, Number: 1<<53 - 1},
		"zero":        {Kind: platform.KindNumber, Number: math.Copysign(0, -1)},
		"mode":        {Kind: platform.KindText, Text: "wärme"},
		"on":          {Kind: platform.KindBool, Bool: true},
	}
	got := e.Execute(t.Context(), c)
	if got != (platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: "Zeitüberschreitung"}) {
		t.Errorf("result after the trip = %+v", got)
	}
	sent := inner.Sent()[0]
	if !sent.Deadline.Equal(c.Deadline) || sent.Deadline.Location() != time.UTC {
		t.Errorf("deadline after the trip = %v, want %v in UTC", sent.Deadline, c.Deadline)
	}
	for n, v := range c.Params {
		if back := sent.Params[n]; back != v || math.Float64bits(back.Number) != math.Float64bits(v.Number) {
			t.Errorf("param %q after the trip = %+v, want %+v", n, back, v)
		}
	}
	for _, params := range []map[string]platform.Value{nil, {}} {
		c := order("c-2")
		c.Params = params
		e.Execute(t.Context(), c)
		if back := inner.Sent()[len(inner.Sent())-1].Params; (back == nil) != (params == nil) || len(back) != 0 {
			t.Errorf("params %#v came back as %#v", params, back)
		}
	}
}

func TestExecutorJSONReportsWhatDoesNotSurviveTheTrip(t *testing.T) {
	f := &failing{TB: t}
	e := ExecutorJSON(f, NewExecutor(HostileResults()["detail not UTF-8"]))
	e.Execute(t.Context(), order("c"))
	bad := order("c")
	bad.Params["mode"] = platform.Value{Kind: platform.KindText, Text: "\xff"}
	e.Execute(t.Context(), bad)
	if len(f.msgs) != 3 { // both results, and the second command
		t.Errorf("reports = %q, want three", f.msgs)
	}
}
