// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"

	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// This file is the only one of the running gateway that knows its platform: it turns the
// configuration into the Home Assistant adapter's.

// lookupHost resolves a host name; replaced in tests.
var lookupHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// coreInfo asks the Supervisor how Home Assistant serves its HTTP API; replaced in tests.
var coreInfo = hass.CoreInfo

// appSlug asks the Supervisor for the app's slug; replaced in tests.
var appSlug = hass.AppSlug

// newHomeAssistant returns the adapter of Home Assistant for cfg, not yet connected. In app
// mode it asks the Supervisor for the app's slug.
func newHomeAssistant(ctx context.Context, cfg config.Config, logger *slog.Logger) (*hass.Adapter, error) {
	return hass.NewAdapter(homeAssistantConfig(ctx, cfg, logger))
}

// newGatewayForHomeAssistant returns the gateway on the adapter of Home Assistant, its UI
// open only to a proxy that was checked (trustedProxy).
func newGatewayForHomeAssistant(ctx context.Context, s *state, logger *slog.Logger) (*gateway, error) {
	proxy := trustedProxy(ctx, s.cfg, lookupHost, logger)
	adapter, err := newHomeAssistant(ctx, s.cfg, logger)
	if err != nil {
		return nil, err
	}
	return newGateway(ctx, s, adapter, proxy, logger)
}

func homeAssistantConfig(ctx context.Context, cfg config.Config, logger *slog.Logger) hass.AdapterConfig {
	slug := ""
	if cfg.Mode == config.ModeApp {
		slug = lookUpSlug(ctx, cfg, logger)
	}
	return hass.AdapterConfig{Slug: slug,
		Connection: hass.Config{URL: cfg.HAURL, Token: cfg.HAToken, RootCAs: cfg.HARootCAs, Plaintext: cfg.HAPlaintext, Logger: logger},
		SignIn: hass.SignInConfig{PublicURL: cfg.PublicURL, BrowserURL: cfg.HABrowserURL, HTTPURL: cfg.HAHTTPURL, WebSocketURL: userURL(cfg),
			Roots: cfg.HARootCAs, Plaintext: cfg.HAPlaintext, ServerName: cfg.HAServerName}}
}

// userURL is Home Assistant's WebSocket API for checking a human's token.
func userURL(cfg config.Config) string {
	if cfg.HAUserURL != "" {
		return cfg.HAUserURL
	}
	return cfg.HAURL
}

// lookUpSlug returns the app's slug, or "" when the Supervisor does not tell
// (hass.Supervisor.Slug).
func lookUpSlug(ctx context.Context, cfg config.Config, logger *slog.Logger) string {
	return hass.Supervisor{Token: cfg.HAToken, Plaintext: cfg.HAPlaintext, AppSlug: appSlug}.Slug(ctx, logger)
}

// trustedProxy is the one address the UI listener serves (decision U2). In app mode that
// is the Supervisor's fixed address, if the Supervisor is there (hass.SupervisorAt);
// otherwise the UI stays locked.
func trustedProxy(ctx context.Context, cfg config.Config, lookup func(context.Context, string) ([]netip.Addr, error), logger *slog.Logger) netip.Addr {
	if cfg.Mode != config.ModeApp {
		return cfg.IngressProxy
	}
	return hass.SupervisorAt(ctx, cfg.IngressProxy, lookup, logger)
}

// appHomeAssistant sets, in app mode with a public URL, where Home-Mandate reaches Home
// Assistant to sign humans in (hass.Supervisor.Addresses). Without a public URL OAuth is
// off and nothing is asked; container mode takes the configuration as it is.
// An error of the Supervisor is returned as it is; an unusable ha_browser_url wraps
// config.ErrInvalid.
func appHomeAssistant(ctx context.Context, cfg config.Config,
	info func(context.Context, string, platform.Secret, hass.Plaintext) (int, bool, error)) (config.Config, error) {
	if cfg.Mode != config.ModeApp || cfg.PublicURL == "" {
		return cfg, nil
	}
	at, err := hass.Supervisor{Token: cfg.HAToken, Plaintext: cfg.HAPlaintext, CoreInfo: info}.Addresses(ctx, cfg.HABrowserURL)
	if errors.Is(err, hass.ErrBrowserURL) {
		return cfg, fmt.Errorf("%w: %w", config.ErrInvalid, err)
	}
	if err != nil {
		return cfg, err
	}
	cfg.HAHTTPURL, cfg.HAUserURL, cfg.HAServerName = at.HTTPURL, at.WebSocketURL, at.ServerName
	return cfg, nil
}
