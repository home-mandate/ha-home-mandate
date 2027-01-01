// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/json"
	"encoding/pem"
	"errors"
	"io/fs"
	"log/slog"
	"math/big"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/server"
)

// env returns a getenv for a fixed map.
func env(m map[string]string) func(string) string {
	return func(k string) string { return m[k] }
}

// files returns a readFile for a fixed map; missing files are fs.ErrNotExist.
func files(m map[string]string) func(string) ([]byte, error) {
	return func(name string) ([]byte, error) {
		if s, ok := m[name]; ok {
			return []byte(s), nil
		}
		return nil, fs.ErrNotExist
	}
}

// fileInfo is a file of the given mode, for Env.Stat.
type fileInfo fs.FileMode

func (m fileInfo) Name() string       { return "file" }
func (m fileInfo) Size() int64        { return 0 }
func (m fileInfo) Mode() fs.FileMode  { return fs.FileMode(m) }
func (m fileInfo) ModTime() time.Time { return time.Time{} }
func (m fileInfo) IsDir() bool        { return fs.FileMode(m).IsDir() }
func (m fileInfo) Sys() any           { return nil }

func statAs(mode fs.FileMode) func(string) (fs.FileInfo, error) {
	return func(string) (fs.FileInfo, error) { return fileInfo(mode), nil }
}

// load is Load with every file readable by its owner only and an environment that
// stays as it is.
func load(getenv func(string) string, readFile func(string) ([]byte, error)) (Config, error) {
	return Load(server.Env{Getenv: getenv, ReadFile: readFile, Stat: statAs(0o600), Unsetenv: func(string) error { return nil }})
}

// The token file must be a regular file that neither group nor others can read or write.
func TestTokenFileMustBePrivate(t *testing.T) {
	getenv := env(map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN_FILE": "/run/secrets/ha"})
	readFile := files(map[string]string{"/run/secrets/ha": "from-file\n"})
	for mode, ok := range map[fs.FileMode]bool{
		0o600: true, 0o400: true, 0o700: true,
		0o620: false, 0o602: false, 0o622: false, 0o640: false, 0o604: false, 0o644: false, fs.ModeDir | 0o700: false, fs.ModeNamedPipe | 0o600: false,
	} {
		cfg, err := Load(server.Env{Getenv: getenv, ReadFile: readFile, Stat: statAs(mode), Unsetenv: func(string) error { return nil }})
		if ok && (err != nil || cfg.HAToken != "from-file") || !ok && !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("mode %v: %v", mode, err)
		}
	}
	missing := func(string) (fs.FileInfo, error) { return nil, fs.ErrNotExist }
	if _, err := Load(server.Env{Getenv: getenv, ReadFile: readFile, Stat: missing, Unsetenv: func(string) error { return nil }}); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("missing file: %v", err)
	}
}

// HM_HA_TOKEN is taken out of the environment once read, so that nothing started later
// inherits it; the file is preferred.
func TestTokenIsRemovedFromTheEnvironment(t *testing.T) {
	var unset []string
	unsetenv := func(k string) error { unset = append(unset, k); return nil }
	getenv := env(map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "from-env"})
	cfg, err := Load(server.Env{Getenv: getenv, ReadFile: files(nil), Stat: statAs(0o600), Unsetenv: unsetenv})
	if err != nil || cfg.HAToken != "from-env" || len(unset) != 1 || unset[0] != "HM_HA_TOKEN" {
		t.Errorf("config %v, %v; unset %v", cfg, err, unset)
	}
	failing := func(string) error { return errors.New("cannot") }
	if _, err := Load(server.Env{Getenv: getenv, ReadFile: files(nil), Stat: statAs(0o600), Unsetenv: failing}); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("unset failed: %v", err)
	}
}

const options = `{"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":120,"log_level":"info"}`

func TestLoadAppMode(t *testing.T) {
	cfg, err := load(env(map[string]string{"SUPERVISOR_TOKEN": "sup-secret"}), files(map[string]string{"/data/options.json": options}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeApp || cfg.HAURL != "ws://supervisor/core/websocket" || string(cfg.HAToken) != "sup-secret" ||
		cfg.DataDir != "/data" || cfg.TLSCert != "/ssl/fullchain.pem" || cfg.TLSKey != "/ssl/privkey.pem" ||
		cfg.MCPAddr != ":8765" || cfg.UIAddr != ":8099" || cfg.UIProxy.String() != "172.30.32.2" || cfg.ApprovalTimeout != 2*time.Minute || cfg.LogLevel != slog.LevelInfo {
		t.Errorf("config = %+v", cfg)
	}
}

func TestLoadAppModeRejectsBadOptions(t *testing.T) {
	tests := map[string]string{
		"missing options":   "",
		"cert path":         `{"tls_certfile":"../etc/shadow","tls_keyfile":"privkey.pem","approval_timeout_seconds":120,"log_level":"info"}`,
		"cert subdirectory": `{"tls_certfile":"a/fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":120,"log_level":"info"}`,
		"hidden key":        `{"tls_certfile":"fullchain.pem","tls_keyfile":".key","approval_timeout_seconds":120,"log_level":"info"}`,
		"timeout too short": `{"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":5,"log_level":"info"}`,
		"timeout too long":  `{"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":601,"log_level":"info"}`,
		"unknown level":     `{"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":120,"log_level":"trace"}`,
		"unknown field":     `{"tls_certfile":"fullchain.pem","tls_keyfile":"privkey.pem","approval_timeout_seconds":120,"log_level":"info","x":1}`,
		"malformed":         `{`,
		"only one tls file": `{"tls_certfile":"fullchain.pem","tls_keyfile":"","approval_timeout_seconds":120,"log_level":"info"}`,
	}
	for name, opts := range tests {
		t.Run(name, func(t *testing.T) {
			fsys := map[string]string{}
			if opts != "" {
				fsys["/data/options.json"] = opts
			}
			_, err := load(env(map[string]string{"SUPERVISOR_TOKEN": "sup-secret"}), files(fsys))
			if !errors.Is(err, server.ErrInvalidConfig) {
				t.Errorf("Load = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

// Each TLS option is checked on its own; the message names the option and says what to do.
func TestLoadAppModeExplainsBadTLSOptions(t *testing.T) {
	tests := []struct {
		name, cert, key, want string
	}{
		{"key empty", "fullchain.pem", "", "tls_keyfile is empty but tls_certfile is set; set both to file names in /ssl " +
			"(e.g. fullchain.pem, privkey.pem) or leave both empty to serve the MCP endpoint on localhost only"},
		{"cert empty", "", "privkey.pem", "tls_certfile is empty but tls_keyfile is set; set both to file names in /ssl " +
			"(e.g. fullchain.pem, privkey.pem) or leave both empty to serve the MCP endpoint on localhost only"},
		{"cert path", "../etc/shadow", "privkey.pem", `tls_certfile "../etc/shadow" must be a plain file name in /ssl without a path, e.g. fullchain.pem`},
		{"cert absolute", "/ssl/fullchain.pem", "privkey.pem", `tls_certfile "/ssl/fullchain.pem" must be a plain file name in /ssl without a path, e.g. fullchain.pem`},
		{"key backslash", "fullchain.pem", `a\privkey.pem`, `tls_keyfile "a\\privkey.pem" must be a plain file name in /ssl without a path, e.g. privkey.pem`},
		{"hidden key", "fullchain.pem", ".key", `tls_keyfile ".key" must be a plain file name in /ssl without a path, e.g. privkey.pem`},
		{"key dot", "fullchain.pem", ".", `tls_keyfile "." must be a plain file name in /ssl without a path, e.g. privkey.pem`},
		{"cert trailing space", "fullchain.pem ", "privkey.pem", `tls_certfile "fullchain.pem " contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. fullchain.pem`},
		{"key leading tab", "fullchain.pem", "\tprivkey.pem", `tls_keyfile "\tprivkey.pem" contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. privkey.pem`},
		{"key only spaces", "fullchain.pem", "  ", `tls_keyfile "  " contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. privkey.pem`},
		{"cert newline", "full\nchain.pem", "privkey.pem", `tls_certfile "full\nchain.pem" contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. fullchain.pem`},
		{"cert no-break space", "fullchain.pem\u00a0", "privkey.pem", `tls_certfile "fullchain.pem\u00a0" contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. fullchain.pem`},
		{"key delete character", "fullchain.pem", "privkey.pem\x7f", `tls_keyfile "privkey.pem\x7f" contains a space or control character; ` +
			`remove it and enter the plain file name in /ssl, e.g. privkey.pem`},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			opts, err := json.Marshal(map[string]any{"tls_certfile": tc.cert, "tls_keyfile": tc.key, "approval_timeout_seconds": 120, "log_level": "info"})
			if err != nil {
				t.Fatal(err)
			}
			_, err = load(env(map[string]string{"SUPERVISOR_TOKEN": "s"}), files(map[string]string{"/data/options.json": string(opts)}))
			if !errors.Is(err, server.ErrInvalidConfig) {
				t.Fatalf("Load = %v, want ErrInvalidConfig", err)
			}
			if got := Reason(err); got != tc.want {
				t.Errorf("Reason = %s\nwant      %s", got, tc.want)
			}
		})
	}
}

func TestLoadAppModeWithoutTLSListensOnLoopback(t *testing.T) {
	opts := `{"tls_certfile":"","tls_keyfile":"","approval_timeout_seconds":120,"log_level":"debug"}`
	cfg, err := load(env(map[string]string{"SUPERVISOR_TOKEN": "s"}), files(map[string]string{"/data/options.json": opts}))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.MCPAddr != "127.0.0.1:8765" || cfg.TLSCert != "" || cfg.LogLevel != slog.LevelDebug {
		t.Errorf("config = %+v", cfg)
	}
}

func TestLoadContainerMode(t *testing.T) {
	cfg, err := load(env(map[string]string{
		"HM_HA_URL":    "wss://ha.example.org/api/websocket",
		"HM_HA_TOKEN":  "long-lived",
		"HM_DATA_DIR":  "/var/lib/home-mandate",
		"HM_TLS_CERT":  "/certs/cert.pem",
		"HM_TLS_KEY":   "/certs/key.pem",
		"HM_MCP_ADDR":  "0.0.0.0:9000",
		"HM_LOG_LEVEL": "warning",
	}), files(nil))
	if err != nil {
		t.Fatal(err)
	}
	if cfg.Mode != ModeContainer || cfg.HAURL != "wss://ha.example.org/api/websocket" || string(cfg.HAToken) != "long-lived" ||
		cfg.DataDir != "/var/lib/home-mandate" || cfg.MCPAddr != "0.0.0.0:9000" || cfg.ApprovalTimeout != 120*time.Second ||
		cfg.LogLevel != slog.LevelWarn || cfg.UIAddr != "" || cfg.ApprovalWait != 45*time.Second {
		t.Errorf("config = %+v", cfg)
	}
}

// Issue #27: how long a tool call waits for an approval before the pending result,
// 5 to 55 seconds (below the clients' cut-off of about 60), 45 by default.
func TestApprovalWait(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	for value, want := range map[string]time.Duration{"5": 5 * time.Second, "55": 55 * time.Second, "30": 30 * time.Second} {
		m := map[string]string{"HM_APPROVAL_WAIT": value}
		for k, v := range base {
			m[k] = v
		}
		if cfg, err := load(env(m), files(nil)); err != nil || cfg.ApprovalWait != want {
			t.Errorf("%s: %v, %v", value, cfg.ApprovalWait, err)
		}
	}
	app := func(opts string) (Config, error) {
		return load(env(map[string]string{"SUPERVISOR_TOKEN": "s"}), files(map[string]string{"/data/options.json": opts}))
	}
	if cfg, err := app(`{"approval_timeout_seconds":120,"log_level":"info","approval_wait_seconds":20}`); err != nil || cfg.ApprovalWait != 20*time.Second {
		t.Errorf("app option: %v, %v", cfg.ApprovalWait, err)
	}
	if cfg, err := app(options); err != nil || cfg.ApprovalWait != 45*time.Second {
		t.Errorf("app default: %v, %v", cfg.ApprovalWait, err)
	}
	if _, err := app(`{"approval_timeout_seconds":120,"log_level":"info","approval_wait_seconds":60}`); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("app option too long: %v", err)
	}
}

// Issue #63, decision of 2026-11-10: DPoP is off unless switched on, as an app option or
// HM_DPOP; anything but off, optional and required stops the start.
func TestDPoPMode(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	for value, want := range map[string]string{"": "off", "off": "off", "optional": "optional", "required": "required"} {
		m := map[string]string{"HM_DPOP": value}
		for k, v := range base {
			m[k] = v
		}
		if cfg, err := load(env(m), files(nil)); err != nil || cfg.DPoP != want {
			t.Errorf("HM_DPOP=%q: %v, %v", value, cfg.DPoP, err)
		}
	}
	for _, value := range []string{"on", "Optional", " required", "true"} {
		m := map[string]string{"HM_DPOP": value}
		for k, v := range base {
			m[k] = v
		}
		if _, err := load(env(m), files(nil)); !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("HM_DPOP=%q: %v", value, err)
		}
	}
	app := func(opts string) (Config, error) {
		return load(env(map[string]string{"SUPERVISOR_TOKEN": "s"}), files(map[string]string{"/data/options.json": opts}))
	}
	if cfg, err := app(options); err != nil || cfg.DPoP != "off" {
		t.Errorf("app default: %v, %v", cfg.DPoP, err)
	}
	if cfg, err := app(`{"approval_timeout_seconds":120,"log_level":"info","dpop":"required"}`); err != nil || cfg.DPoP != "required" {
		t.Errorf("app option: %v, %v", cfg.DPoP, err)
	}
	if _, err := app(`{"approval_timeout_seconds":120,"log_level":"info","dpop":"yes"}`); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("app option invalid: %v", err)
	}
	if cfg, _ := app(options); !strings.Contains(cfg.String(), "dpop=off") {
		t.Errorf("String() = %s", cfg)
	}
}

func TestLoadContainerModeTokenFile(t *testing.T) {
	cfg, err := load(env(map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN_FILE": "/run/secrets/ha"}),
		files(map[string]string{"/run/secrets/ha": "from-file\n"}))
	if err != nil {
		t.Fatal(err)
	}
	if string(cfg.HAToken) != "from-file" || cfg.DataDir != "/data" || cfg.MCPAddr != "127.0.0.1:8765" {
		t.Errorf("config = %+v", cfg)
	}
}

func TestLoadContainerModeRejects(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	with := func(kv ...string) map[string]string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return m
	}
	tests := map[string]map[string]string{
		"no url":                   with("HM_HA_URL", ""),
		"no token":                 with("HM_HA_TOKEN", ""),
		"token and token file":     with("HM_HA_TOKEN_FILE", "/run/secrets/ha"),
		"missing token file":       with("HM_HA_TOKEN", "", "HM_HA_TOKEN_FILE", "/nope"),
		"plaintext on the lan":     with("HM_MCP_ADDR", "0.0.0.0:8765"),
		"plaintext all interfaces": with("HM_MCP_ADDR", ":8765"),
		"bad address":              with("HM_MCP_ADDR", "nonsense"),
		"only cert":                with("HM_TLS_CERT", "/c.pem"),
		"relative cert":            with("HM_TLS_CERT", "c.pem", "HM_TLS_KEY", "/k.pem"),
		"relative data dir":        with("HM_DATA_DIR", "data"),
		"approval timeout":         with("HM_APPROVAL_TIMEOUT", "5"),
		"approval timeout text":    with("HM_APPROVAL_TIMEOUT", "two minutes"),
		"approval wait too short":  with("HM_APPROVAL_WAIT", "4"),
		"approval wait too long":   with("HM_APPROVAL_WAIT", "56"),
		"approval wait text":       with("HM_APPROVAL_WAIT", "soon"),
		"log level":                with("HM_LOG_LEVEL", "loud"),
	}
	for name, m := range tests {
		t.Run(name, func(t *testing.T) {
			_, err := load(env(m), files(nil))
			if !errors.Is(err, server.ErrInvalidConfig) {
				t.Errorf("Load = %v, want ErrInvalidConfig", err)
			}
		})
	}
}

func TestErrorsNeverContainTheToken(t *testing.T) {
	_, err := load(env(map[string]string{"HM_HA_URL": "http://x", "HM_HA_TOKEN": "very-secret-token"}), files(nil))
	if err == nil || strings.Contains(err.Error(), "very-secret-token") {
		t.Errorf("error = %v", err)
	}
	cfg, _ := load(env(map[string]string{"HM_HA_URL": "ws://localhost/api/websocket", "HM_HA_TOKEN": "very-secret-token"}), files(nil))
	if strings.Contains(cfg.String(), "very-secret-token") {
		t.Errorf("String() leaks the token: %s", cfg.String())
	}
}

// testCA returns a freshly generated self-signed certificate in PEM.
func testCA(t *testing.T) string {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "test CA"},
		NotBefore: time.Now(), NotAfter: time.Now().Add(time.Hour), IsCA: true, BasicConstraintsValid: true}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	return string(pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}))
}

func TestLoadContainerModeCAFile(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "wss://ha.local:8123/api/websocket", "HM_HA_TOKEN": "t"}
	with := func(k, v string) map[string]string {
		m := map[string]string{k: v}
		for kk, vv := range base {
			m[kk] = vv
		}
		return m
	}
	cfg, err := load(env(base), files(nil))
	if err != nil || cfg.HARootCAs != nil {
		t.Fatalf("without CA file: %v, %v", cfg.HARootCAs, err)
	}
	for name, tc := range map[string]struct {
		file    string
		content string
		ok      bool
	}{
		"relative":    {"ca.pem", testCA(t), false},
		"missing":     {"/missing.pem", "", false},
		"not PEM":     {"/ca.pem", "hello", false},
		"certificate": {"/ca.pem", testCA(t), true},
	} {
		fsys := map[string]string{}
		if tc.content != "" {
			fsys[tc.file] = tc.content
		}
		cfg, err := load(env(with("HM_HA_CA_FILE", tc.file)), files(fsys))
		if tc.ok != (err == nil) || tc.ok && cfg.HARootCAs == nil {
			t.Errorf("%s: %v, %v", name, cfg.HARootCAs, err)
		}
		if !tc.ok && !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%s: %v, want ErrInvalidConfig", name, err)
		}
	}
}

func TestDataDirNeedsNoCredentials(t *testing.T) {
	for _, tc := range []struct {
		env  map[string]string
		want string
	}{
		{map[string]string{}, ""},
		{map[string]string{"SUPERVISOR_TOKEN": "x", "HM_DATA_DIR": "/elsewhere"}, "/data"},
		{map[string]string{"HM_DATA_DIR": "/var/lib/hm"}, ""}, // the command line reads it
	} {
		if got := DataDir(env(tc.env)); got != tc.want {
			t.Errorf("DataDir(%v) = %q", tc.env, got)
		}
	}
}

func TestPDPAddrMustBeLoopback(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	for addr, ok := range map[string]bool{"127.0.0.1:9000": true, "[::1]:9000": true, "localhost:9000": false, "0.0.0.0:9000": false, ":9000": false, "x": false} {
		m := map[string]string{"HM_PDP_ADDR": addr}
		for k, v := range base {
			m[k] = v
		}
		cfg, err := load(env(m), files(nil))
		if (err == nil) != ok || ok && cfg.PDPAddr != addr {
			t.Errorf("HM_PDP_ADDR=%s: %+v, %v", addr, cfg.PDPAddr, err)
		}
	}
}

// The UI listener is opt-in in container mode (decision U3); its address is checked,
// the source of requests is checked by internal/api whatever the address.
func TestIngressAddr(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	for addr, ok := range map[string]bool{
		"":               true, // no listener, no proxy
		":8099":          true,
		"0.0.0.0:8099":   true,
		"[::]:8099":      true,
		"8099":           false,
		":0":             false,
		":65536":         false,
		":http":          false,
		"host:":          false,
		"a:b:8099":       false,
		"172.30.32.1:-1": false,
	} {
		m := map[string]string{"HM_INGRESS_ADDR": addr}
		if addr != "" {
			m["HM_INGRESS_PROXY"] = "10.0.0.2"
		}
		for k, v := range base {
			m[k] = v
		}
		cfg, err := load(env(m), files(nil))
		if (err == nil) != ok || ok && cfg.UIAddr != addr || !ok && !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("HM_INGRESS_ADDR=%q: %q, %v", addr, cfg.UIAddr, err)
		}
	}
}

// Decision U2: in container mode the proxy in front of the UI is named, exactly one IP.
func TestIngressProxy(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	for _, tc := range []struct {
		addr, proxy, want string
		ok                bool
	}{
		{":8099", "10.0.0.2", "10.0.0.2", true},
		{":8099", "::ffff:10.0.0.2", "10.0.0.2", true},
		{":8099", "fd00::2", "fd00::2", true},
		{":8099", "", "", false},
		{":8099", "10.0.0.0/24", "", false},
		{":8099", "10.0.0.2,10.0.0.3", "", false},
		{":8099", "0.0.0.0", "", false},
		{":8099", "::", "", false},
		{":8099", "fe80::1%eth0", "", false},
		{":8099", "224.0.0.1", "", false},
		{":8099", "proxy.local", "", false},
		{"", "10.0.0.2", "", false},
		{"", "", "invalid IP", true},
	} {
		m := map[string]string{"HM_INGRESS_ADDR": tc.addr, "HM_INGRESS_PROXY": tc.proxy}
		for k, v := range base {
			m[k] = v
		}
		cfg, err := load(env(m), files(nil))
		if (err == nil) != tc.ok || tc.ok && cfg.UIProxy.String() != tc.want || !tc.ok && !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%+v: %v, %v", tc, cfg.UIProxy, err)
		}
	}
}

// Behind a reverse proxy (HM_PROXY) the proxy ends TLS: the listener may then serve
// plaintext beyond loopback, but only to that one address, and the public URL is https.
func TestProxy(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t",
		"HM_PUBLIC_URL": "https://hm.example.org"}
	for _, tc := range []struct {
		name               string
		set                map[string]string
		wantProxy, wantMCP string
		ok                 bool
	}{
		{"default address", map[string]string{"HM_PROXY": "192.0.2.10"}, "192.0.2.10", ":8765", true},
		{"plaintext on the lan", map[string]string{"HM_PROXY": "192.0.2.10", "HM_MCP_ADDR": "0.0.0.0:8765"}, "192.0.2.10", "0.0.0.0:8765", true},
		{"ipv4-mapped", map[string]string{"HM_PROXY": "::ffff:192.0.2.10"}, "192.0.2.10", ":8765", true},
		{"ipv6", map[string]string{"HM_PROXY": "2001:db8::10"}, "2001:db8::10", ":8765", true},
		{"with a certificate too", map[string]string{"HM_PROXY": "192.0.2.10", "HM_TLS_CERT": "/c.pem", "HM_TLS_KEY": "/k.pem"}, "192.0.2.10", ":8765", true},
		{"no proxy", nil, "", "127.0.0.1:8765", true},
		{"range", map[string]string{"HM_PROXY": "192.0.2.0/24"}, "", "", false},
		{"two addresses", map[string]string{"HM_PROXY": "192.0.2.10,192.0.2.11"}, "", "", false},
		{"unspecified", map[string]string{"HM_PROXY": "0.0.0.0"}, "", "", false},
		{"zone", map[string]string{"HM_PROXY": "fe80::1%eth0"}, "", "", false},
		{"multicast", map[string]string{"HM_PROXY": "224.0.0.1"}, "", "", false},
		{"mapped unspecified", map[string]string{"HM_PROXY": "::ffff:0.0.0.0"}, "", "", false},
		{"mapped multicast", map[string]string{"HM_PROXY": "::ffff:224.0.0.1"}, "", "", false},
		{"host name", map[string]string{"HM_PROXY": "traefik"}, "", "", false},
		{"no public url", map[string]string{"HM_PROXY": "192.0.2.10", "HM_PUBLIC_URL": ""}, "", "", false},
		{"plaintext public url", map[string]string{"HM_PROXY": "127.0.0.1", "HM_PUBLIC_URL": "http://localhost:8765"}, "", "", false},
		{"bad address", map[string]string{"HM_PROXY": "192.0.2.10", "HM_MCP_ADDR": "nonsense"}, "", "", false},
	} {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for k, v := range tc.set {
			m[k] = v
		}
		cfg, err := load(env(m), files(nil))
		if (err == nil) != tc.ok || !tc.ok && !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%s: %v", tc.name, err)
			continue
		}
		got := ""
		if cfg.Proxy.IsValid() {
			got = cfg.Proxy.String()
		}
		if tc.ok && (got != tc.wantProxy || cfg.MCPAddr != tc.wantMCP) {
			t.Errorf("%s: proxy %v, mcp %q", tc.name, cfg.Proxy, cfg.MCPAddr)
		}
	}
}

// HM_PROXY is not available in app mode yet; set there, it stops the start rather than
// being ignored.
func TestProxyRefusedInAppMode(t *testing.T) {
	_, err := load(env(map[string]string{"SUPERVISOR_TOKEN": "s", "HM_PROXY": "192.0.2.10"}), files(map[string]string{appOptions: options}))
	if !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("Load = %v, want ErrInvalidConfig", err)
	}
}

// Issue #66, decision of 2026-11-13: CT monitoring is on unless switched off; the key of
// Cert Spotter is optional, from a private file or the environment (then taken out of
// it), and never shown.
func TestCTOptions(t *testing.T) {
	base := map[string]string{"HM_HA_URL": "ws://localhost:8123/api/websocket", "HM_HA_TOKEN": "t"}
	with := func(kv ...string) func(string) string {
		m := map[string]string{}
		for k, v := range base {
			m[k] = v
		}
		for i := 0; i < len(kv); i += 2 {
			m[kv[i]] = kv[i+1]
		}
		return env(m)
	}
	for value, want := range map[string]bool{"": true, "on": true, "off": false} {
		if cfg, err := load(with("HM_CT_WATCH", value), files(nil)); err != nil || cfg.CTWatch != want || cfg.CTKey != "" {
			t.Errorf("HM_CT_WATCH=%q: %v, %v", value, cfg.CTWatch, err)
		}
	}
	for _, bad := range [][]string{
		{"HM_CT_WATCH", "yes"},
		{"HM_CT_SSLMATE_KEY", "has space"},
		{"HM_CT_SSLMATE_KEY", strings.Repeat("k", 257)},
		{"HM_CT_SSLMATE_KEY", "k", "HM_CT_SSLMATE_KEY_FILE", "/run/secrets/ct"},
		{"HM_CT_SSLMATE_KEY_FILE", "/nope"},
		{"HM_CT_SSLMATE_KEY_FILE", "/run/secrets/empty"},
	} {
		if _, err := load(with(bad...), files(map[string]string{"/run/secrets/empty": "\n"})); !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%v: %v", bad, err)
		}
	}
	var unset []string
	cfg, err := Load(server.Env{Getenv: with("HM_CT_SSLMATE_KEY", "abc_123"), ReadFile: files(nil), Stat: statAs(0o600),
		Unsetenv: func(k string) error { unset = append(unset, k); return nil }})
	if err != nil || cfg.CTKey != "abc_123" || !slices.Contains(unset, "HM_CT_SSLMATE_KEY") {
		t.Errorf("key from the environment: %v %v %v", cfg.CTKey, unset, err)
	}
	if strings.Contains(cfg.String(), "abc_123") || !strings.Contains(cfg.String(), "ct=true ct_key=true") {
		t.Errorf("String() = %s", cfg)
	}
	if _, err := Load(server.Env{Getenv: with("HM_CT_SSLMATE_KEY", "abc"), ReadFile: files(nil), Stat: statAs(0o600),
		Unsetenv: func(k string) error {
			if k == "HM_CT_SSLMATE_KEY" {
				return errors.New("no")
			}
			return nil
		}}); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("key that cannot be taken out of the environment: %v", err)
	}
	if cfg, err := load(with("HM_CT_SSLMATE_KEY_FILE", "/run/secrets/ct"), files(map[string]string{"/run/secrets/ct": "from-file\n"})); err != nil || cfg.CTKey != "from-file" {
		t.Errorf("key file: %v %v", cfg.CTKey, err)
	}
	if _, err := Load(server.Env{Getenv: with("HM_CT_SSLMATE_KEY_FILE", "/run/secrets/ct"), ReadFile: files(map[string]string{"/run/secrets/ct": "k"}),
		Stat: statAs(0o644), Unsetenv: func(string) error { return nil }}); !errors.Is(err, server.ErrInvalidConfig) {
		t.Errorf("readable key file: %v", err)
	}
	app := func(opts string) (Config, error) {
		return load(env(map[string]string{"SUPERVISOR_TOKEN": "s"}), files(map[string]string{"/data/options.json": opts}))
	}
	if cfg, err := app(options); err != nil || !cfg.CTWatch || cfg.CTKey != "" {
		t.Errorf("app default: %v, %v", cfg.CTWatch, err)
	}
	if cfg, err := app(`{"approval_timeout_seconds":120,"log_level":"info","ct_watch":"off","ct_sslmate_key":"k-1"}`); err != nil || cfg.CTWatch || cfg.CTKey != "k-1" {
		t.Errorf("app options: %v, %v, %v", cfg.CTWatch, cfg.CTKey, err)
	}
	for _, opts := range []string{`{"approval_timeout_seconds":120,"log_level":"info","ct_watch":"maybe"}`,
		`{"approval_timeout_seconds":120,"log_level":"info","ct_sslmate_key":"a b"}`} {
		if _, err := app(opts); !errors.Is(err, server.ErrInvalidConfig) {
			t.Errorf("%s: %v", opts, err)
		}
	}
}

// The first setting in the order is reported, one the order does not name after all others,
// and an error of no setting is not lost.
func TestFirstOf(t *testing.T) {
	wrong := func(name string) error { return setting(name, errors.New(name)) }
	core := server.ConfigError{{Setting: "new", Err: errors.New("new")}, {Setting: "b", Err: errors.New("b")}}
	other := errors.New("other")
	for name, tc := range map[string]struct {
		errs []error
		want string
	}{
		"of both parts":     {[]error{wrong("c"), core, wrong("a")}, "a"},
		"unknown last":      {[]error{core, wrong("c")}, "b"},
		"unknown alone":     {[]error{core[:1]}, "new"},
		"none of a setting": {[]error{nil, other}, "other"},
	} {
		if err := firstOf([]string{"a", "b", "c"}, tc.errs...); err == nil || err.Error() != tc.want {
			t.Errorf("%s: %v, want %s", name, err, tc.want)
		}
	}
	if err := firstOf([]string{"a"}, nil, setting("a", nil)); err != nil {
		t.Errorf("nothing wrong: %v", err)
	}
}
