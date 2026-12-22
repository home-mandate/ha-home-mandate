// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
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
