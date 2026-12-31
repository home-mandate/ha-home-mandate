// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"context"
	"crypto/x509"
	"errors"
	"log/slog"
	"net/netip"
	"reflect"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/server"
)

// Everything of the configuration that is Home Assistant's reaches the adapter.
func TestTheAdapterGetsTheWholeConfiguration(t *testing.T) {
	saved := appSlug
	t.Cleanup(func() { appSlug = saved })
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "abc_home_mandate", nil
	}
	roots, logger := x509.NewCertPool(), slog.New(slog.DiscardHandler)
	cfg := Config{Config: server.Config{Mode: ModeApp, PublicURL: "https://hm.example.org"}, HAURL: "ws://supervisor/core/websocket", HAToken: "t", HARootCAs: roots,
		HABrowserURL: "https://ha.example.org", HAHTTPURL: "https://homeassistant:8123", HAUserURL: "wss://homeassistant:8123/api/websocket", HAServerName: "ha.example.org"}
	want := hass.AdapterConfig{Slug: "abc_home_mandate",
		Connection: hass.Config{URL: "ws://supervisor/core/websocket", Token: "t", RootCAs: roots, Logger: logger},
		SignIn: hass.SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org", HTTPURL: "https://homeassistant:8123",
			WebSocketURL: "wss://homeassistant:8123/api/websocket", Roots: roots, ServerName: "ha.example.org"}}
	if got := homeAssistantConfig(t.Context(), cfg, logger); !reflect.DeepEqual(got, want) {
		t.Errorf("adapter configuration\n%+v, want\n%+v", got, want)
	}
}

func TestLookUpSlug(t *testing.T) {
	saved := appSlug
	t.Cleanup(func() { appSlug = saved })
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "local_home_mandate", nil
	}
	if got := lookUpSlug(t.Context(), Config{}, slog.New(slog.DiscardHandler)); got != "local_home_mandate" {
		t.Errorf("slug = %q", got)
	}
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "", errors.New("refused")
	}
	if got := lookUpSlug(t.Context(), Config{}, slog.New(slog.DiscardHandler)); got != "" {
		t.Errorf("slug after a refusal = %q", got)
	}
}

// In app mode with a public URL, the addresses of Home Assistant for signing humans in come
// from the Supervisor: port and TLS are settings of the household. With TLS, the
// certificate is checked against the name the browser uses.
func TestAppHomeAssistantFromTheSupervisor(t *testing.T) {
	app := Config{Config: server.Config{Mode: ModeApp, PublicURL: "https://hm.example.org:8765"}, HAToken: "sup",
		HABrowserURL: "https://ha.example.org:8123", HAHTTPURL: "http://homeassistant:8123", HAUserURL: "ws://homeassistant:8123/api/websocket"}
	for _, tc := range []struct {
		name               string
		cfg                Config
		port               int
		tls                bool
		infoErr            error
		http, user, server string
		ok, asked          bool
	}{
		{"plaintext on another port", app, 80, false, nil, "http://homeassistant:80", "ws://homeassistant:80/api/websocket", "", true, true},
		{"own certificate", app, 8123, true, nil, "https://homeassistant:8123", "wss://homeassistant:8123/api/websocket", "ha.example.org", true, true},
		{"supervisor fails", app, 0, false, errors.New("refused"), "", "", "", false, true},
		{"no public URL: OAuth off", Config{Config: server.Config{Mode: ModeApp}}, 0, false, nil, "", "", "", true, false},
		{"container mode", Config{Config: server.Config{Mode: ModeContainer, PublicURL: "https://hm.example.org"}, HAHTTPURL: "https://ha.example.org"},
			0, false, nil, "https://ha.example.org", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			info := func(_ context.Context, supervisor string, token platform.Secret, _ hass.Plaintext) (int, bool, error) {
				asked = true
				if supervisor != "http://supervisor" || token != "sup" {
					t.Errorf("asked %q with %q", supervisor, token)
				}
				return tc.port, tc.tls, tc.infoErr
			}
			got, err := appHomeAssistant(t.Context(), tc.cfg, info)
			if (err == nil) != tc.ok || asked != tc.asked {
				t.Fatalf("err %v, asked %v", err, asked)
			}
			if tc.ok && (got.HAHTTPURL != tc.http || got.HAUserURL != tc.user || got.HAServerName != tc.server) {
				t.Errorf("http %q, user %q, server name %q", got.HAHTTPURL, got.HAUserURL, got.HAServerName)
			}
		})
	}
}

// Decision U2: in app mode the Supervisor must be at the trusted address, else the UI
// stays locked; in container mode the configured proxy is taken as it is.
func TestTrustedProxy(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	supervisor := SupervisorAddr
	at := func(addrs ...string) func(context.Context, string) ([]netip.Addr, error) {
		return func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "supervisor" {
				t.Errorf("looked up %q", host)
			}
			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
	}
	app := Config{Config: server.Config{Mode: ModeApp, UIProxy: supervisor}}
	for _, tc := range []struct {
		name   string
		lookup func(context.Context, string) ([]netip.Addr, error)
		want   netip.Addr
	}{
		{"as expected", at("172.30.32.2"), supervisor},
		{"IPv4-mapped, with IPv6 too", at("fd0c:ac1e:2100::2", "::ffff:172.30.32.2"), supervisor},
		{"moved", at("172.30.40.2"), netip.Addr{}},
		{"nothing", at(), netip.Addr{}},
		{"lookup failed", func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }, netip.Addr{}},
	} {
		if got := trustedProxy(context.Background(), app, tc.lookup, logger); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	proxy := netip.MustParseAddr("10.0.0.2")
	container := Config{Config: server.Config{Mode: ModeContainer, UIProxy: proxy}}
	if got := trustedProxy(context.Background(), container, nil, logger); got != proxy {
		t.Errorf("container mode = %v", got)
	}
	if addrs, err := lookupHost(context.Background(), "localhost"); err != nil || len(addrs) == 0 {
		t.Errorf("lookupHost(localhost) = %v, %v", addrs, err)
	}
}
