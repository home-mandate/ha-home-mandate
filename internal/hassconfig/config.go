// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hassconfig is Home Assistant's part of the gateway's configuration and start. It
// tells the two modes apart: the app of Home Assistant OS, configured by the Supervisor's
// /data/options.json and SUPERVISOR_TOKEN, and the container, configured by HM_* variables
// (Load). It asks the Supervisor what an app learns from it and makes the adapter (Connect).
// Everything is validated strictly; a bad value stops the start.
//
// The gateway's own settings are the package server's in both modes: its variables in the
// container, and the app's options handed to it as if they were these variables.
package hassconfig

import (
	"crypto/x509"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"net/url"
	"path/filepath"
	"slices"
	"strconv"
	"strings"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/server"
)

// The operating modes (docs/ARCHITECTURE.md section 8), as Config.Mode names them.
const (
	ModeApp       = "app"
	ModeContainer = "container"
)

const (
	envSupervisorToken = "SUPERVISOR_TOKEN"
	maxTokenBytes      = 4096
)

// Config is the validated configuration: the gateway's own and what connects it to Home
// Assistant. After Load, UIProxy is the address the UI trusts, not yet checked (Connect).
type Config struct {
	server.Config

	HAURL   string
	HAToken platform.Secret
	// HAPlaintext are the hosts of Home Assistant reached without TLS: the Supervisor and
	// Home Assistant on the hassio network in app mode, loopback only in container mode.
	HAPlaintext hass.Plaintext
	// HARootCAs replaces the system roots for wss:// to Home Assistant (HM_HA_CA_FILE),
	// e.g. for a self-signed certificate. Nil means the system roots.
	HARootCAs *x509.CertPool
	// HABrowserURL is the origin of Home Assistant as the human's browser reaches it, for
	// the sign-in redirect; empty in app mode without the option.
	HABrowserURL string
	// HAUserURL is Home Assistant's WebSocket API for checking a human's token: HAURL in
	// container mode; in app mode Home Assistant itself, since the Supervisor's proxy takes
	// only the app's own token. Port and TLS in app mode come from the Supervisor at start.
	HAUserURL string
	// HAServerName, if set, is the name Home Assistant's certificate is checked against
	// (app mode with TLS in Home Assistant: reached as homeassistant, certified for the
	// name of HABrowserURL).
	HAServerName string
	// HAHTTPURL is the origin of Home Assistant's HTTP API as Home-Mandate reaches it,
	// for exchanging and revoking sign-in codes.
	HAHTTPURL string
}

// String omits nothing but the token, which Secret redacts.
func (c Config) String() string {
	proxy := ""
	if c.Proxy.IsValid() {
		proxy = c.Proxy.String()
	}
	return fmt.Sprintf("mode=%s data=%s ha=%s token=%s tls=%t mcp=%s proxy=%s ingress=%s public=%s approval=%s wait=%s log=%s dpop=%s ct=%t ct_key=%t",
		c.Mode, c.DataDir, c.HAURL, c.HAToken, c.TLSCert != "", c.MCPAddr, proxy, c.UIAddr, c.PublicURL, c.ApprovalTimeout,
		c.ApprovalWait, c.LogLevel, c.DPoP, c.CTWatch, c.CTKey != "")
}

// DataDir is the data directory where Home Assistant's Supervisor decides it, and "" in
// container mode, where HM_DATA_DIR does (server.CommandLine.DataDir). The administration
// commands need nothing else, no Home Assistant credentials.
func DataDir(getenv func(string) string) string {
	if getenv(envSupervisorToken) != "" {
		return appDataDir
	}
	return ""
}

// Load reads the configuration. Its errors wrap server.ErrInvalidConfig.
func Load(e server.Env) (Config, error) {
	if token := e.Getenv(envSupervisorToken); token != "" {
		if e.Getenv("HM_PROXY") != "" {
			return Config{}, invalid("HM_PROXY is not available in app mode")
		}
		return loadApp(platform.Secret(token), e)
	}
	return loadContainer(e)
}

func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{server.ErrInvalidConfig}, args...)...)
}

// firstOf returns the error of the setting that comes first in order, nil without one. Two
// parts of the configuration are read apart, each in its own order, and a household with
// several wrong values is told of them in the order of the documentation. A setting order
// does not know comes last.
func firstOf(order []string, errs ...error) error {
	var all server.ConfigError
	for _, err := range errs {
		var one server.SettingError
		var several server.ConfigError
		switch {
		case errors.As(err, &several):
			all = append(all, several...)
		case errors.As(err, &one):
			all = append(all, one)
		}
	}
	if len(all) == 0 {
		return errors.Join(errs...)
	}
	place := func(e server.SettingError) int {
		if i := slices.Index(order, e.Setting); i >= 0 {
			return i
		}
		return len(order)
	}
	return slices.MinFunc(all, func(a, b server.SettingError) int { return place(a) - place(b) }).Err
}

// setting returns err as the error of the setting name, nil without one.
func setting(name string, err error) error {
	if err == nil {
		return nil
	}
	return server.SettingError{Setting: name, Err: err}
}

// containerOrder is the order in which a wrong variable is reported.
var containerOrder = []string{"HM_HA_URL", "HM_HA_TOKEN", "HM_DATA_DIR", "HM_HA_CA_FILE", "HM_TLS_CERT", "HM_PROXY", "HM_MCP_ADDR", "HM_PDP_ADDR",
	"HM_INGRESS_ADDR", "HM_INGRESS_PROXY", "HM_APPROVAL_TIMEOUT", "HM_APPROVAL_WAIT", "HM_DPOP", "HM_CT_WATCH", "HM_CT_SSLMATE_KEY", "HM_LOG_LEVEL",
	"HM_PUBLIC_URL", "HM_HA_BROWSER_URL"}

func loadContainer(e server.Env) (Config, error) {
	token, tokenErr := containerToken(e)
	own, err := server.LoadConfig(e, nil)
	errs := []error{setting("HM_HA_TOKEN", tokenErr), err}
	note := func(name string, err error) { errs = append(errs, setting(name, err)) }
	cfg := Config{Config: own, HAURL: e.Getenv("HM_HA_URL"), HAToken: token}
	cfg.Mode = ModeContainer
	if !strings.HasPrefix(cfg.HAURL, "ws://") && !strings.HasPrefix(cfg.HAURL, "wss://") {
		note("HM_HA_URL", invalid("HM_HA_URL must be a ws:// or wss:// URL"))
	}
	cfg.HARootCAs, err = caPool(e.Getenv("HM_HA_CA_FILE"), e.ReadFile)
	note("HM_HA_CA_FILE", err)
	cfg.UIAddr, err = ingressAddr(e.Getenv("HM_INGRESS_ADDR"))
	note("HM_INGRESS_ADDR", err)
	cfg.UIProxy, err = ingressProxy(e.Getenv("HM_INGRESS_PROXY"), cfg.UIAddr != "")
	note("HM_INGRESS_PROXY", err)
	cfg.HAHTTPURL, cfg.HAUserURL = httpOrigin(cfg.HAURL), cfg.HAURL
	cfg.HABrowserURL = cfg.HAHTTPURL
	if s := e.Getenv("HM_HA_BROWSER_URL"); s != "" {
		cfg.HABrowserURL, err = browserURL(s)
		note("HM_HA_BROWSER_URL", err)
	}
	if err := firstOf(containerOrder, errs...); err != nil {
		return Config{}, err
	}
	return cfg, nil
}

// containerToken reads the access token from HM_HA_TOKEN_FILE (preferred) or HM_HA_TOKEN,
// which it then takes out of the environment.
func containerToken(e server.Env) (platform.Secret, error) {
	token, err := server.ReadSecret(e, "HM_HA_TOKEN")
	if err != nil {
		return "", err
	}
	if token == "" || len(token) > maxTokenBytes {
		return "", invalid("HM_HA_TOKEN or HM_HA_TOKEN_FILE is required")
	}
	return token, nil
}

// caPool reads PEM certificates to trust for Home Assistant; "" means system roots.
func caPool(file string, readFile func(string) ([]byte, error)) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	if !filepath.IsAbs(file) {
		return nil, invalid("HM_HA_CA_FILE must be absolute")
	}
	data, err := readFile(file)
	if err != nil {
		return nil, invalid("HM_HA_CA_FILE: %w", err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, invalid("HM_HA_CA_FILE contains no PEM certificate")
	}
	return pool, nil
}

// ingressProxy reads HM_INGRESS_PROXY: required with HM_INGRESS_ADDR, one IP address (no
// range, zone, unspecified or multicast address), meaningless without it.
func ingressProxy(value string, listening bool) (netip.Addr, error) {
	switch {
	case value == "" && listening:
		return netip.Addr{}, invalid("HM_INGRESS_ADDR needs HM_INGRESS_PROXY, the address of the proxy in front of it")
	case value == "":
		return netip.Addr{}, nil
	case !listening:
		return netip.Addr{}, invalid("HM_INGRESS_PROXY without HM_INGRESS_ADDR")
	}
	return server.ParseProxy("HM_INGRESS_PROXY", value)
}

// ingressAddr accepts host:port with a numeric port, or nothing (no UI listener).
func ingressAddr(addr string) (string, error) {
	if addr == "" {
		return "", nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", invalid("HM_INGRESS_ADDR: %w", err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", invalid("HM_INGRESS_ADDR needs a port between 1 and 65535")
	}
	return addr, nil
}

// browserURL validates HM_HA_BROWSER_URL or the ha_browser_url option.
func browserURL(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	u, err := server.ParseOrigin("Home Assistant browser URL", s)
	if err != nil {
		return "", err
	}
	return u.String(), nil
}

// httpOrigin turns the WebSocket URL of Home Assistant into the origin of its HTTP API.
// An unparsable URL gives "", it is rejected by the Home Assistant client anyway.
func httpOrigin(wsURL string) string {
	u, err := url.Parse(wsURL)
	if err != nil || u.Host == "" {
		return ""
	}
	scheme := "https"
	if u.Scheme == "ws" {
		scheme = "http"
	}
	return (&url.URL{Scheme: scheme, Host: strings.ToLower(u.Host)}).String()
}
