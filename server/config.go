// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	defaultDataDir = "/data"
	mcpPort        = "8765"
	minApproval    = 30 * time.Second
	maxApproval    = 600 * time.Second
	// The wait for an approval within one tool call stays below the clients' cut-off of
	// about 60 seconds.
	minApprovalWait = 5 * time.Second
	maxApprovalWait = 55 * time.Second
	// defaultApprovalWait is how long a tool call waits for an approval before the agent
	// gets the pending result (issue #27), unless configured.
	defaultApprovalWait = 45 * time.Second
)

// Config is the gateway's own configuration, without anything of the platform's. LoadConfig
// reads it; the part of the platform then adds Mode, InPlatform, UIAddr and UIProxy.
//
// Run holds every Config to the rules of LoadConfig, also one that did not come from there,
// and names the variables in its errors. An empty field gets the default of LoadConfig,
// except CTWatch. Nothing checks Mode, InPlatform, AuditKeyFile, UIAddr and UIProxy.
type Config struct {
	// Mode names how the gateway runs, for the log and the UI. The UI has texts for
	// "container" and shows those of the Home Assistant app for anything else. No behaviour
	// of the gateway depends on it.
	Mode string
	// InPlatform says that the platform runs the gateway as one of its apps: the UI opens in
	// the platform's own interface and is never served on the MCP listener, a certificate
	// that is not there leaves the MCP endpoint on localhost instead of stopping the start,
	// and the platform decides about the user of the process.
	InPlatform bool
	// DataDir is the directory of the database, an absolute path; empty means /data. The
	// commands work on the same database only if CommandLine.DataDir, or without it
	// HM_DATA_DIR, names the same directory.
	DataDir string
	// AuditKeyFile is the file of the key for the checkpoints of the audit log; empty means
	// a file in DataDir. The commands read the key at HM_AUDIT_KEY_FILE: it must name the
	// same file.
	AuditKeyFile string
	// TLSCert and TLSKey are absolute paths, both set or both empty.
	TLSCert, TLSKey string
	// MCPAddr is the listen address of the MCP endpoint; without TLS and without Proxy it
	// is a loopback address (decision 1). Empty means port 8765, on loopback or, with TLS or
	// Proxy, on every address.
	MCPAddr string
	// Proxy is the one address of the reverse proxy in front of the MCP listener
	// (HM_PROXY, decision 1, addition of 2026-10-08): the proxy ends TLS, only it is served,
	// and only its X-Forwarded-For is read. It needs an https PublicURL. Invalid means no
	// proxy.
	Proxy netip.Addr
	// PDPAddr, if set, serves the AuthZEN endpoint for other gateways; a loopback IP
	// address with a port.
	PDPAddr string
	// UIAddr is the listen address of the UI behind the platform's own interface; empty
	// means no such listener.
	UIAddr string
	// UIProxy is the one address requests to the UI's listener may come from (decision U2):
	// exactly one IP, never a range. Whoever sets it has checked it. The zero address serves
	// nobody: the UI stays locked.
	UIProxy netip.Addr
	// PublicURL is the origin agents and browsers reach Home-Mandate at, e.g.
	// https://hm.example.org:8765: OAuth issuer, base of the MCP resource and of the
	// sign-in pages. Empty means OAuth is off. Plaintext only for loopback (decision 1).
	PublicURL string
	// ApprovalTimeout is the upper limit for waiting for an approval; a mandate may
	// only shorten it. 30 s to 10 min; 0 means 2 min.
	ApprovalTimeout time.Duration
	// ApprovalWait is how long a tool call waits for an approval before the agent gets
	// the pending result; a request whose timeout is shorter ends within the call. 5 s to
	// 55 s; 0 means 45 s.
	ApprovalWait time.Duration
	// LogLevel is the least level that is logged; the zero value is info.
	LogLevel slog.Level
	// DPoP is whether DPoP-bound tokens are offered (RFC 9449): off (also when empty),
	// optional or required.
	DPoP string
	// CTWatch is whether the public name is watched in Certificate Transparency (issue
	// #66); it runs only for a public https name. LoadConfig turns it on unless HM_CT_WATCH
	// is off, but the zero value here is off.
	CTWatch bool
	// CTKey is an API key of Cert Spotter (SSLMate); empty means queries without one.
	CTKey platform.Secret
}

// ErrInvalidConfig means the configuration cannot be used.
var ErrInvalidConfig = errors.New("config: invalid configuration")

// SettingError is a setting that cannot be used. Its error wraps ErrInvalidConfig.
type SettingError struct {
	Setting string // the variable, e.g. HM_DATA_DIR
	Err     error
}

func (e SettingError) Error() string {
	if e.Err == nil {
		return ErrInvalidConfig.Error() + ": " + e.Setting
	}
	return e.Err.Error()
}
func (e SettingError) Unwrap() error { return e.Err }

// ConfigError are all settings that cannot be used, in the order they are checked. Whoever
// reads settings of its own beside these decides which error comes first.
type ConfigError []SettingError

// Error is the text of the first.
func (e ConfigError) Error() string {
	if len(e) == 0 {
		return ErrInvalidConfig.Error()
	}
	return e[0].Error()
}

// Unwrap returns the errors of all settings.
func (e ConfigError) Unwrap() []error {
	out := make([]error, len(e))
	for i, s := range e {
		out[i] = s
	}
	return out
}

// reader reads the core's settings and collects what is wrong with them.
type reader struct {
	env    Env
	names  map[string]string
	errors ConfigError
}

func (r *reader) get(setting string) string { return r.env.Getenv(setting) }

// name is what setting is called where the household set it.
func (r *reader) name(setting string) string {
	if n, ok := r.names[setting]; ok {
		return n
	}
	return setting
}

func (r *reader) refuse(setting string, err error) {
	if err != nil {
		r.errors = append(r.errors, SettingError{setting, err})
	}
}

// read takes the value of setting from parse, or notes its error.
func read[T any](r *reader, setting string, parse func(value string) (T, error)) T {
	v, err := parse(r.get(setting))
	r.refuse(setting, err)
	return v
}

// LoadConfig reads the gateway's own HM_* variables from e. names are for a platform that
// takes the settings from somewhere else and hands them over as variables: what the errors
// call HM_DPOP, HM_CT_WATCH and HM_CT_SSLMATE_KEY instead. The errors of the other settings
// always name the variable or describe it. The error is a ConfigError.
func LoadConfig(e Env, names map[string]string) (Config, error) {
	r := &reader{env: e, names: names}
	cfg := Config{DataDir: r.get("HM_DATA_DIR"), AuditKeyFile: r.get(envAuditKeyFile), TLSCert: r.get("HM_TLS_CERT"), TLSKey: r.get("HM_TLS_KEY"),
		MCPAddr: r.get("HM_MCP_ADDR"), PDPAddr: r.get("HM_PDP_ADDR"), DPoP: r.get("HM_DPOP"), PublicURL: r.get("HM_PUBLIC_URL")}
	cfg.Proxy = read(r, "HM_PROXY", func(s string) (netip.Addr, error) {
		if s == "" {
			return netip.Addr{}, nil
		}
		return ParseProxy("HM_PROXY", s)
	})
	cfg.ApprovalTimeout = read(r, "HM_APPROVAL_TIMEOUT", func(s string) (time.Duration, error) { return seconds("HM_APPROVAL_TIMEOUT", s, approvalTimeout) })
	cfg.ApprovalWait = read(r, "HM_APPROVAL_WAIT", func(s string) (time.Duration, error) { return seconds("HM_APPROVAL_WAIT", s, approvalWait) })
	cfg.CTWatch = read(r, "HM_CT_WATCH", func(s string) (bool, error) { return ctWatch(r.name("HM_CT_WATCH"), s) })
	key, err := ctKey(e)
	cfg.CTKey = key
	r.refuse("HM_CT_SSLMATE_KEY", err)
	cfg.LogLevel = read(r, "HM_LOG_LEVEL", logLevel)
	return r.checked(cfg)
}

// checked returns c as the gateway uses it (Config), or a ConfigError.
func (c Config) checked() (Config, error) { return (&reader{}).checked(c) }

// checked holds c to the rules every configuration has to keep, wherever it comes from, and
// sets the defaults. The error has what r noted before too.
func (r *reader) checked(c Config) (Config, error) {
	c.DataDir = hold(r, "HM_DATA_DIR", c.DataDir, dataDir)
	r.refuse("HM_TLS_CERT", tlsPaths(c.TLSCert, c.TLSKey))
	if c.Proxy.IsValid() {
		c.Proxy = hold(r, "HM_PROXY", c.Proxy, func(a netip.Addr) (netip.Addr, error) { return ParseProxy("HM_PROXY", a.String()) })
	}
	c.MCPAddr = hold(r, "HM_MCP_ADDR", c.MCPAddr, func(s string) (string, error) { return mcpAddr(s, c.TLSCert != "" || c.Proxy.IsValid()) })
	c.PDPAddr = hold(r, "HM_PDP_ADDR", c.PDPAddr, pdpAddr)
	c.ApprovalTimeout = hold(r, "HM_APPROVAL_TIMEOUT", c.ApprovalTimeout, approvalTimeout.orUnset)
	c.ApprovalWait = hold(r, "HM_APPROVAL_WAIT", c.ApprovalWait, approvalWait.orUnset)
	c.DPoP = hold(r, "HM_DPOP", c.DPoP, func(s string) (string, error) { return dpopMode(r.name("HM_DPOP"), s) })
	r.refuse("HM_CT_SSLMATE_KEY", checkCTKey(r.name("HM_CT_SSLMATE_KEY"), c.CTKey))
	c.PublicURL = hold(r, "HM_PUBLIC_URL", c.PublicURL, publicURL)
	if c.Proxy.IsValid() && !strings.HasPrefix(c.PublicURL, "https://") {
		r.refuse("HM_PUBLIC_URL", invalid("HM_PROXY needs an https HM_PUBLIC_URL, the address the proxy serves"))
	}
	if len(r.errors) == 0 {
		return c, nil
	}
	return Config{}, ConfigError(slices.SortedStableFunc(slices.Values(r.errors), func(a, b SettingError) int {
		return slices.Index(settingOrder, a.Setting) - slices.Index(settingOrder, b.Setting)
	}))
}

// settingOrder is the order of the settings in a ConfigError.
var settingOrder = []string{"HM_DATA_DIR", "HM_TLS_CERT", "HM_PROXY", "HM_MCP_ADDR", "HM_PDP_ADDR", "HM_APPROVAL_TIMEOUT", "HM_APPROVAL_WAIT",
	"HM_DPOP", "HM_CT_WATCH", "HM_CT_SSLMATE_KEY", "HM_LOG_LEVEL", "HM_PUBLIC_URL"}

// hold returns what rule makes of the value of setting, or notes its error.
func hold[T any](r *reader, setting string, value T, rule func(T) (T, error)) T {
	v, err := rule(value)
	r.refuse(setting, err)
	return v
}

// invalid is an error of the configuration.
func invalid(format string, args ...any) error {
	return fmt.Errorf("%w: "+format, append([]any{ErrInvalidConfig}, args...)...)
}

// dataDir reads HM_DATA_DIR.
func dataDir(s string) (string, error) {
	if s == "" {
		return defaultDataDir, nil
	}
	if !filepath.IsAbs(s) {
		return "", invalid("HM_DATA_DIR must be absolute")
	}
	return s, nil
}

func tlsPaths(cert, key string) error {
	if (cert == "") != (key == "") || cert != "" && (!filepath.IsAbs(cert) || !filepath.IsAbs(key)) {
		return invalid("HM_TLS_CERT and HM_TLS_KEY must both be absolute paths or both be unset")
	}
	return nil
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
		return "", invalid("HM_MCP_ADDR: %w", err)
	}
	if !secured {
		ip := net.ParseIP(host)
		if host != "localhost" && (ip == nil || !ip.IsLoopback()) {
			return "", invalid("without TLS or HM_PROXY the MCP endpoint may only listen on loopback")
		}
	}
	return addr, nil
}

// pdpAddr reads HM_PDP_ADDR: loopback only, and an IP address, as the endpoint listens on no
// name (pdp.PDP.ListenAndServe).
func pdpAddr(addr string) (string, error) {
	if addr == "" {
		return "", nil
	}
	if host, _, err := net.SplitHostPort(addr); err == nil && host == "localhost" {
		return "", invalid("HM_PDP_ADDR must name a loopback IP address such as 127.0.0.1, not localhost")
	}
	if _, err := mcpAddr(addr, false); err != nil {
		return "", invalid("HM_PDP_ADDR must be a loopback address")
	}
	return addr, nil
}

// span is what a duration may be; what is its name in words.
type span struct {
	what               string
	unset, least, most time.Duration
}

var (
	approvalTimeout = span{"approval timeout", approval.DefaultTimeout, minApproval, maxApproval}
	approvalWait    = span{"approval wait", defaultApprovalWait, minApprovalWait, maxApprovalWait}
)

func (s span) check(d time.Duration) (time.Duration, error) {
	if d < s.least || d > s.most {
		return 0, invalid("%s must be between %s and %s", s.what, s.least, s.most)
	}
	return d, nil
}

// orUnset is check, but 0 is the default.
func (s span) orUnset(d time.Duration) (time.Duration, error) {
	if d == 0 {
		return s.unset, nil
	}
	return s.check(d)
}

// seconds reads a duration in seconds within in; empty is the default.
func seconds(setting, s string, in span) (time.Duration, error) {
	if s == "" {
		return in.unset, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, invalid("%s must be a number of seconds", setting)
	}
	return in.check(time.Duration(n) * time.Second)
}

func dpopMode(option, s string) (string, error) {
	m, err := dpop.ParseMode(s)
	if err != nil {
		return "", invalid("%s must be off, optional or required", option)
	}
	return string(m), nil
}

// ctWatch reads on or off; empty means on.
func ctWatch(option, s string) (bool, error) {
	switch s {
	case "", "on":
		return true, nil
	case "off":
		return false, nil
	}
	return false, invalid("%s must be on or off", option)
}

// ctKeyPattern admits what an API key of Cert Spotter can be: printable characters a
// header can carry, without spaces.
var ctKeyPattern = regexp.MustCompile(`^[A-Za-z0-9._~+/=-]{1,256}$`)

// checkCTKey refuses what cannot be an API key; empty is none.
func checkCTKey(option string, key platform.Secret) error {
	if key != "" && !ctKeyPattern.MatchString(string(key)) {
		return invalid("%s is not a valid API key", option)
	}
	return nil
}

// ctKey reads the Cert Spotter key from HM_CT_SSLMATE_KEY_FILE (preferred) or
// HM_CT_SSLMATE_KEY, which it then takes out of the environment; neither means none.
func ctKey(e Env) (platform.Secret, error) {
	key, err := ReadSecret(e, "HM_CT_SSLMATE_KEY")
	if err == nil && key == "" && e.Getenv("HM_CT_SSLMATE_KEY_FILE") != "" {
		err = invalid("HM_CT_SSLMATE_KEY_FILE is empty")
	}
	return key, err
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
	return 0, invalid("log level must be debug, info, warning or error")
}

// publicURL validates HM_PUBLIC_URL and returns its origin. Plaintext is only allowed for
// loopback (decision 1: no plaintext on the LAN).
func publicURL(s string) (string, error) {
	if s == "" {
		return "", nil
	}
	u, err := ParseOrigin("public URL", s)
	if err != nil {
		return "", err
	}
	if u.Scheme == "http" && !isLoopbackHost(u.Hostname()) {
		return "", invalid("public URL: plaintext http only for localhost; use https")
	}
	return u.String(), nil
}

func isLoopbackHost(host string) bool {
	if host == "localhost" {
		return true
	}
	ip := net.ParseIP(host)
	return ip != nil && ip.IsLoopback()
}
