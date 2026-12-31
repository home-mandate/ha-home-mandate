// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"context"
	"errors"
	"log/slog"
	"net"
	"net/netip"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/server"
)

// lookupHost resolves a host name; replaced in tests.
var lookupHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// coreInfo asks the Supervisor how Home Assistant serves its HTTP API; replaced in tests.
var coreInfo = hass.CoreInfo

// appSlug asks the Supervisor for the app's slug; replaced in tests.
var appSlug = hass.AppSlug

// Connect reads the configuration from e, asks the Supervisor in app mode, and returns the
// gateway's own configuration and the adapter of Home Assistant, not yet connected. The UI's
// address in it is checked (trustedProxy). Without an adapter the start is over with code:
// what kept it from going on is logged to e.Stderr. A configuration that cannot be used is
// reported in any case; after it was read, a stop (ctx ended) is ExitOK and logs nothing.
func Connect(ctx context.Context, e server.Env) (own server.Config, adapter platform.Adapter, code int) {
	cfg, err := Load(e)
	if err != nil {
		return own, nil, server.StartFailed(e.Stderr, "cannot read the configuration", err)
	}
	cfg, err = appHomeAssistant(ctx, cfg, coreInfo)
	switch {
	case ctx.Err() != nil:
		return own, nil, server.ExitOK // stopped during start-up
	case errors.Is(err, server.ErrInvalidConfig):
		return own, nil, server.StartFailed(e.Stderr, "invalid configuration", err)
	case err != nil:
		// Not StartFailed: no file is involved, so its hint about permissions would mislead.
		slog.New(slog.NewJSONHandler(e.Stderr, nil)).Error("cannot ask the Supervisor how Home Assistant is reached", "error", err)
		return own, nil, server.ExitFailure
	}
	logger := slog.New(slog.NewJSONHandler(e.Stderr, &slog.HandlerOptions{Level: cfg.LogLevel}))
	cfg.UIProxy = trustedProxy(ctx, cfg, lookupHost, logger)
	a, err := newHomeAssistant(ctx, cfg, logger)
	if ctx.Err() != nil {
		return own, nil, server.ExitOK
	}
	if err != nil {
		return own, nil, server.StartFailed(e.Stderr, "cannot start", err)
	}
	return cfg.Config, a, server.ExitOK
}

// newHomeAssistant returns the adapter of Home Assistant for cfg, not yet connected. In app
// mode it asks the Supervisor for the app's slug.
func newHomeAssistant(ctx context.Context, cfg Config, logger *slog.Logger) (*hass.Adapter, error) {
	return hass.NewAdapter(homeAssistantConfig(ctx, cfg, logger))
}

func homeAssistantConfig(ctx context.Context, cfg Config, logger *slog.Logger) hass.AdapterConfig {
	slug := ""
	if cfg.Mode == ModeApp {
		slug = lookUpSlug(ctx, cfg, logger)
	}
	return hass.AdapterConfig{Slug: slug,
		Connection: hass.Config{URL: cfg.HAURL, Token: cfg.HAToken, RootCAs: cfg.HARootCAs, Plaintext: cfg.HAPlaintext, Logger: logger},
		SignIn: hass.SignInConfig{PublicURL: cfg.PublicURL, BrowserURL: cfg.HABrowserURL, HTTPURL: cfg.HAHTTPURL, WebSocketURL: userURL(cfg),
			Roots: cfg.HARootCAs, Plaintext: cfg.HAPlaintext, ServerName: cfg.HAServerName}}
}

// userURL is Home Assistant's WebSocket API for checking a human's token.
func userURL(cfg Config) string {
	if cfg.HAUserURL != "" {
		return cfg.HAUserURL
	}
	return cfg.HAURL
}

// lookUpSlug returns the app's slug, or "" when the Supervisor does not tell
// (hass.Supervisor.Slug).
func lookUpSlug(ctx context.Context, cfg Config, logger *slog.Logger) string {
	return hass.Supervisor{Token: cfg.HAToken, Plaintext: cfg.HAPlaintext, AppSlug: appSlug}.Slug(ctx, logger)
}

// trustedProxy is the one address the UI listener serves (decision U2). In app mode that
// is the Supervisor's fixed address, if the Supervisor is there (hass.SupervisorAt);
// otherwise the UI stays locked.
func trustedProxy(ctx context.Context, cfg Config, lookup func(context.Context, string) ([]netip.Addr, error), logger *slog.Logger) netip.Addr {
	if cfg.Mode != ModeApp {
		return cfg.UIProxy
	}
	return hass.SupervisorAt(ctx, cfg.UIProxy, lookup, logger)
}

// appHomeAssistant sets, in app mode with a public URL, where Home-Mandate reaches Home
// Assistant to sign humans in (hass.Supervisor.Addresses). Without a public URL OAuth is
// off and nothing is asked; container mode takes the configuration as it is.
// An error of the Supervisor is returned as it is; an unusable ha_browser_url wraps
// server.ErrInvalidConfig.
func appHomeAssistant(ctx context.Context, cfg Config,
	info func(context.Context, string, platform.Secret, hass.Plaintext) (int, bool, error)) (Config, error) {
	if cfg.Mode != ModeApp || cfg.PublicURL == "" {
		return cfg, nil
	}
	at, err := hass.Supervisor{Token: cfg.HAToken, Plaintext: cfg.HAPlaintext, CoreInfo: info}.Addresses(ctx, cfg.HABrowserURL)
	if errors.Is(err, hass.ErrBrowserURL) {
		return cfg, invalid("%w", err)
	}
	if err != nil {
		return cfg, err
	}
	cfg.HAHTTPURL, cfg.HAUserURL, cfg.HAServerName = at.HTTPURL, at.WebSocketURL, at.ServerName
	return cfg, nil
}
