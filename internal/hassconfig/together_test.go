// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"encoding/json"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/server"
)

// Connected to Home Assistant, the gateway shows the household's configuration and its own
// account in the UI, serves it to whom Ingress names, and removes the hints a crash left in
// the bell, and only them.
func TestTheGatewayOnHomeAssistant(t *testing.T) {
	ha := &replica{}
	r := start(t, ha, nil)
	r.ready()
	if got := r.platform(); got != (platformShown{Connected: true, Version: "2026.9.4", UserName: "Home-Mandate"}) {
		t.Errorf("Home Assistant in the UI: %+v", got)
	}
	if h := r.session().Household; h.Language != "de" || h.Country != "DE" || h.Units["temperature"] != "°C" || h.Units["length"] != "km" {
		t.Errorf("household %+v", h)
	}
	waitUntil(t, "the leftover hint is dismissed", func() bool { return len(ha.received()) > 0 })
	if calls := ha.received(); !slices.Equal(calls, []string{"persistent_notification.dismiss"}) {
		t.Errorf("calls %v, want one dismiss of the leftover", calls)
	}
	req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, "http://"+r.ui+"/api/system", nil)
	if err != nil {
		t.Fatal(err)
	}
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode == http.StatusOK {
		t.Error("a request Ingress names nobody for was served")
	}
}

// Decision U8: the Home Assistant token is never stored, nor logged. After a gateway
// connected with it and the log was written, no file of the data directory contains it.
func TestTheHomeAssistantTokenIsNeverStored(t *testing.T) {
	r := start(t, &replica{}, nil, "approver add "+ownerID+" mobile_app_markus")
	r.ready()
	r.command("emergency-stop on")
	if code := r.stop(); code != server.ExitOK {
		t.Errorf("exit %d", code)
	}
	entries, err := os.ReadDir(r.dir)
	if err != nil || len(entries) == 0 {
		t.Fatalf("data directory: %v", err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(r.dir, entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), token) {
			t.Errorf("%s contains the Home Assistant token", entry.Name())
		}
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("the log contains the Home Assistant token")
	}
}

// Behind a reverse proxy (HM_PROXY) the UI signs people in at Home Assistant as their
// browser reaches it, which sends them back to the public URL.
func TestTheSignInGoesThroughHomeAssistant(t *testing.T) {
	r := start(t, &replica{}, map[string]string{"HM_PROXY": "127.0.0.1", "HM_PUBLIC_URL": "https://hm.example.org", "HM_HA_BROWSER_URL": "https://ha.example.org"})
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := noRedirect.Get("http://" + r.mcp + "/ui/signin")
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if loc := res.Header.Get("Location"); res.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "https://ha.example.org/auth/authorize?") ||
		!strings.Contains(loc, "redirect_uri=https%3A%2F%2Fhm.example.org%2Fui%2Fsignin%2Fcallback") {
		t.Errorf("sign-in = %d %q", res.StatusCode, loc)
	}
}

// Nothing is decided without the household's time zone and Home-Mandate's own user: if
// Home Assistant cannot answer at first, they are asked for again until it does.
func TestConfigurationIsReadUntilHomeAssistantAnswers(t *testing.T) {
	start(t, &replica{failConfig: 3, failUser: 3}, nil).ready()
}

// Home Assistant answers while it is still starting: the directory is read only once it
// says it has started, so that agents never see a part of the household's devices.
func TestTheDirectoryIsReadOnceHomeAssistantHasStarted(t *testing.T) {
	ha := &replica{starting: 2}
	start(t, ha, nil).ready()
	asked := ha.askedSoFar()
	states, running := slices.Index(asked, "get_states"), slices.Index(asked, "get_config:RUNNING")
	if starting := slices.Index(asked, "get_config:STARTING"); starting < 0 || running < 0 || states < 0 || states < running {
		t.Errorf("get_states at %d, get_config STARTING at %d and RUNNING at %d: %v", states, starting, running, asked)
	}
}

// The retries end with the gateway: a stop does not wait for Home Assistant.
func TestConfigurationRetriesEndWithTheGateway(t *testing.T) {
	ha := &replica{failConfig: -1}
	r := start(t, ha, nil)
	// One get_config waits for Home Assistant's start; from the third on, the configuration
	// is retried.
	waitUntil(t, "get_config is retried", func() bool {
		configs := 0
		for _, q := range ha.askedSoFar() {
			if q == "get_config" {
				configs++
			}
		}
		return configs >= 3
	})
	if zone, shown := r.timeZone(), r.platform(); zone != "" || !shown.Connected || shown.UserName != "" {
		t.Errorf("time zone %q, %+v", zone, shown)
	}
	if code := r.stop(); code != server.ExitOK {
		t.Errorf("exit %d", code)
	}
}

// The end of the connection takes the time zone; on the next connection it stays unknown
// until it was read on it.
func TestTheTimeZoneOfAnEndedConnectionDoesNotCount(t *testing.T) {
	ha := &replica{}
	r := start(t, ha, nil)
	r.ready()
	ha.leave(true)
	waitUntil(t, "the end of the connection", func() bool { return !r.platform().Connected && r.timeZone() == "" })
	if got := r.platform().Version; got != "2026.9.4" {
		t.Errorf("version %q after the end of the connection", got)
	}
	ha.set(func() { ha.failConfig = -1 })
	ha.leave(false)
	waitUntil(t, "the next connection", func() bool { return r.platform().Connected })
	time.Sleep(waitNever)
	if zone, shown := r.timeZone(), r.platform(); zone != "" || !shown.Connected { // connected: the UI answered
		t.Errorf("time zone %q before it was read on this connection, %+v", zone, shown)
	}
	ha.set(func() { ha.failConfig = 0 })
	r.ready()
}

// A subscription the gateway can do without, refused, is logged and holds nothing back.
func TestARefusedSubscriptionOfAnswersHoldsNothingBack(t *testing.T) {
	r := start(t, &replica{refused: []string{"mobile_app_notification_action"}}, nil)
	r.ready()
	if !strings.Contains(r.logs.String(), `"msg":"home assistant subscription failed","event_type":"mobile_app_notification_action"`) {
		t.Errorf("log: %s", r.logs)
	}
}

// Without a subscription the directory needs, there is no connection to rely on: the
// gateway connects again and takes nothing over before.
func TestARefusedSubscriptionOfTheDirectoryConnectsAgain(t *testing.T) {
	ha := &replica{refused: []string{"state_changed"}}
	r := start(t, ha, nil)
	waitUntil(t, "the refusal in the log", func() bool {
		return strings.Contains(r.logs.String(), "home assistant subscription failed, reconnecting")
	})
	if zone := r.timeZone(); zone != "" || slices.Contains(ha.askedSoFar(), "auth/current_user") {
		t.Errorf("time zone %q, asked %v", zone, ha.askedSoFar())
	}
	ha.set(func() { ha.refused = nil })
	r.ready()
}

// A token Home Assistant rejects ends the gateway for good.
func TestARejectedTokenEndsTheGateway(t *testing.T) {
	r := start(t, &replica{rejectToken: true}, nil)
	select {
	case <-r.ended:
	case <-time.After(waitLong):
		t.Fatal("the gateway went on")
	}
	if code := r.stop(); code != server.ExitFailure || !strings.Contains(r.logs.String(), `"level":"ERROR","msg":"the platform refused the gateway's credentials","adapter":"hass"}`) {
		t.Errorf("exit %d, log %s", code, r.logs)
	}
}

const markusOK = "[{[{mobile_app_markus ok Markus dev-markus}]}] [{mobile_app_markus ok}]"

// The gateway's approvers see Home Assistant's phones (#297): a phone the command line
// stored by its service alone is bound to the one Companion App device that has the service,
// and a message to the approver reaches it.
func TestThePhoneOfTheCommandLineIsBoundAndReached(t *testing.T) {
	ha := &replica{}
	r := start(t, ha, nil, "approver add "+ownerID+" mobile_app_markus")
	r.ready()
	waitUntil(t, "the phone is bound", func() bool { return r.phones() == markusOK })
	var sent struct {
		Devices []struct {
			Service string `json:"service"`
			Sent    bool   `json:"sent"`
		} `json:"devices"`
	}
	if code := r.asks(http.MethodPost, "/api/approvers/"+ownerID+"/test", &sent); code != http.StatusOK || len(sent.Devices) != 1 || !sent.Devices[0].Sent {
		t.Errorf("test notification: %d, %+v", code, sent)
	}
	if calls := ha.received(); !slices.Contains(calls, "notify.mobile_app_markus") {
		t.Errorf("calls %v", calls)
	}
}

// Home Assistant answers before its notify services are registered: the phone is not given
// up then, and it is bound once Home Assistant has started, without a request or a change of
// the registry.
func TestThePhoneIsBoundOnceHomeAssistantHasStarted(t *testing.T) {
	ha := &replica{startsOnceAsked: true}
	r := start(t, ha, nil, "approver add "+ownerID+" mobile_app_markus")
	// The log tells: a look at the settings would bind the phone itself.
	waitUntil(t, "the phone is bound", func() bool { return strings.Contains(r.logs.String(), `"msg":"approver's device bound"`) })
	if got := r.phones(); got != markusOK {
		t.Errorf("phones %s, want %s", got, markusOK)
	}
}

// A phone renamed in its app shows in the open settings without a reload, first under its
// old service and then, once Home Assistant offers it, as one to choose under the new one;
// so do the end of the connection and its return.
func TestTheOpenSettingsAreToldOfThePhones(t *testing.T) {
	ha := &replica{}
	r := start(t, ha, nil, "approver add "+ownerID+" mobile_app_markus")
	r.ready()
	waitUntil(t, "the phone is bound", func() bool { return r.phones() == markusOK })
	told := r.watchPhones()
	// Home Assistant offers the new service only a moment after the new name.
	ha.offer("mobile_app_markus")
	ha.touchPhone("Markus neu")
	told("[{[{mobile_app_markus changed Markus neu dev-markus}]}] [{mobile_app_markus no_device}]")
	ha.offer("")
	told("[{[{mobile_app_markus changed Markus neu dev-markus}]}] [{mobile_app_markus_neu ok}]")
	ha.leave(true)
	told("503")
	ha.leave(false)
	told("[{[{mobile_app_markus changed Markus neu dev-markus}]}] [{mobile_app_markus_neu ok}]")
}

// watchPhones opens the UI's event stream as the settings do. What it returns waits for an
// event that the approvers changed, and then until the settings read want.
func (r *running) watchPhones() (told func(want string)) {
	r.t.Helper()
	conn, _, err := websocket.Dial(r.t.Context(), "ws://"+r.ui+"/api/events", &websocket.DialOptions{HTTPHeader: asOwner()})
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = conn.CloseNow() })
	hello, err := json.Marshal(map[string]string{"csrf": r.session().CSRF})
	if err == nil {
		err = conn.Write(r.t.Context(), websocket.MessageText, hello)
	}
	if err != nil {
		r.t.Fatal(err)
	}
	events := make(chan struct{}, 100)
	go func() {
		for {
			_, data, err := conn.Read(r.t.Context())
			if err != nil {
				return
			}
			if strings.Contains(string(data), `"approvers.changed"`) {
				events <- struct{}{}
			}
		}
	}()
	return func(want string) {
		r.t.Helper()
		select {
		case <-events:
		case <-time.After(waitLong):
			r.t.Fatalf("not told of %s", want)
		}
		last := ""
		defer func() {
			if r.t.Failed() {
				r.t.Logf("last read %s, want %s", last, want)
			}
		}()
		waitUntil(r.t, "the settings show the change", func() bool { last = r.phones(); return last == want })
	}
}
