// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"net/url"
	"strconv"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	// supervisorURL is the Supervisor's API on its own network, supervisorHost the name it
	// has in the hosts file of every app.
	supervisorURL  = "http://" + supervisorHost
	supervisorHost = "supervisor"
	// coreHost is Home Assistant on the Supervisor's network.
	coreHost = "homeassistant"
	// slugTimeout bounds asking the Supervisor for the app's slug at start.
	slugTimeout = 5 * time.Second
	// supervisorLookup bounds the start-up check of the Supervisor's address.
	supervisorLookup = 5 * time.Second
	// panelPath is where Home Assistant's frontend opens an app's panel by its slug,
	// whether or not it is shown in the sidebar (measured with 2026.9.4 and 2026.10.1;
	// /hassio/ingress/<slug> is a 404 there).
	panelPath = "/app/"
)

// ErrBrowserURL: Home Assistant speaks TLS on the Supervisor's network, and the browser's
// URL does not name the host its certificate is for.
var ErrBrowserURL = errors.New("home assistant speaks TLS: ha_browser_url must name the host its certificate is for")

// Supervisor answers what an app learns from Home Assistant's Supervisor at its start.
// CoreInfo and AppSlug are the questions to its API, replaced in tests.
type Supervisor struct {
	Token     platform.Secret
	Plaintext Plaintext
	CoreInfo  func(ctx context.Context, supervisor string, token platform.Secret, plaintext Plaintext) (port int, tls bool, err error)
	AppSlug   func(ctx context.Context, supervisor string, token platform.Secret, plaintext Plaintext) (string, error)
}

// Addresses are where Home-Mandate reaches Home Assistant to sign humans in.
type Addresses struct {
	HTTPURL, WebSocketURL string
	// ServerName is the name the certificate is checked against, empty without TLS.
	ServerName string
}

// Addresses asks how Home Assistant is reached on the Supervisor's network: as
// homeassistant, at the port and with the TLS the household configured. With TLS the
// certificate is checked against the name the browser uses (browserURL): ErrBrowserURL if
// that names none.
func (s Supervisor) Addresses(ctx context.Context, browserURL string) (Addresses, error) {
	port, tls, err := s.CoreInfo(ctx, supervisorURL, s.Token, s.Plaintext)
	if err != nil {
		return Addresses{}, err
	}
	host := net.JoinHostPort(coreHost, strconv.Itoa(port))
	if !tls {
		return Addresses{HTTPURL: "http://" + host, WebSocketURL: "ws://" + host + "/api/websocket"}, nil
	}
	browser, err := url.Parse(browserURL)
	if err != nil || browser.Hostname() == "" {
		return Addresses{}, ErrBrowserURL
	}
	return Addresses{HTTPURL: "https://" + host, WebSocketURL: "wss://" + host + "/api/websocket", ServerName: browser.Hostname()}, nil
}

// Slug returns the app's slug, or "" when the Supervisor does not tell: a tap on a
// notification then opens the Companion App, as before issue #49; the start goes on.
func (s Supervisor) Slug(ctx context.Context, logger *slog.Logger) string {
	asking, cancel := context.WithTimeout(ctx, slugTimeout)
	defer cancel()
	slug, err := s.AppSlug(asking, supervisorURL, s.Token, s.Plaintext)
	if err != nil && ctx.Err() != nil {
		return "" // stopped during start-up
	}
	if err != nil {
		logger.Warn("the app's slug is unknown; a tap on an approval notification opens the Companion App", "error", err)
		return ""
	}
	return slug
}

// SupervisorAt returns want if the Supervisor is there, else the zero address: it names
// itself "supervisor" in every app's hosts file, and if that name does not lead to the
// address the UI trusts, the UI stays locked. A change in Home Assistant OS is noticed,
// never followed blindly.
func SupervisorAt(ctx context.Context, want netip.Addr, lookup func(context.Context, string) ([]netip.Addr, error), logger *slog.Logger) netip.Addr {
	asking, cancel := context.WithTimeout(ctx, supervisorLookup)
	defer cancel()
	addrs, err := lookup(asking, supervisorHost)
	for _, a := range addrs {
		if err == nil && a.Unmap() == want {
			return want
		}
	}
	if ctx.Err() != nil {
		return netip.Addr{} // stopped during start-up
	}
	logger.Error("the Supervisor is not at the address the UI trusts, the UI stays locked",
		"expected", want.String(), "found", fmt.Sprint(addrs), "error", err)
	return netip.Addr{}
}

// Panel returns the pages of the app slug's panel in Home Assistant's frontend
// (platform.Parts.Page): its route tail is the page's path, which the frontend hands the UI
// (web/src/lib/app/panel.ts). Without a slug there is none.
func Panel(slug string) func(path string) string {
	return func(path string) string {
		if slug == "" {
			return ""
		}
		return panelPath + slug + path
	}
}
