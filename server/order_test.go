// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// The order of what the gateway does as the connection of its platform comes and goes.

func jsonLogger(b *lockedBuffer) *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

// Requests are decided once the time zone is known: whoever sees it sees the unit of
// temperatures that came with it, on every connection.
func TestTheTimeZoneIsNeverSeenWithoutItsUnit(t *testing.T) {
	f := newFakePlatform(t, nil)
	g := f.gateway
	stop, done := make(chan struct{}), make(chan struct{})
	go func() {
		defer close(done)
		for {
			select {
			case <-stop:
				return
			default:
			}
			if tz := g.householdTimeZone(); tz != "" && g.temperatureUnit() != "°C" {
				t.Errorf("time zone %q with the unit %q", tz, g.temperatureUnit())
				return
			}
		}
	}()
	for range 20 {
		f.connects()
		f.goes()
		if tz := g.householdTimeZone(); tz != "" {
			t.Errorf("time zone %q without a connection", tz)
		}
	}
	close(stop)
	<-done
}

// The end of the connection takes the time zone at once; what the UI shows stays. On the
// next connection nothing is decided until the configuration was told on it, however
// early the directory is back.
func TestTheTimeZoneOfAnEndedConnectionDoesNotCount(t *testing.T) {
	f := newFakePlatform(t, nil)
	g := f.gateway
	f.connects()
	before := g.status()
	f.goes()
	st := g.status()
	if g.catalog.Ready() || st.HAConnected || g.householdTimeZone() != "" || st.Language != "de" || st.Country != "DE" || st.HAVersion != berlin.Version ||
		st.Units["temperature"] != "°C" || st.ServiceUser != "hm" || !st.HASince.After(before.HASince) {
		t.Errorf("after the end of the connection: ready %v, %+v", g.catalog.Ready(), st)
	}
	steps := fake.Connects(f.house(), berlin, hm)
	f.send(steps[0], steps[2], steps[3])
	waitUntil(t, g.catalog.Ready)
	if tz := g.householdTimeZone(); tz != "" || !g.status().HAConnected {
		t.Errorf("time zone %q before it was told on this connection, %+v", tz, g.status())
	}
	f.send(steps[1])
	if tz := g.householdTimeZone(); tz != "Europe/Berlin" {
		t.Errorf("time zone %q", tz)
	}
}

// startRequest opens a request to unlock the front door that waits for the owner.
func startRequest(t *testing.T, g *gateway) approval.Pending {
	t.Helper()
	p, err := g.approvals.Start(context.Background(), approval.Request{ClientID: "hm-client:voice", Agent: "Voice", EntityID: "lock.front",
		Device: "Front door", Action: "unlock", Approvers: []string{ownerID}, Timeout: time.Minute,
		Record: &approval.Record{ParamsDigest: "sha256:" + strings.Repeat("b", 64), Entry: audit.Entry{
			Agent:      &audit.Agent{ClientID: "hm-client:voice", DisplayName: "Voice"},
			Request:    &audit.Request{Time: time.Now(), Timezone: "Europe/Berlin", Resource: audit.Resource{EntityID: "lock.front", Category: "lock"}, Action: "unlock"},
			Mandate:    &audit.Mandate{ID: "m-voice", Digest: "sha256:" + strings.Repeat("a", 64)},
			Evaluation: &audit.Evaluation{Decision: "ask", Reason: "rule", RuleID: ptr("r-locks"), ApprovalTimeout: "PT1M"}}}})
	if err != nil {
		t.Fatal(err)
	}
	return p
}

// Events count before anything of the household is told again: so does an answer.
func TestAnAnswerDoesNotWaitForTheHousehold(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.connects()
	p := startRequest(t, f.gateway)
	d := f.question(1)
	f.goes()
	f.send(fake.Connects(f.house(), berlin, hm)[0]) // the connection, and nothing read yet
	f.press(d)
	select {
	case res := <-p.Done:
		if res.By != ownerID || res.Via != "push" {
			t.Errorf("result %+v", res)
		}
	case <-time.After(testwait.Long):
		t.Fatal("the answer waited")
	}
	if tz := f.gateway.householdTimeZone(); tz != "" {
		t.Errorf("time zone %q before it was told", tz)
	}
}
