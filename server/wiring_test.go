// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// What the gateway hands from the configuration to the adapter and from the adapter to
// the rest: each of these is one line that nothing else would miss.

// uiRequest asks the UI's listener as the Supervisor does for the owner.
func uiRequest(g *gateway, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = netip.AddrPortFrom(supervisorAddr, 1234).String()
	req.Header.Set("X-Remote-User-Id", ownerID)
	rec := httptest.NewRecorder()
	g.api.Handler().ServeHTTP(rec, req)
	return rec
}

// The UI behind the platform's own interface serves its one proxy, and nobody while that
// is not known.
func TestTheUIServesItsProxyOnly(t *testing.T) {
	for proxy, want := range map[netip.Addr]int{supervisorAddr: http.StatusOK, {}: http.StatusForbidden, netip.MustParseAddr("172.30.40.2"): http.StatusForbidden} {
		g, err := bareGateway(t, Config{InPlatform: true, UIProxy: proxy}, wholeAdapter())
		if err != nil {
			t.Fatal(err)
		}
		if rec := uiRequest(g, "/"); rec.Code != want {
			t.Errorf("proxy %v: %d, want %d", proxy, rec.Code, want)
		}
	}
}

// The UI shows the operations the adapter names.
func TestTheUIShowsTheOperationsOfTheAdapter(t *testing.T) {
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.adapter.Offers.Operations, f.adapter.Offers.Frontend = []string{"wire.on", "wire.off"}, homeAssistantFrontend
	})
	var system struct {
		HA struct {
			Commands []string `json:"commands"`
		} `json:"ha"`
	}
	rec := uiRequest(f.gateway, "/api/system")
	if err := json.Unmarshal(rec.Body.Bytes(), &system); err != nil || !slices.Equal(system.HA.Commands, []string{"wire.on", "wire.off"}) {
		t.Errorf("%d, commands %v, %v", rec.Code, system.HA.Commands, err)
	}
}

// A notification that was wiped away comes again.
func TestADismissedRequestIsSentAgain(t *testing.T) {
	t.Parallel()
	f := newFakePlatform(t, nil)
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	first := f.question(1)
	f.send(fake.Step{Dismissal: &platform.Dismissal{Adapter: adapterName, User: ownerID, Key: first.Message.Key}})
	if again := f.question(2); again.Message.Key != first.Message.Key {
		t.Errorf("sent again under %q, want %q", again.Message.Key, first.Message.Key)
	}
}

// Answers go to the approvals and to the certificate monitoring; each knows its own.
func TestAnswersReachTheCertificateMonitoring(t *testing.T) {
	logs := &lockedBuffer{}
	g, err := bareGatewayLogging(t, Config{PublicURL: "https://hm.example.org", CTWatch: true}, wholeAdapter(), jsonLogger(logs))
	if err != nil {
		t.Fatal(err)
	}
	g.host.Answered(platform.Answer{Adapter: adapterName, User: ownerID, Choice: "HM_CT_YES_x"})
	if !strings.Contains(logs.String(), "certificate acknowledgement answer discarded: malformed") {
		t.Errorf("log: %s", logs)
	}
}

func wholeAdapter() *fake.Adapter {
	return &fake.Adapter{ID: adapterName, Offers: platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil),
		Notifier: &fake.Notifier{Adapter: adapterName}, Board: &fake.Board{}, Channels: fake.Channels{}, Frontend: homeAssistantFrontend,
		SignIn: func(string) (platform.SignIn, error) { return &fake.SignIn{}, nil },
		Page:   func(string) string { return "" }, Operations: []string{"wire.on"}}}
}

// One line at the start names what the platform lacks; for a whole one there is none.
func TestTheStartNamesThePartsThePlatformLacks(t *testing.T) {
	const msg = `"msg":"the platform's adapter does not have every optional part"`
	for name, tc := range map[string]struct {
		edit func(*platform.Parts)
		want string
	}{
		"none missing":     {func(*platform.Parts) {}, ""},
		"no notifications": {func(p *platform.Parts) { p.Notifier = nil }, `"missing":["notifier"]`},
		"only the required": {func(p *platform.Parts) { *p = platform.Parts{Executor: p.Executor, Identity: p.Identity} },
			`"missing":["notifier","board","channels","frontend","sign-in","page","operations"]`},
	} {
		logs, a := &lockedBuffer{}, wholeAdapter()
		tc.edit(&a.Offers)
		if _, err := bareGatewayLogging(t, Config{}, a, jsonLogger(logs)); err != nil {
			t.Fatal(err)
		}
		log := logs.String()
		if n := strings.Count(log, msg); tc.want == "" && n != 0 || tc.want != "" && (n != 1 || !strings.Contains(log, `"level":"INFO",`+msg) || !strings.Contains(log, tc.want)) {
			t.Errorf("%s: log %s", name, log)
		}
	}
}

// changingAdapter offers less every time it is asked.
type changingAdapter struct {
	platform.Adapter
	asked int
}

func (c *changingAdapter) Parts() platform.Parts {
	if c.asked++; c.asked > 1 {
		return platform.Parts{}
	}
	return c.Adapter.Parts()
}

// The parts that were checked are the ones used.
func TestThePartsAreAskedForOnce(t *testing.T) {
	a := &changingAdapter{Adapter: wholeAdapter()}
	logs := &lockedBuffer{}
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	done := make(chan int, 1)
	go func() {
		done <- New(Config{DataDir: newCLI(t).envVars["HM_DATA_DIR"], MCPAddr: "127.0.0.1:0"}, a, Program{}, logs).Run(ctx)
	}()
	waitUntil(t, func() bool { return strings.Contains(logs.String(), "home-mandate started") })
	cancel()
	if code := <-done; code != ExitOK || a.asked != 1 {
		t.Errorf("exit %d, asked %d times: %s", code, a.asked, logs)
	}
}
