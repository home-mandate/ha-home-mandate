// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"net/netip"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// What the tests of this package use of the Home Assistant adapter, which they run on until
// they run on platform/fake: only this file and command_test.go import it.

const adapterName = hass.AdapterName

// homeAssistantFrontend tells who asks behind Home Assistant's Ingress.
var homeAssistantFrontend = hass.Ingress{}

// homeAssistantPanel links to the app's panel.
var homeAssistantPanel = hass.Panel

// supervisorAddr is the proxy in front of the UI.
var supervisorAddr = netip.MustParseAddr("172.30.32.2")

// home is a Home Assistant to run on.
type home struct {
	url     string // of its WebSocket API
	browser string // its origin for the sign-in, "" without one
	// retryMin is the adapter's first pause before it asks again; 0 for its own.
	retryMin time.Duration
}

// homeAt is the Home Assistant at the http URL url, where people sign in at browser.
func homeAt(url string, browser ...string) home {
	return home{url: "ws" + strings.TrimPrefix(url, "http") + "/api/websocket", browser: strings.Join(browser, "")}
}

func (h home) adapterConfig(cfg Config, logger *slog.Logger) hass.AdapterConfig {
	return hass.AdapterConfig{Connection: hass.Config{URL: h.url, Token: "t", Logger: logger},
		SignIn: hass.SignInConfig{PublicURL: cfg.PublicURL, BrowserURL: h.browser, HTTPURL: h.browser, WebSocketURL: h.url}, RetryMin: h.retryMin}
}

// newGatewayForHomeAssistant is newGateway on h.
func newGatewayForHomeAssistant(ctx context.Context, s *state, h home, logger *slog.Logger) (*gateway, error) {
	adapter, err := hass.NewAdapter(h.adapterConfig(s.cfg, logger))
	if err != nil {
		return nil, err
	}
	return newCheckedGateway(ctx, s, adapter, logger)
}

// homeAssistantSignIn makes the sign-ins of h for cfg.
func homeAssistantSignIn(t *testing.T, cfg Config, h home) func(callback string) (platform.SignIn, error) {
	t.Helper()
	adapter, err := hass.NewAdapter(h.adapterConfig(cfg, slog.New(slog.DiscardHandler)))
	if err != nil {
		t.Fatal(err)
	}
	return adapter.Parts().SignIn
}

// openTestStore opens the database in dir as serve does.
func openTestStore(ctx context.Context, dir string) (*state, error) {
	return openStore(ctx, dir, peopleOf{adapter: hass.AdapterName, check: hass.CheckChannel})
}

// phoneChannel is a phone as the command line stores it.
func phoneChannel(service string) platform.Channel { return commandLine(Env{}).phone(service) }

// commandLine is the program in e; serve runs on the Home Assistant at HM_HA_URL.
func commandLine(e Env) CommandLine {
	program := Program{Version: "dev"}
	return CommandLine{Env: e, Program: program, Adapter: hass.AdapterName, CheckChannel: hass.CheckChannel, Serve: func(ctx context.Context) int {
		cfg, err := LoadConfig(e, nil)
		if err != nil {
			return StartFailed(e.Stderr, "", err)
		}
		adapter, err := hass.NewAdapter(hass.AdapterConfig{Connection: hass.Config{URL: e.Getenv("HM_HA_URL"), Token: platform.Secret(e.Getenv("HM_HA_TOKEN")),
			Logger: slog.New(slog.NewJSONHandler(e.Stderr, nil))}})
		if err != nil {
			return StartFailed(e.Stderr, "cannot start", err)
		}
		return New(cfg, adapter, program, e.Stderr).Run(ctx)
	}}
}

func run(ctx context.Context, args []string, e Env) int { return commandLine(e).Run(ctx, args) }
