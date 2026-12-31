// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// What the gateway hands from the configuration to the adapter and from the adapter to
// the rest: each of these is one line that nothing else would miss.

// Everything of the configuration that is Home Assistant's reaches the adapter.
func TestTheAdapterGetsTheWholeConfiguration(t *testing.T) {
	saved := appSlug
	t.Cleanup(func() { appSlug = saved })
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "abc_home_mandate", nil
	}
	roots, logger := x509.NewCertPool(), slog.New(slog.DiscardHandler)
	cfg := config.Config{Mode: config.ModeApp, HAURL: "ws://supervisor/core/websocket", HAToken: "t", HARootCAs: roots, PublicURL: "https://hm.example.org",
		HABrowserURL: "https://ha.example.org", HAHTTPURL: "https://homeassistant:8123", HAUserURL: "wss://homeassistant:8123/api/websocket", HAServerName: "ha.example.org"}
	want := hass.AdapterConfig{Slug: "abc_home_mandate",
		Connection: hass.Config{URL: "ws://supervisor/core/websocket", Token: "t", RootCAs: roots, Logger: logger},
		SignIn: hass.SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org", HTTPURL: "https://homeassistant:8123",
			WebSocketURL: "wss://homeassistant:8123/api/websocket", Roots: roots, ServerName: "ha.example.org"}}
	if got := homeAssistantConfig(t.Context(), cfg, logger); !reflect.DeepEqual(got, want) {
		t.Errorf("adapter configuration\n%+v, want\n%+v", got, want)
	}
}

// uiRequest asks the UI's listener as the Supervisor does for the owner.
func uiRequest(g *gateway, path string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = netip.AddrPortFrom(config.SupervisorAddr, 1234).String()
	req.Header.Set("X-Remote-User-Id", ownerID)
	rec := httptest.NewRecorder()
	g.api.Handler().ServeHTTP(rec, req)
	return rec
}

// In app mode the UI serves the Supervisor only where it was found: whoever builds the
// gateway gets the check with it.
func TestTheUIStaysLockedWithoutTheSupervisorAtItsAddress(t *testing.T) {
	savedLookup, savedSlug := lookupHost, appSlug
	t.Cleanup(func() { lookupHost, appSlug = savedLookup, savedSlug })
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "abc_home_mandate", nil
	}
	for addr, want := range map[string]int{config.SupervisorAddr.String(): http.StatusOK, "172.30.40.2": http.StatusForbidden} {
		lookupHost = func(context.Context, string) ([]netip.Addr, error) {
			return []netip.Addr{netip.MustParseAddr(addr)}, nil
		}
		s, err := openStore(t.Context(), newCLI(t).envVars["HM_DATA_DIR"])
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = s.store.Close() })
		s.cfg = config.Config{Mode: config.ModeApp, HAURL: "ws://localhost:1/api/websocket", HAToken: "t", MCPAddr: "127.0.0.1:0", IngressProxy: config.SupervisorAddr}
		g, err := newGatewayForHomeAssistant(t.Context(), s, slog.New(slog.DiscardHandler))
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = g.listener.Close() })
		if rec := uiRequest(g, "/"); rec.Code != want {
			t.Errorf("the Supervisor at %s: %d, want %d", addr, rec.Code, want)
		}
	}
}

// The UI shows the operations the adapter names.
func TestTheUIShowsTheOperationsOfTheAdapter(t *testing.T) {
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.adapter.Offers.Operations, f.adapter.Offers.Frontend = []string{"wire.on", "wire.off"}, hass.Ingress{}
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
	f.send(fake.Step{Dismissal: &platform.Dismissal{Adapter: hass.AdapterName, User: ownerID, Key: first.Message.Key}})
	if again := f.question(2); again.Message.Key != first.Message.Key {
		t.Errorf("sent again under %q, want %q", again.Message.Key, first.Message.Key)
	}
}

// Answers go to the approvals and to the certificate monitoring; each knows its own.
func TestAnswersReachTheCertificateMonitoring(t *testing.T) {
	logs := &lockedBuffer{}
	g, err := bareGatewayLogging(t, config.Config{PublicURL: "https://hm.example.org", CTWatch: true}, wholeAdapter(), jsonLogger(logs))
	if err != nil {
		t.Fatal(err)
	}
	g.host.Answered(platform.Answer{Adapter: hass.AdapterName, User: ownerID, Choice: "HM_CT_YES_x"})
	if !strings.Contains(logs.String(), "certificate acknowledgement answer discarded: malformed") {
		t.Errorf("log: %s", logs)
	}
}

func wholeAdapter() *fake.Adapter {
	return &fake.Adapter{ID: hass.AdapterName, Offers: platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil),
		Notifier: &fake.Notifier{Adapter: hass.AdapterName}, Board: &fake.Board{}, Channels: fake.Channels{}, Frontend: hass.Ingress{},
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
		if _, err := bareGatewayLogging(t, config.Config{}, a, jsonLogger(logs)); err != nil {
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
	g, err := bareGateway(t, config.Config{}, a)
	if err != nil || a.asked != 1 {
		t.Fatalf("asked %d times, %v", a.asked, err)
	}
	if _, err := g.parts.Identity.Persons(t.Context()); err != nil {
		t.Error(err)
	}
}
