// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/netip"
	"path"
	"strconv"
	"strings"
	"unicode"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/server"
)

const (
	appDataDir   = "/data"
	appOptions   = "/data/options.json"
	appSSLDir    = "/ssl"
	supervisorWS = "ws://supervisor/core/websocket"
	ingressPort  = "8099"
)

// appHAHTTP is Home Assistant's HTTP API on the internal network of the Supervisor; the
// Supervisor proxy (http://supervisor/core) forwards only /api and the WebSocket, not
// /auth. Reached in plaintext as appPlaintext allows.
const (
	appHAHTTP = "http://homeassistant:8123"
	appHAUser = "ws://homeassistant:8123/api/websocket"
)

// SupervisorAddr is the Supervisor's address in Home Assistant OS: the hassio network
// 172.30.32.0/23 and the Supervisor at .2 are constants of the Supervisor.
var SupervisorAddr = netip.MustParseAddr("172.30.32.2")

// hassioNetwork is the Supervisor's network: Home Assistant Core at 172.30.32.1, the
// Supervisor at SupervisorAddr.
var hassioNetwork = netip.MustParsePrefix("172.30.32.0/23")

// appPlaintext allows plaintext in app mode exactly to the Supervisor proxy
// (ws://supervisor/core/websocket) and Home Assistant's HTTP API (appHAHTTP), and only
// while they resolve into the hassio network.
var appPlaintext = hass.Plaintext{Hosts: []string{"supervisor", "homeassistant"}, Network: hassioNetwork}

type appOptionsFile struct {
	TLSCertFile            string `json:"tls_certfile"`
	TLSKeyFile             string `json:"tls_keyfile"`
	ApprovalTimeoutSeconds int    `json:"approval_timeout_seconds"`
	ApprovalWaitSeconds    int    `json:"approval_wait_seconds"`
	LogLevel               string `json:"log_level"`
	PublicURL              string `json:"public_url"`
	HABrowserURL           string `json:"ha_browser_url"`
	DPoP                   string `json:"dpop"`
	CTWatch                string `json:"ct_watch"`
	CTSSLMateKey           string `json:"ct_sslmate_key"`
}

// optionNames are the options behind the gateway's own variables, for its errors.
var optionNames = map[string]string{"HM_DPOP": "dpop", "HM_CT_WATCH": "ct_watch", "HM_CT_SSLMATE_KEY": "ct_sslmate_key"}

// appOrder is the order in which a wrong option is reported, by the variable that carries
// it; the options that are Home Assistant's own have their own name.
var appOrder = []string{"HM_TLS_CERT", "HM_APPROVAL_TIMEOUT", "HM_APPROVAL_WAIT", "HM_LOG_LEVEL", "HM_DPOP", "HM_CT_WATCH", "HM_CT_SSLMATE_KEY", "HM_PUBLIC_URL", "ha_browser_url"}

// variables are the options as the gateway's own variables, with the certificate at cert
// and key. The environment's do not count, except HM_AUDIT_KEY_FILE, which has no option.
func (o appOptionsFile) variables(e server.Env, cert, key string) map[string]string {
	v := map[string]string{
		"HM_DATA_DIR": appDataDir, "HM_AUDIT_KEY_FILE": e.Getenv("HM_AUDIT_KEY_FILE"), "HM_TLS_CERT": cert, "HM_TLS_KEY": key,
		"HM_APPROVAL_TIMEOUT": strconv.Itoa(o.ApprovalTimeoutSeconds), "HM_LOG_LEVEL": o.LogLevel, "HM_PUBLIC_URL": o.PublicURL,
		"HM_DPOP": o.DPoP, "HM_CT_WATCH": o.CTWatch, "HM_CT_SSLMATE_KEY": o.CTSSLMateKey,
	}
	if o.ApprovalWaitSeconds != 0 { // unset
		v["HM_APPROVAL_WAIT"] = strconv.Itoa(o.ApprovalWaitSeconds)
	}
	return v
}

func readOptions(readFile func(string) ([]byte, error)) (appOptionsFile, error) {
	var opts appOptionsFile
	data, err := readFile(appOptions)
	if err != nil {
		return opts, invalid("read %s: %w", appOptions, err)
	}
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&opts); err != nil {
		return opts, invalid("%s: %w", appOptions, err)
	}
	return opts, nil
}

func loadApp(token platform.Secret, e server.Env) (Config, error) {
	opts, err := readOptions(e.ReadFile)
	if err != nil {
		return Config{}, err
	}
	cert, key, tlsErr := sslPaths(opts.TLSCertFile, opts.TLSKeyFile)
	vars := opts.variables(e, cert, key)
	own, ownErr := server.LoadConfig(server.Env{
		Getenv: func(name string) string { return vars[name] }, ReadFile: e.ReadFile, Stat: e.Stat,
		Unsetenv: func(string) error { return nil }, // an option is in no environment
	}, optionNames)
	browser, browserErr := browserURL(opts.HABrowserURL)
	if browserErr == nil && browser == "" && opts.PublicURL != "" {
		browserErr = invalid("public_url needs ha_browser_url for the sign-in of humans")
	}
	if err := firstOf(appOrder, setting("HM_TLS_CERT", tlsErr), ownErr, setting("ha_browser_url", browserErr)); err != nil {
		return Config{}, err
	}
	cfg := Config{Config: own, HAURL: supervisorWS, HAToken: token, HAPlaintext: appPlaintext, HABrowserURL: browser, HAHTTPURL: appHAHTTP, HAUserURL: appHAUser}
	cfg.Mode, cfg.InPlatform = ModeApp, true
	cfg.UIAddr, cfg.UIProxy = ":"+ingressPort, SupervisorAddr
	return cfg, nil
}

// sslPaths accepts plain file names in /ssl only: no separators, no "..", no hidden files,
// no spaces or control characters. Both empty means no TLS: the MCP endpoint listens on
// localhost only.
func sslPaths(cert, key string) (string, string, error) {
	switch {
	case cert == "" && key == "":
		return "", "", nil
	case cert == "" || key == "":
		empty, set := "tls_certfile", "tls_keyfile"
		if key == "" {
			empty, set = set, empty
		}
		return "", "", fmt.Errorf("%w: %s is empty but %s is set; set both to file names in %s (e.g. fullchain.pem, privkey.pem) "+
			"or leave both empty to serve the MCP endpoint on localhost only", server.ErrInvalidConfig, empty, set, appSSLDir)
	}
	if err := sslName("tls_certfile", cert, "fullchain.pem"); err != nil {
		return "", "", err
	}
	if err := sslName("tls_keyfile", key, "privkey.pem"); err != nil {
		return "", "", err
	}
	return path.Join(appSSLDir, cert), path.Join(appSSLDir, key), nil
}

// sslName checks the value of one TLS option. Spaces are refused, not trimmed: a name that
// only looks right would not be found and would leave the endpoint without TLS.
func sslName(option, name, example string) error {
	if strings.IndexFunc(name, func(r rune) bool { return unicode.IsSpace(r) || unicode.IsControl(r) }) >= 0 {
		return fmt.Errorf("%w: %s %q contains a space or control character; remove it and enter the plain file name in %s, e.g. %s",
			server.ErrInvalidConfig, option, name, appSSLDir, example)
	}
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") || path.Clean(name) != name {
		return invalid("%s %q must be a plain file name in %s without a path, e.g. %s", option, name, appSSLDir, example)
	}
	return nil
}
