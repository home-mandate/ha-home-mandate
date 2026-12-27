// SPDX-License-Identifier: AGPL-3.0-or-later

// Package config reads the configuration: in app mode (Home Assistant OS) from the
// Supervisor's /data/options.json and SUPERVISOR_TOKEN, in container mode from HM_*
// environment variables. Everything is validated strictly; a bad value stops the start.
package config

import (
	"bytes"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/netip"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// ErrInvalid means the configuration cannot be used.
var ErrInvalid = errors.New("config: invalid configuration")

// Mode is the operating mode (docs/ARCHITECTURE.md section 8).
type Mode string

const (
	ModeApp       Mode = "app"
	ModeContainer Mode = "container"
)

const (
	appDataDir   = "/data"
	appOptions   = "/data/options.json"
	appSSLDir    = "/ssl"
	supervisorWS = "ws://supervisor/core/websocket"
	mcpPort      = "8765"
	ingressPort  = "8099"
	minApproval  = 30 * time.Second
	// The wait for an approval within one tool call stays below the clients' cut-off of
	// about 60 seconds.
	minApprovalWait = 5 * time.Second
	maxApprovalWait = 55 * time.Second
	maxApproval     = 600 * time.Second
	maxTokenBytes   = 4096

	// DefaultApprovalTimeout is the timeout of approval requests unless configured.
	DefaultApprovalTimeout = 2 * time.Minute
	// DefaultApprovalWait is how long a tool call waits for an approval before the agent
	// gets the pending result (issue #27), unless configured.
	DefaultApprovalWait = 45 * time.Second
)

// Config is the validated configuration.
type Config struct {
	Mode    Mode
	DataDir string
	HAURL   string
	HAToken platform.Secret
	// HAPlaintext are the hosts of Home Assistant reached without TLS: the Supervisor and
	// Home Assistant on the hassio network in app mode, loopback only in container mode.
	HAPlaintext hass.Plaintext
	// HARootCAs replaces the system roots for wss:// to Home Assistant (HM_HA_CA_FILE),
	// e.g. for a self-signed certificate. Nil means the system roots.
	HARootCAs *x509.CertPool
	// TLSCert and TLSKey are absolute paths, both set or both empty.
	TLSCert, TLSKey string
	// MCPAddr is the listen address of the MCP endpoint; without TLS and without Proxy it
	// is a loopback address (decision 1).
	MCPAddr string
	// Proxy is the one address of the reverse proxy in front of the MCP listener
	// (HM_PROXY, decision 1, addition of 2026-10-08): the proxy ends TLS, only it is served,
	// and only its X-Forwarded-For is read. Invalid means no proxy.
	Proxy netip.Addr
	// PDPAddr, if set, serves the AuthZEN endpoint for other gateways; loopback only.
	PDPAddr string
	// IngressAddr is the listen address of the local UI behind Home Assistant Ingress:
	// always :8099 in app mode, opt-in through HM_INGRESS_ADDR in container mode (decision
	// U3). Whatever the address, only requests from the Supervisor (172.30.32.2) are served.
	IngressAddr string
	// IngressProxy is the one address requests to the UI listener may come from: the
	// Supervisor (172.30.32.2, fixed in Home Assistant OS) in app mode, HM_INGRESS_PROXY in
	// container mode (decision U2). Exactly one IP, never a range.
	IngressProxy netip.Addr
	// PublicURL is the origin agents and browsers reach Home-Mandate at, e.g.
	// https://hm.example.org:8765: OAuth issuer, base of the MCP resource and of the
	// sign-in pages. Empty means OAuth is off. Plaintext only for loopback (decision 1).
	PublicURL string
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
	// ApprovalTimeout is the upper limit for waiting for an approval; a mandate may
	// only shorten it.
	ApprovalTimeout time.Duration
	// ApprovalWait is how long a tool call waits for an approval before the agent gets
	// the pending result; a request whose timeout is shorter ends within the call.
	ApprovalWait time.Duration
	LogLevel     slog.Level
	// DPoP is whether DPoP-bound tokens are offered (RFC 9449); off by default.
	DPoP dpop.Mode
	// CTWatch is whether the public name is watched in Certificate Transparency (issue
	// #66); on by default, it runs only for a public https name.
	CTWatch bool
	// CTKey is an API key of Cert Spotter (SSLMate); empty means queries without one.
	CTKey platform.Secret
}

// String omits nothing but the token, which Secret redacts.
func (c Config) String() string {
	proxy := ""
	if c.Proxy.IsValid() {
		proxy = c.Proxy.String()
	}
	return fmt.Sprintf("mode=%s data=%s ha=%s token=%s tls=%t mcp=%s proxy=%s ingress=%s public=%s approval=%s wait=%s log=%s dpop=%s ct=%t ct_key=%t",
		c.Mode, c.DataDir, c.HAURL, c.HAToken, c.TLSCert != "", c.MCPAddr, proxy, c.IngressAddr, c.PublicURL, c.ApprovalTimeout,
		c.ApprovalWait, c.LogLevel, c.DPoP, c.CTWatch, c.CTKey != "")
}

// DataDir returns the data directory without reading the rest of the configuration, so
// that the administration commands need no Home Assistant credentials.
func DataDir(getenv func(string) string) (string, error) {
	if getenv("SUPERVISOR_TOKEN") != "" {
		return appDataDir, nil
	}
	dir := getenv("HM_DATA_DIR")
	if dir == "" {
		return appDataDir, nil
	}
	if !filepath.IsAbs(dir) {
		return "", fmt.Errorf("%w: HM_DATA_DIR must be absolute", ErrInvalid)
	}
	return dir, nil
}

// Env is what Load reads and changes: os.Getenv, os.ReadFile, os.Stat and os.Unsetenv in
// production.
type Env struct {
	Getenv   func(string) string
	ReadFile func(string) ([]byte, error)
	Stat     func(string) (fs.FileInfo, error)
	// Unsetenv takes HM_HA_TOKEN out of the environment once it is read.
	Unsetenv func(string) error
}

// Load reads the configuration.
func Load(e Env) (Config, error) {
	if token := e.Getenv("SUPERVISOR_TOKEN"); token != "" {
		if e.Getenv("HM_PROXY") != "" {
			return Config{}, fmt.Errorf("%w: HM_PROXY is not available in app mode", ErrInvalid)
		}
		return loadApp(platform.Secret(token), e.ReadFile)
	}
	return loadContainer(e)
}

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

func loadApp(token platform.Secret, readFile func(string) ([]byte, error)) (Config, error) {
	data, err := readFile(appOptions)
	if err != nil {
		return Config{}, fmt.Errorf("%w: read %s: %w", ErrInvalid, appOptions, err)
	}
	var opts appOptionsFile
	dec := json.NewDecoder(bytes.NewReader(data))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&opts); err != nil {
		return Config{}, fmt.Errorf("%w: %s: %w", ErrInvalid, appOptions, err)
	}
	cfg := Config{Mode: ModeApp, DataDir: appDataDir, HAURL: supervisorWS, HAToken: token, HAPlaintext: appPlaintext}
	if cfg.TLSCert, cfg.TLSKey, err = sslPaths(opts.TLSCertFile, opts.TLSKeyFile); err != nil {
		return Config{}, err
	}
	if cfg.ApprovalTimeout, err = approvalTimeout(opts.ApprovalTimeoutSeconds); err != nil {
		return Config{}, err
	}
	cfg.ApprovalWait = DefaultApprovalWait
	if opts.ApprovalWaitSeconds != 0 {
		if cfg.ApprovalWait, err = approvalWait(opts.ApprovalWaitSeconds); err != nil {
			return Config{}, err
		}
	}
	if cfg.LogLevel, err = logLevel(opts.LogLevel); err != nil {
		return Config{}, err
	}
	if cfg.DPoP, err = dpopMode("dpop", opts.DPoP); err != nil {
		return Config{}, err
	}
	if cfg.CTWatch, err = ctWatch("ct_watch", opts.CTWatch); err != nil {
		return Config{}, err
	}
	if cfg.CTKey, err = ctKey("ct_sslmate_key", opts.CTSSLMateKey); err != nil {
		return Config{}, err
	}
	cfg.IngressAddr = ":" + ingressPort
	cfg.IngressProxy = SupervisorAddr
	cfg.MCPAddr = net.JoinHostPort("127.0.0.1", mcpPort)
	if cfg.TLSCert != "" {
		cfg.MCPAddr = ":" + mcpPort
	}
	if cfg.PublicURL, err = publicURL(opts.PublicURL); err != nil {
		return Config{}, err
	}
	if cfg.HABrowserURL, err = browserURL(opts.HABrowserURL); err != nil {
		return Config{}, err
	}
	if cfg.PublicURL != "" && cfg.HABrowserURL == "" {
		return Config{}, fmt.Errorf("%w: public_url needs ha_browser_url for the sign-in of humans", ErrInvalid)
	}
	cfg.HAHTTPURL, cfg.HAUserURL = appHAHTTP, appHAUser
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
			"or leave both empty to serve the MCP endpoint on localhost only", ErrInvalid, empty, set, appSSLDir)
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
			ErrInvalid, option, name, appSSLDir, example)
	}
	if strings.ContainsAny(name, `/\`) || strings.HasPrefix(name, ".") || path.Clean(name) != name {
		return fmt.Errorf("%w: %s %q must be a plain file name in %s without a path, e.g. %s", ErrInvalid, option, name, appSSLDir, example)
	}
	return nil
}

// Reason is the message of a configuration error without the ErrInvalid prefix, for a log
// line that already says the configuration is invalid. Other errors keep their message.
func Reason(err error) string {
	msg := err.Error()
	if !errors.Is(err, ErrInvalid) {
		return msg
	}
	return strings.TrimPrefix(msg, ErrInvalid.Error()+": ")
}

func loadContainer(e Env) (Config, error) {
	getenv, readFile := e.Getenv, e.ReadFile
	cfg := Config{Mode: ModeContainer, HAURL: getenv("HM_HA_URL"), DataDir: getenv("HM_DATA_DIR")}
	if !strings.HasPrefix(cfg.HAURL, "ws://") && !strings.HasPrefix(cfg.HAURL, "wss://") {
		return Config{}, fmt.Errorf("%w: HM_HA_URL must be a ws:// or wss:// URL", ErrInvalid)
	}
	token, err := containerToken(e)
	if err != nil {
		return Config{}, err
	}
	cfg.HAToken = token
	if cfg.DataDir == "" {
		cfg.DataDir = appDataDir
	}
	if !filepath.IsAbs(cfg.DataDir) {
		return Config{}, fmt.Errorf("%w: HM_DATA_DIR must be absolute", ErrInvalid)
	}
	if cfg.HARootCAs, err = caPool(getenv("HM_HA_CA_FILE"), readFile); err != nil {
		return Config{}, err
	}
	cfg.TLSCert, cfg.TLSKey = getenv("HM_TLS_CERT"), getenv("HM_TLS_KEY")
	if (cfg.TLSCert == "") != (cfg.TLSKey == "") ||
		cfg.TLSCert != "" && (!filepath.IsAbs(cfg.TLSCert) || !filepath.IsAbs(cfg.TLSKey)) {
		return Config{}, fmt.Errorf("%w: HM_TLS_CERT and HM_TLS_KEY must both be absolute paths or both be unset", ErrInvalid)
	}
	if s := getenv("HM_PROXY"); s != "" {
		if cfg.Proxy, err = oneAddr("HM_PROXY", s); err != nil {
			return Config{}, err
		}
	}
	if cfg.MCPAddr, err = mcpAddr(getenv("HM_MCP_ADDR"), cfg.TLSCert != "" || cfg.Proxy.IsValid()); err != nil {
		return Config{}, err
	}
	if cfg.PDPAddr = getenv("HM_PDP_ADDR"); cfg.PDPAddr != "" {
		if _, err := mcpAddr(cfg.PDPAddr, false); err != nil {
			return Config{}, fmt.Errorf("%w: HM_PDP_ADDR must be a loopback address", ErrInvalid)
		}
	}
	if cfg.IngressAddr, err = ingressAddr(getenv("HM_INGRESS_ADDR")); err != nil {
		return Config{}, err
	}
	if cfg.IngressProxy, err = ingressProxy(getenv("HM_INGRESS_PROXY"), cfg.IngressAddr != ""); err != nil {
		return Config{}, err
	}
	cfg.ApprovalTimeout = DefaultApprovalTimeout
	if s := getenv("HM_APPROVAL_TIMEOUT"); s != "" {
		seconds, err := strconv.Atoi(s)
		if err != nil {
			return Config{}, fmt.Errorf("%w: HM_APPROVAL_TIMEOUT must be a number of seconds", ErrInvalid)
		}
		if cfg.ApprovalTimeout, err = approvalTimeout(seconds); err != nil {
			return Config{}, err
		}
	}
	cfg.ApprovalWait = DefaultApprovalWait
	if s := getenv("HM_APPROVAL_WAIT"); s != "" {
		seconds, err := strconv.Atoi(s)
		if err != nil {
			return Config{}, fmt.Errorf("%w: HM_APPROVAL_WAIT must be a number of seconds", ErrInvalid)
		}
		if cfg.ApprovalWait, err = approvalWait(seconds); err != nil {
			return Config{}, err
		}
	}
	if cfg.DPoP, err = dpopMode("HM_DPOP", getenv("HM_DPOP")); err != nil {
		return Config{}, err
	}
	if cfg.CTWatch, err = ctWatch("HM_CT_WATCH", getenv("HM_CT_WATCH")); err != nil {
		return Config{}, err
	}
	if cfg.CTKey, err = containerCTKey(e); err != nil {
		return Config{}, err
	}
	if cfg.LogLevel, err = logLevel(getenv("HM_LOG_LEVEL")); err != nil {
		return Config{}, err
	}
	if cfg.PublicURL, err = publicURL(getenv("HM_PUBLIC_URL")); err != nil {
		return Config{}, err
	}
	if cfg.Proxy.IsValid() && !strings.HasPrefix(cfg.PublicURL, "https://") {
		return Config{}, fmt.Errorf("%w: HM_PROXY needs an https HM_PUBLIC_URL, the address the proxy serves", ErrInvalid)
	}
	cfg.HAHTTPURL, cfg.HAUserURL = httpOrigin(cfg.HAURL), cfg.HAURL
	cfg.HABrowserURL = cfg.HAHTTPURL
	if s := getenv("HM_HA_BROWSER_URL"); s != "" {
		if cfg.HABrowserURL, err = browserURL(s); err != nil {
			return Config{}, err
		}
	}
	return cfg, nil
}

// containerToken reads the access token from HM_HA_TOKEN_FILE (preferred) or HM_HA_TOKEN,
// which it then takes out of the environment.
func containerToken(e Env) (platform.Secret, error) {
	token, file := e.Getenv("HM_HA_TOKEN"), e.Getenv("HM_HA_TOKEN_FILE")
	switch {
	case token != "" && file != "":
		return "", fmt.Errorf("%w: set HM_HA_TOKEN or HM_HA_TOKEN_FILE, not both", ErrInvalid)
	case file != "":
		var err error
		if token, err = secretFile(e, "HM_HA_TOKEN_FILE", file); err != nil {
			return "", err
		}
	case token != "":
		if err := e.Unsetenv("HM_HA_TOKEN"); err != nil {
			return "", fmt.Errorf("%w: cannot remove HM_HA_TOKEN from the environment: %w", ErrInvalid, err)
		}
	}
	if token == "" || len(token) > maxTokenBytes {
		return "", fmt.Errorf("%w: HM_HA_TOKEN or HM_HA_TOKEN_FILE is required", ErrInvalid)
	}
	return platform.Secret(token), nil
}

// secretFile reads a secret from a regular file that neither group nor others can read;
// option names the variable that pointed to it.
func secretFile(e Env, option, file string) (string, error) {
	info, err := e.Stat(file)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrInvalid, option, err)
	}
	if !info.Mode().IsRegular() {
		return "", fmt.Errorf("%w: %s is not a regular file", ErrInvalid, option)
	}
	if info.Mode().Perm()&0o044 != 0 {
		return "", fmt.Errorf("%w: %s is readable by group or others; make it readable by its owner only (chmod 600)", ErrInvalid, option)
	}
	data, err := e.ReadFile(file)
	if err != nil {
		return "", fmt.Errorf("%w: %s: %w", ErrInvalid, option, err)
	}
	return strings.TrimSpace(string(data)), nil
}

// containerCTKey reads the Cert Spotter key from HM_CT_SSLMATE_KEY_FILE (preferred) or
// HM_CT_SSLMATE_KEY, which it then takes out of the environment; neither means none.
func containerCTKey(e Env) (platform.Secret, error) {
	key, file := e.Getenv("HM_CT_SSLMATE_KEY"), e.Getenv("HM_CT_SSLMATE_KEY_FILE")
	switch {
	case key != "" && file != "":
		return "", fmt.Errorf("%w: set HM_CT_SSLMATE_KEY or HM_CT_SSLMATE_KEY_FILE, not both", ErrInvalid)
	case file != "":
		var err error
		if key, err = secretFile(e, "HM_CT_SSLMATE_KEY_FILE", file); err != nil {
			return "", err
		}
		if key == "" {
			return "", fmt.Errorf("%w: HM_CT_SSLMATE_KEY_FILE is empty", ErrInvalid)
		}
	case key != "":
		if err := e.Unsetenv("HM_CT_SSLMATE_KEY"); err != nil {
			return "", fmt.Errorf("%w: cannot remove HM_CT_SSLMATE_KEY from the environment: %w", ErrInvalid, err)
		}
	}
	return ctKey("HM_CT_SSLMATE_KEY", key)
}

// ctKeyPattern admits what an API key of Cert Spotter can be: printable characters a
// header can carry, without spaces.
var ctKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{1,256}$`)

func ctKey(option, s string) (platform.Secret, error) {
	if s != "" && !ctKeyPattern.MatchString(s) {
		return "", fmt.Errorf("%w: %s is not a valid API key", ErrInvalid, option)
	}
	return platform.Secret(s), nil
}

// ctWatch reads on or off; empty means on.
func ctWatch(option, s string) (bool, error) {
	switch s {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, fmt.Errorf("%w: %s must be on or off", ErrInvalid, option)
}

// caPool reads PEM certificates to trust for Home Assistant; "" means system roots.
func caPool(file string, readFile func(string) ([]byte, error)) (*x509.CertPool, error) {
	if file == "" {
		return nil, nil
	}
	if !filepath.IsAbs(file) {
		return nil, fmt.Errorf("%w: HM_HA_CA_FILE must be absolute", ErrInvalid)
	}
	data, err := readFile(file)
	if err != nil {
		return nil, fmt.Errorf("%w: HM_HA_CA_FILE: %w", ErrInvalid, err)
	}
	pool := x509.NewCertPool()
	if !pool.AppendCertsFromPEM(data) {
		return nil, fmt.Errorf("%w: HM_HA_CA_FILE contains no PEM certificate", ErrInvalid)
	}
	return pool, nil
}

// mcpAddr refuses a plaintext listener outside loopback (decision 1) unless secured: TLS
// of its own, or a proxy that ends TLS and is the only one served.
func mcpAddr(addr string, secured bool) (string, error) {
	if addr == "" {
		if secured {
			return ":" + mcpPort, nil
		}
		return net.JoinHostPort("127.0.0.1", mcpPort), nil
	}
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%w: HM_MCP_ADDR: %w", ErrInvalid, err)
	}
	if !secured {
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", fmt.Errorf("%w: without TLS or HM_PROXY the MCP endpoint may only listen on loopback", ErrInvalid)
		}
	}
	return addr, nil
}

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

// ingressProxy reads HM_INGRESS_PROXY: required with HM_INGRESS_ADDR, one IP address (no
// range, zone, unspecified or multicast address), meaningless without it.
func ingressProxy(value string, listening bool) (netip.Addr, error) {
	switch {
	case value == "" && listening:
		return netip.Addr{}, fmt.Errorf("%w: HM_INGRESS_ADDR needs HM_INGRESS_PROXY, the address of the proxy in front of it", ErrInvalid)
	case value == "":
		return netip.Addr{}, nil
	case !listening:
		return netip.Addr{}, fmt.Errorf("%w: HM_INGRESS_PROXY without HM_INGRESS_ADDR", ErrInvalid)
	}
	return oneAddr("HM_INGRESS_PROXY", value)
}

// oneAddr reads the one IP address of a proxy: no range, list, host name, zone,
// unspecified or multicast address.
func oneAddr(name, value string) (netip.Addr, error) {
	ip, err := netip.ParseAddr(value)
	if err == nil {
		ip = ip.Unmap() // IsUnspecified does not look into ::ffff:0.0.0.0
	}
	if err != nil || ip.Zone() != "" || ip.IsUnspecified() || ip.IsMulticast() {
		return netip.Addr{}, fmt.Errorf("%w: %s must be one IP address", ErrInvalid, name)
	}
	return ip, nil
}

// ingressAddr accepts host:port with a numeric port, or nothing (no UI listener).
func ingressAddr(addr string) (string, error) {
	if addr == "" {
		return "", nil
	}
	_, port, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("%w: HM_INGRESS_ADDR: %w", ErrInvalid, err)
	}
	if n, err := strconv.Atoi(port); err != nil || n < 1 || n > 65535 {
		return "", fmt.Errorf("%w: HM_INGRESS_ADDR needs a port between 1 and 65535", ErrInvalid)
	}
	return addr, nil
}

func approvalTimeout(seconds int) (time.Duration, error) {
	d := time.Duration(seconds) * time.Second
	if d < minApproval || d > maxApproval {
		return 0, fmt.Errorf("%w: approval timeout must be between %s and %s", ErrInvalid, minApproval, maxApproval)
	}
	return d, nil
}

func approvalWait(seconds int) (time.Duration, error) {
	d := time.Duration(seconds) * time.Second
	if d < minApprovalWait || d > maxApprovalWait {
		return 0, fmt.Errorf("%w: approval wait must be between %s and %s", ErrInvalid, minApprovalWait, maxApprovalWait)
	}
	return d, nil
}

func dpopMode(option, s string) (dpop.Mode, error) {
	m, err := dpop.ParseMode(s)
	if err != nil {
		return "", fmt.Errorf("%w: %s must be off, optional or required", ErrInvalid, option)
	}
	return m, nil
}

func logLevel(s string) (slog.Level, error) {
	switch s {
	case "debug":
		return slog.LevelDebug, nil
	case "", "info":
		return slog.LevelInfo, nil
	case "warning":
		return slog.LevelWarn, nil
	case "error":
		return slog.LevelError, nil
	}
	return 0, fmt.Errorf("%w: log level must be debug, info, warning or error", ErrInvalid)
}
