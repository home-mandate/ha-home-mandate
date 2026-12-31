// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"syscall"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/server"
)

const signInOptions = `{"tls_certfile":"","tls_keyfile":"","approval_timeout_seconds":120,"log_level":"info",` +
	`"public_url":"https://mandate.example.org","ha_browser_url":"https://ha.example.org"}`

// supervisor is what an app learns at its start.
type supervisor struct {
	addr string // of the host supervisor; "" if the lookup fails
	err  error  // of the question for the HTTP API
	tls  bool   // whether Home Assistant speaks TLS there
	// slugErr is the error of the question for the slug.
	slugErr error
	// asked are the tokens it was asked with.
	asked []platform.Secret
	// stop, if set, ends the start while the question named at is under way: like a real
	// one, it then fails with what its context says.
	stop context.CancelFunc
	at   string // info, lookup or slug
}

// question is the question named what under way.
func (s *supervisor) question(ctx context.Context, what string) error {
	if s.stop != nil && s.at == what {
		s.stop()
	}
	return ctx.Err()
}

// replace puts s in place of the Supervisor for the test.
func (s *supervisor) replace(t *testing.T) {
	t.Helper()
	lookup, info, slug := lookupHost, coreInfo, appSlug
	t.Cleanup(func() { lookupHost, coreInfo, appSlug = lookup, info, slug })
	lookupHost = func(ctx context.Context, _ string) ([]netip.Addr, error) {
		if err := s.question(ctx, "lookup"); err != nil {
			return nil, err
		}
		if s.addr == "" {
			return nil, errors.New("no such host")
		}
		return []netip.Addr{netip.MustParseAddr(s.addr)}, nil
	}
	coreInfo = func(ctx context.Context, _ string, token platform.Secret, _ hass.Plaintext) (int, bool, error) {
		s.asked = append(s.asked, token)
		if err := s.question(ctx, "info"); err != nil {
			return 0, false, err
		}
		return 8123, s.tls, s.err
	}
	appSlug = func(ctx context.Context, _ string, _ platform.Secret, _ hass.Plaintext) (string, error) {
		if err := s.question(ctx, "slug"); err != nil {
			return "", err
		}
		return "abc_home_mandate", s.slugErr
	}
}

// connect runs Connect with vars and, if it is not empty, options as options.json.
func connect(ctx context.Context, vars map[string]string, options string) (server.Config, platform.Adapter, int, string) {
	var stderr bytes.Buffer
	cfg, adapter, code := Connect(ctx, server.Env{Getenv: env(vars), ReadFile: files(map[string]string{"/data/options.json": options}),
		Stat: statAs(0o600), Unsetenv: func(string) error { return nil }, Stderr: &stderr})
	return cfg, adapter, code, stderr.String()
}

var inApp = map[string]string{"SUPERVISOR_TOKEN": "s"}

// What the Supervisor's API failed with is logged as it is: no file is involved, whatever
// kind of error it is, so the hint how to make one readable has no place here.
func TestAnUnreachableSupervisorStopsTheStart(t *testing.T) {
	for _, err := range []error{errors.New("supervisor unreachable"), fmt.Errorf("supervisor: %w", syscall.EACCES)} {
		(&supervisor{addr: "172.30.32.2", err: err}).replace(t)
		_, adapter, code, log := connect(t.Context(), inApp, signInOptions)
		entry := onlyLine(t, log)
		if adapter != nil || code != server.ExitFailure || entry.Level != "ERROR" ||
			entry.Msg != "cannot ask the Supervisor how Home Assistant is reached" || entry.Error != err.Error() {
			t.Errorf("exit %d, log %s", code, log)
		}
	}
}

type logLine struct{ Level, Msg, Error string }

func onlyLine(t *testing.T, log string) (entry logLine) {
	t.Helper()
	if err := json.Unmarshal([]byte(log), &entry); err != nil || strings.Count(log, "\n") != 1 {
		t.Fatalf("not one JSON line: %q (%v)", log, err)
	}
	return entry
}

// A stop is no failure, also while a question is under way, and nothing is logged of it.
func TestAStopDuringTheQuestionsIsNoFailure(t *testing.T) {
	for _, at := range []string{"before", "info", "lookup", "slug"} {
		ctx, cancel := context.WithCancel(t.Context())
		defer cancel()
		if at == "before" {
			cancel()
		}
		(&supervisor{addr: "172.30.32.2", stop: cancel, at: at}).replace(t)
		if _, adapter, code, log := connect(ctx, inApp, signInOptions); adapter != nil || code != server.ExitOK || log != "" {
			t.Errorf("%s: adapter %v, exit %d, log %s", at, adapter != nil, code, log)
		}
	}
}

// What the household has to change is logged as its configuration: Home Assistant speaks TLS
// and ha_browser_url names no host.
func TestABrowserURLWithoutAHostIsAnInvalidConfiguration(t *testing.T) {
	(&supervisor{addr: "172.30.32.2", tls: true}).replace(t)
	_, adapter, code, log := connect(t.Context(), inApp, strings.Replace(signInOptions, "https://ha.example.org", "https://:8123", 1))
	if entry := onlyLine(t, log); adapter != nil || code != server.ExitFailure || entry.Msg != "invalid configuration" || entry.Error != hass.ErrBrowserURL.Error() {
		t.Errorf("exit %d, log %s", code, log)
	}
}

// The log level of the configuration counts before the gateway runs, too.
func TestTheLogLevelCountsDuringTheQuestions(t *testing.T) {
	for level, want := range map[string]bool{"info": true, "warning": true, "error": false} {
		(&supervisor{addr: "172.30.32.2", slugErr: errors.New("refused")}).replace(t)
		_, adapter, _, log := connect(t.Context(), inApp, strings.Replace(signInOptions, `"log_level":"info"`, `"log_level":"`+level+`"`, 1))
		if got := strings.Contains(log, "the app's slug is unknown"); adapter == nil || got != want {
			t.Errorf("%s: warned %t, want %t: %s", level, got, want, log)
		}
	}
}

// In app mode Home Assistant is reached in plaintext on the Supervisor's network, also for
// the sign-in, and the app has its page in Home Assistant.
func TestTheAdapterOfTheApp(t *testing.T) {
	s := &supervisor{addr: "172.30.32.2"}
	s.replace(t)
	cfg, adapter, code, log := connect(t.Context(), inApp, signInOptions)
	if adapter == nil || code != server.ExitOK {
		t.Fatalf("exit %d, log %s", code, log)
	}
	parts := adapter.Parts()
	if signIn, err := parts.SignIn("/oauth/callback"); err != nil || signIn == nil {
		t.Errorf("app mode with public_url: %v", err)
	}
	if page := parts.Page("/requests"); page != "/app/abc_home_mandate/requests" {
		t.Errorf("page %q", page)
	}
	if cfg.UIProxy != SupervisorAddr || cfg.UIAddr != ":8099" || !cfg.InPlatform || cfg.Mode != "app" || !slices.Equal(s.asked, []platform.Secret{"s"}) {
		t.Errorf("config %+v, asked with %q", cfg, s.asked)
	}
}

// The UI trusts the Supervisor's address only while the Supervisor is there: otherwise it
// gets no address at all, and nobody is served (TestTheUIServesItsProxyOnly in server).
func TestTheUIGetsNoAddressWithoutTheSupervisorAtIt(t *testing.T) {
	for _, addr := range []string{"172.30.40.2", "127.0.0.1", ""} {
		(&supervisor{addr: addr}).replace(t)
		cfg, adapter, _, log := connect(t.Context(), inApp, options)
		if adapter == nil || cfg.UIProxy.IsValid() || cfg.UIAddr != ":8099" {
			t.Errorf("Supervisor at %q: UI at %q serves %v: %s", addr, cfg.UIAddr, cfg.UIProxy, log)
		}
	}
}

// A SUPERVISOR_TOKEN makes it an app, whatever the variables of the container mode say:
// none of them reaches the gateway, except the file of the audit key, which has no option.
func TestTheVariablesOfTheContainerDoNotCountInTheApp(t *testing.T) {
	(&supervisor{addr: "172.30.32.2"}).replace(t)
	plain, _, _, _ := connect(t.Context(), inApp, signInOptions)
	vars := map[string]string{"HM_HA_URL": "ws://127.0.0.1:1", "HM_HA_TOKEN": "other", "HM_HA_BROWSER_URL": "https://evil.example.org",
		"HM_DATA_DIR": "/elsewhere", "HM_TLS_CERT": "/c", "HM_TLS_KEY": "/k", "HM_MCP_ADDR": "0.0.0.0:1", "HM_PDP_ADDR": "127.0.0.1:2",
		"HM_INGRESS_ADDR": "0.0.0.0:3", "HM_INGRESS_PROXY": "192.0.2.1", "HM_PUBLIC_URL": "https://evil.example.org", "HM_APPROVAL_TIMEOUT": "600",
		"HM_APPROVAL_WAIT": "55", "HM_LOG_LEVEL": "debug", "HM_DPOP": "required", "HM_CT_WATCH": "off", "HM_CT_SSLMATE_KEY": "k"}
	maps.Copy(vars, inApp)
	if got, adapter, code, log := connect(t.Context(), vars, signInOptions); adapter == nil || got != plain {
		t.Errorf("exit %d, log %s\n%+v, want\n%+v", code, log, got, plain)
	}
	vars["HM_AUDIT_KEY_FILE"] = "/keys/audit"
	plain.AuditKeyFile = "/keys/audit"
	if got, _, _, _ := connect(t.Context(), vars, signInOptions); got != plain {
		t.Errorf("with a key file\n%+v, want\n%+v", got, plain)
	}
	vars["HM_PROXY"] = "192.0.2.1"
	if _, adapter, code, log := connect(t.Context(), vars, signInOptions); adapter != nil || code != server.ExitFailure || !strings.Contains(log, "HM_PROXY is not available in app mode") {
		t.Errorf("exit %d, log %s", code, log)
	}
}
