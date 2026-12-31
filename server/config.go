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
// reads and checks it; the part of the platform then adds Mode, InPlatform, UIAddr and
// UIProxy.
type Config struct {
	// Mode names the way the gateway runs, for the UI and the log. Nothing depends on it.
	Mode string
	// InPlatform says that the platform runs the gateway as one of its apps: the UI opens in
	// the platform's own interface and is never served on the MCP listener, a certificate
	// that is not there leaves the MCP endpoint on localhost instead of stopping the start,
	// and the platform decides about the user of the process.
	InPlatform bool
	// DataDir is the directory of the database.
	DataDir string
	// AuditKeyFile is the file of the key for the checkpoints of the audit log; empty means
	// a file in DataDir.
	AuditKeyFile string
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
	// only shorten it.
	ApprovalTimeout time.Duration
	// ApprovalWait is how long a tool call waits for an approval before the agent gets
	// the pending result; a request whose timeout is shorter ends within the call.
	ApprovalWait time.Duration
	LogLevel     slog.Level
	// DPoP is whether DPoP-bound tokens are offered (RFC 9449): off (also when empty),
	// optional or required.
	DPoP string
	// CTWatch is whether the public name is watched in Certificate Transparency (issue
	// #66); on by default, it runs only for a public https name.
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

func (e SettingError) Error() string { return e.Err.Error() }
func (e SettingError) Unwrap() error { return e.Err }

// ConfigError are all settings that cannot be used, in the order they are checked. Whoever
// reads settings of its own beside these decides which error comes first.
type ConfigError []SettingError

// Error is the text of the first.
func (e ConfigError) Error() string { return e[0].Error() }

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

// LoadConfig reads the gateway's own HM_* variables from e. names are the names the errors
// use instead of the variables', for a platform that takes the settings from somewhere else
// and hands them over as variables. The error is a ConfigError.
func LoadConfig(e Env, names map[string]string) (Config, error) {
	r := &reader{env: e, names: names}
	cfg := Config{AuditKeyFile: r.get(envAuditKeyFile)}
	cfg.DataDir = read(r, "HM_DATA_DIR", dataDir)
	cfg.TLSCert, cfg.TLSKey = r.get("HM_TLS_CERT"), r.get("HM_TLS_KEY")
	r.refuse("HM_TLS_CERT", tlsPaths(cfg.TLSCert, cfg.TLSKey))
	cfg.Proxy = read(r, "HM_PROXY", func(s string) (netip.Addr, error) {
		if s == "" {
			return netip.Addr{}, nil
		}
		return ParseProxy("HM_PROXY", s)
	})
	cfg.MCPAddr = read(r, "HM_MCP_ADDR", func(s string) (string, error) { return mcpAddr(s, cfg.TLSCert != "" || cfg.Proxy.IsValid()) })
	cfg.PDPAddr = read(r, "HM_PDP_ADDR", pdpAddr)
	cfg.ApprovalTimeout = read(r, "HM_APPROVAL_TIMEOUT", func(s string) (time.Duration, error) {
		return seconds("HM_APPROVAL_TIMEOUT", "approval timeout", s, approval.DefaultTimeout, minApproval, maxApproval)
	})
	cfg.ApprovalWait = read(r, "HM_APPROVAL_WAIT", func(s string) (time.Duration, error) {
		return seconds("HM_APPROVAL_WAIT", "approval wait", s, defaultApprovalWait, minApprovalWait, maxApprovalWait)
	})
	cfg.DPoP = read(r, "HM_DPOP", func(s string) (string, error) { return dpopMode(r.name("HM_DPOP"), s) })
	cfg.CTWatch = read(r, "HM_CT_WATCH", func(s string) (bool, error) { return ctWatch(r.name("HM_CT_WATCH"), s) })
	key, err := ctKey(e, r.name("HM_CT_SSLMATE_KEY"))
	cfg.CTKey = key
	r.refuse("HM_CT_SSLMATE_KEY", err)
	cfg.LogLevel = read(r, "HM_LOG_LEVEL", logLevel)
	cfg.PublicURL = read(r, "HM_PUBLIC_URL", publicURL)
	if cfg.Proxy.IsValid() && !strings.HasPrefix(cfg.PublicURL, "https://") {
		r.refuse("HM_PUBLIC_URL", invalid("HM_PROXY needs an https HM_PUBLIC_URL, the address the proxy serves"))
	}
	if len(r.errors) > 0 {
		return Config{}, r.errors
	}
	return cfg, nil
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

func pdpAddr(addr string) (string, error) {
	if addr == "" {
		return "", nil
	}
	if _, err := mcpAddr(addr, false); err != nil {
		return "", invalid("HM_PDP_ADDR must be a loopback address")
	}
	return addr, nil
}

// seconds reads a duration in seconds between least and most; empty means unset. what is
// its name in words.
func seconds(setting, what, s string, unset, least, most time.Duration) (time.Duration, error) {
	if s == "" {
		return unset, nil
	}
	n, err := strconv.Atoi(s)
	if err != nil {
		return 0, invalid("%s must be a number of seconds", setting)
	}
	d := time.Duration(n) * time.Second
	if d < least || d > most {
		return 0, invalid("%s must be between %s and %s", what, least, most)
	}
	return d, nil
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

// ctKey reads the Cert Spotter key from HM_CT_SSLMATE_KEY_FILE (preferred) or
// HM_CT_SSLMATE_KEY, which it then takes out of the environment; neither means none.
func ctKey(e Env, option string) (platform.Secret, error) {
	key, err := ReadSecret(e, "HM_CT_SSLMATE_KEY")
	switch {
	case err != nil:
		return "", err
	case key == "" && e.Getenv("HM_CT_SSLMATE_KEY_FILE") != "":
		return "", invalid("HM_CT_SSLMATE_KEY_FILE is empty")
	case key != "" && !ctKeyPattern.MatchString(string(key)):
		return "", invalid("%s is not a valid API key", option)
	}
	return key, nil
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
