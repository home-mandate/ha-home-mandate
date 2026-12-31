// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"log/slog"
	"net/netip"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

func TestSupervisorAddresses(t *testing.T) {
	refused := errors.New("refused")
	for name, tc := range map[string]struct {
		port    int
		tls     bool
		err     error
		browser string
		want    Addresses
		wantErr error
	}{
		"plaintext": {8123, false, nil, "", Addresses{HTTPURL: "http://homeassistant:8123", WebSocketURL: "ws://homeassistant:8123/api/websocket"}, nil},
		"TLS": {443, true, nil, "https://ha.example.org:8443",
			Addresses{HTTPURL: "https://homeassistant:443", WebSocketURL: "wss://homeassistant:443/api/websocket", ServerName: "ha.example.org"}, nil},
		"TLS, no host":      {443, true, nil, "/x", Addresses{}, ErrBrowserURL},
		"TLS, no URL":       {443, true, nil, "%zz", Addresses{}, ErrBrowserURL},
		"no answer":         {0, false, refused, "", Addresses{}, refused},
		"plaintext, no URL": {80, false, nil, "%zz", Addresses{HTTPURL: "http://homeassistant:80", WebSocketURL: "ws://homeassistant:80/api/websocket"}, nil},
	} {
		s := Supervisor{Token: "t", CoreInfo: func(_ context.Context, supervisor string, token platform.Secret, _ Plaintext) (int, bool, error) {
			if supervisor != "http://supervisor" || token != "t" {
				t.Errorf("asked %s", supervisor)
			}
			return tc.port, tc.tls, tc.err
		}}
		if got, err := s.Addresses(t.Context(), tc.browser); got != tc.want || !errors.Is(err, tc.wantErr) {
			t.Errorf("%s: %+v, %v", name, got, err)
		}
	}
}

func TestSupervisorSlug(t *testing.T) {
	logs := &lockedBuffer{}
	s := Supervisor{AppSlug: func(ctx context.Context, _ string, _ platform.Secret, _ Plaintext) (string, error) {
		if _, bounded := ctx.Deadline(); !bounded {
			t.Error("asked without a limit")
		}
		return "local_home_mandate", nil
	}}
	logger := slog.New(slog.NewTextHandler(logs, nil))
	if got := s.Slug(t.Context(), logger); got != "local_home_mandate" || logs.String() != "" {
		t.Errorf("%q, log %s", got, logs)
	}
	s.AppSlug = func(context.Context, string, platform.Secret, Plaintext) (string, error) {
		return "x", errors.New("refused")
	}
	if got := s.Slug(t.Context(), logger); got != "" || !strings.Contains(logs.String(), "the app's slug is unknown") {
		t.Errorf("%q, log %s", got, logs)
	}
}

func TestSupervisorAt(t *testing.T) {
	want := netip.MustParseAddr("172.30.32.2")
	for name, tc := range map[string]struct {
		found []netip.Addr
		err   error
		ok    bool
	}{
		"there":         {[]netip.Addr{netip.MustParseAddr("::ffff:172.30.32.2")}, nil, true},
		"elsewhere":     {[]netip.Addr{netip.MustParseAddr("172.30.32.3")}, nil, false},
		"with an error": {[]netip.Addr{want}, errors.New("no such host"), false},
	} {
		logs := &lockedBuffer{}
		got := SupervisorAt(t.Context(), want, func(context.Context, string) ([]netip.Addr, error) { return tc.found, tc.err }, slog.New(slog.NewTextHandler(logs, nil)))
		if tc.ok != (got == want) || tc.ok == strings.Contains(logs.String(), "level=ERROR msg=\"the Supervisor is not at the address the UI trusts, the UI stays locked\"") {
			t.Errorf("%s: %v, log %s", name, got, logs)
		}
	}
}
