// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// The order of what the gateway does as the connection to Home Assistant comes and goes,
// with the adapter and the core together.

const gatewayUser = "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b"

func jsonLogger(b *lockedBuffer) *slog.Logger { return slog.New(slog.NewJSONHandler(b, nil)) }

// Requests are decided once the time zone is known: whoever sees it sees the unit of
// temperatures that came with it, on every connection.
func TestTheTimeZoneIsNeverSeenWithoutItsUnit(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	g, _ := startGateway(t, fake)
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
	for range 2 {
		waitUntil(t, func() bool { return g.householdTimeZone() != "" })
		fake.leave(true)
		waitUntil(t, func() bool { return g.householdTimeZone() == "" })
		fake.leave(false)
	}
	close(stop)
	<-done
}

// The end of the connection takes the time zone at once; what the UI shows stays. On the
// next connection nothing is decided until the configuration was read on it, however
// early the directory is back.
func TestTheTimeZoneOfAnEndedConnectionDoesNotCount(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	g, _ := startGateway(t, fake)
	waitUntil(t, func() bool { return g.serviceUser() != "" && g.catalog.Ready() })
	before := g.status()
	fake.leave(true)
	waitUntil(t, func() bool { return !g.status().HAConnected && g.householdTimeZone() == "" })
	st := g.status()
	if g.catalog.Ready() || st.Language != "de" || st.Country != "DE" || st.HAVersion != "2026.9.4" || st.Units["temperature"] != "°C" ||
		st.ServiceUser != gatewayUser || !st.HASince.After(before.HASince) {
		t.Errorf("after the end of the connection: ready %v, %+v", g.catalog.Ready(), st)
	}
	fake.mu.Lock()
	fake.failConfig = -1
	fake.mu.Unlock()
	fake.leave(false)
	waitUntil(t, func() bool { return g.status().HAConnected })
	time.Sleep(testwait.Never)
	if tz := g.householdTimeZone(); tz != "" {
		t.Errorf("time zone %q before it was read on this connection", tz)
	}
	fake.mu.Lock()
	fake.failConfig = 0
	fake.mu.Unlock()
	waitUntil(t, func() bool { return g.householdTimeZone() == "Europe/Berlin" && g.catalog.Ready() })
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

// openRequest asks the owner on their phone for a request that waits, and returns it
// with the buttons of its notification.
func openRequest(t *testing.T, g *gateway, fake *fakeHomeAssistant) (approval.Pending, []string) {
	t.Helper()
	if err := g.state.approvers.Put(context.Background(), approval.Approver{UserID: ownerID,
		Devices: []approval.Device{{Channel: phoneChannel("mobile_app_markus"), Critical: true}}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	p := startRequest(t, g)
	fake.mu.Lock()
	defer fake.mu.Unlock()
	return p, slices.Clone(fake.actions)
}

// Events flow before anything is read again: an answer counts while Home Assistant has
// not answered for its configuration yet.
func TestAnAnswerDoesNotWaitForASlowRead(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	g, _ := startGateway(t, fake)
	waitUntil(t, func() bool { return g.serviceUser() != "" })
	p, buttons := openRequest(t, g, fake)
	if len(buttons) == 0 {
		t.Fatal("no buttons")
	}
	hold := make(chan struct{})
	fake.leave(true)
	waitUntil(t, func() bool { return !g.status().HAConnected })
	fake.mu.Lock()
	fake.holdConfig, fake.tell = hold, nil
	fake.mu.Unlock()
	t.Cleanup(func() { close(hold) })
	fake.leave(false)
	waitUntil(t, func() bool {
		fake.mu.Lock()
		defer fake.mu.Unlock()
		return fake.tell["mobile_app_notification_action"] != nil
	})
	fake.press(ownerID, buttons[0])
	select {
	case res := <-p.Done:
		if res.By != ownerID || res.Via != "push" {
			t.Errorf("result %+v", res)
		}
	case <-time.After(testwait.Long):
		t.Fatal("the answer waited")
	}
	if tz := g.householdTimeZone(); tz != "" {
		t.Errorf("time zone %q before it was read", tz)
	}
}

// A subscription the gateway can do without, refused, is logged and holds nothing back.
func TestARefusedSubscriptionOfAnswersHoldsNothingBack(t *testing.T) {
	logs := &lockedBuffer{}
	fake := &fakeHomeAssistant{t: t, refused: []string{"mobile_app_notification_action"}}
	g, _ := startGatewayLogging(t, fake, jsonLogger(logs))
	waitUntil(t, func() bool { return g.householdTimeZone() != "" && g.serviceUser() != "" && g.catalog.Ready() })
	if !strings.Contains(logs.String(), `"msg":"home assistant subscription failed","event_type":"mobile_app_notification_action"`) {
		t.Errorf("log: %s", logs)
	}
}

// Without a subscription the directory needs, there is no connection to rely on: the
// gateway connects again and takes nothing over before.
func TestARefusedSubscriptionOfTheDirectoryConnectsAgain(t *testing.T) {
	logs := &lockedBuffer{}
	fake := &fakeHomeAssistant{t: t, refused: []string{"state_changed"}}
	g, _ := startGatewayLogging(t, fake, jsonLogger(logs))
	waitUntil(t, func() bool {
		return strings.Contains(logs.String(), "home assistant subscription failed, reconnecting")
	})
	if g.householdTimeZone() != "" || slices.Contains(fake.askedSoFar(), "auth/current_user") {
		t.Errorf("time zone %q, asked %v", g.householdTimeZone(), fake.askedSoFar())
	}
	fake.mu.Lock()
	fake.refused = nil
	fake.mu.Unlock()
	waitUntil(t, func() bool { return g.householdTimeZone() != "" && g.catalog.Ready() })
}

// A token Home Assistant rejects ends the gateway for good.
func TestARejectedTokenEndsTheGateway(t *testing.T) {
	logs := &lockedBuffer{}
	fake := &fakeHomeAssistant{t: t, rejectToken: true}
	_, stop := startGatewayLogging(t, fake, jsonLogger(logs))
	waitUntil(t, func() bool {
		return strings.Contains(logs.String(), `"level":"ERROR","msg":"Home Assistant rejected the access token"}`)
	})
	if code := stop(); code != ExitFailure {
		t.Errorf("exit code %d", code)
	}
}
