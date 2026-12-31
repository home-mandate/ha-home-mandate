// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"math"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// startError runs a gateway that must not start, and returns its one log line.
func startError(t *testing.T, cfg Config, a platform.Adapter) (msg, reason string) {
	t.Helper()
	ctx, logs := newEndsAfter(math.MaxInt), &lockedBuffer{} // ends if it does start
	code := New(cfg, a, Program{}, io.MultiWriter(logs, ctx)).Run(ctx)
	var line struct{ Level, Msg, Error string }
	if err := json.Unmarshal([]byte(logs.String()), &line); err != nil || code != ExitFailure || line.Level != "ERROR" {
		t.Errorf("exit %d, not one error: %q (%v)", code, logs, err)
	}
	return line.Msg, line.Error
}

// Whoever fills a Config is held to the rules of LoadConfig, with the same words, before
// anything is opened.
func TestRunRefusesWhatLoadConfigRefuses(t *testing.T) {
	const https = "https://hm.example.org"
	for name, tc := range map[string]struct {
		env  map[string]string
		edit func(*Config)
	}{
		"a relative data directory":       {map[string]string{"HM_DATA_DIR": "data"}, func(c *Config) { c.DataDir = "data" }},
		"a certificate without a key":     {map[string]string{"HM_TLS_CERT": "/c"}, func(c *Config) { c.TLSCert = "/c" }},
		"a relative certificate":          {map[string]string{"HM_TLS_CERT": "c", "HM_TLS_KEY": "/k"}, func(c *Config) { c.TLSCert, c.TLSKey = "c", "/k" }},
		"plaintext for the network":       {map[string]string{"HM_MCP_ADDR": "0.0.0.0:8765"}, func(c *Config) { c.MCPAddr = "0.0.0.0:8765" }},
		"plaintext on every address":      {map[string]string{"HM_MCP_ADDR": ":8765"}, func(c *Config) { c.MCPAddr = ":8765" }},
		"no address":                      {map[string]string{"HM_MCP_ADDR": "x"}, func(c *Config) { c.MCPAddr = "x" }},
		"a proxy that is none":            {map[string]string{"HM_PROXY": "0.0.0.0", "HM_PUBLIC_URL": https}, func(c *Config) { c.Proxy, c.PublicURL = netip.IPv4Unspecified(), https }},
		"a proxy without a public URL":    {map[string]string{"HM_PROXY": "192.0.2.1"}, func(c *Config) { c.Proxy = netip.MustParseAddr("192.0.2.1") }},
		"a proxy with a plaintext URL":    {map[string]string{"HM_PROXY": "192.0.2.1", "HM_PUBLIC_URL": "http://localhost"}, func(c *Config) { c.Proxy, c.PublicURL = netip.MustParseAddr("192.0.2.1"), "http://localhost" }},
		"the PDP for the network":         {map[string]string{"HM_PDP_ADDR": ":8766"}, func(c *Config) { c.PDPAddr = ":8766" }},
		"the PDP for the network, by TLS": {map[string]string{"HM_PDP_ADDR": ":8766", "HM_TLS_CERT": "/c", "HM_TLS_KEY": "/k"}, func(c *Config) { c.PDPAddr, c.TLSCert, c.TLSKey = ":8766", "/c", "/k" }},
		"the PDP at a name":               {map[string]string{"HM_PDP_ADDR": "localhost:8766"}, func(c *Config) { c.PDPAddr = "localhost:8766" }},
		"a plaintext public URL":          {map[string]string{"HM_PUBLIC_URL": "http://hm.example.org"}, func(c *Config) { c.PublicURL = "http://hm.example.org" }},
		"a public URL with a path":        {map[string]string{"HM_PUBLIC_URL": https + "/x"}, func(c *Config) { c.PublicURL = https + "/x" }},
		"a short approval timeout":        {map[string]string{"HM_APPROVAL_TIMEOUT": "29"}, func(c *Config) { c.ApprovalTimeout = 29 * time.Second }},
		"a long approval timeout":         {map[string]string{"HM_APPROVAL_TIMEOUT": "601"}, func(c *Config) { c.ApprovalTimeout = 601 * time.Second }},
		"a negative approval timeout":     {map[string]string{"HM_APPROVAL_TIMEOUT": "-1"}, func(c *Config) { c.ApprovalTimeout = -time.Second }},
		"a short approval wait":           {map[string]string{"HM_APPROVAL_WAIT": "4"}, func(c *Config) { c.ApprovalWait = 4 * time.Second }},
		"a long approval wait":            {map[string]string{"HM_APPROVAL_WAIT": "56"}, func(c *Config) { c.ApprovalWait = 56 * time.Second }},
		"an unknown DPoP mode":            {map[string]string{"HM_DPOP": "Required"}, func(c *Config) { c.DPoP = "Required" }},
		"a key no header carries":         {map[string]string{"HM_CT_SSLMATE_KEY": "a\nb"}, func(c *Config) { c.CTKey = "a\nb" }},
		"several":                         {map[string]string{"HM_DPOP": "x", "HM_MCP_ADDR": ":1", "HM_PUBLIC_URL": "x"}, func(c *Config) { c.DPoP, c.MCPAddr, c.PublicURL = "x", ":1", "x" }},
	} {
		t.Run(name, func(t *testing.T) {
			dir := newCLI(t).envVars["HM_DATA_DIR"]
			cfg := Config{DataDir: dir}
			tc.edit(&cfg)
			_, want := LoadConfig(Env{Getenv: env(tc.env), Unsetenv: func(string) error { return nil }}, nil)
			if !errors.Is(want, ErrInvalidConfig) {
				t.Fatalf("LoadConfig: %v", want)
			}
			if _, err := cfg.checked(); err == nil || !errors.Is(err, ErrInvalidConfig) || strings.Join(texts(err), "\n") != strings.Join(texts(want), "\n") {
				t.Errorf("errors %q, want %q", texts(err), texts(want))
			}
			a := &changingAdapter{Adapter: wholeAdapter()}
			if msg, got := startError(t, cfg, a); msg != "invalid configuration" || got != reason(want) {
				t.Errorf("%s: %s, want %s", msg, got, reason(want))
			}
			if left, err := os.ReadDir(dir); err != nil || len(left) > 0 || a.asked > 0 {
				t.Errorf("the start went on: %v, %v, adapter asked %d times", left, err, a.asked)
			}
		})
	}
}

func texts(err error) []string {
	var wrong ConfigError
	errors.As(err, &wrong)
	var out []string
	for _, w := range wrong {
		out = append(out, w.Setting+": "+w.Error())
	}
	return out
}

// What LoadConfig returns is used as it is, and a field that is not set gets the default.
func TestTheCheckKeepsWhatLoadConfigReturns(t *testing.T) {
	for name, vars := range map[string]map[string]string{
		"nothing set": {},
		"plaintext here": {"HM_DATA_DIR": "/d", "HM_MCP_ADDR": "[::1]:1", "HM_PDP_ADDR": "127.0.0.2:2", "HM_PUBLIC_URL": "http://LOCALHOST:8765/", "HM_AUDIT_KEY_FILE": "/k/audit",
			"HM_APPROVAL_TIMEOUT": "30", "HM_APPROVAL_WAIT": "55", "HM_DPOP": "optional", "HM_CT_WATCH": "off", "HM_LOG_LEVEL": "debug"},
		"a proxy": {"HM_PROXY": "::ffff:192.0.2.1", "HM_PUBLIC_URL": "https://HM.example.org:8765"},
		"TLS":     {"HM_TLS_CERT": "/c", "HM_TLS_KEY": "/k", "HM_PUBLIC_URL": "https://[2001:db8::1]", "HM_APPROVAL_TIMEOUT": "600", "HM_APPROVAL_WAIT": "5", "HM_DPOP": "required", "HM_CT_SSLMATE_KEY": "k3y"},
	} {
		cfg, err := LoadConfig(Env{Getenv: env(vars), Unsetenv: func(string) error { return nil }}, nil)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		cfg.Mode, cfg.InPlatform, cfg.UIAddr, cfg.UIProxy = "app", true, ":8099", uiProxy
		if got, err := cfg.checked(); err != nil || got != cfg {
			t.Errorf("%s:\n%+v, want\n%+v; %v", name, got, cfg, err)
		}
	}
	want, err := LoadConfig(Env{Getenv: env(nil)}, nil)
	if err != nil {
		t.Fatal(err)
	}
	want.CTWatch = false // the one default that is not the zero value's meaning (Config)
	if got, err := (Config{}).checked(); err != nil || got != want {
		t.Errorf("the zero value: %+v, want %+v; %v", got, want, err)
	}
}

// An adapter the gateway cannot run on is an error that says what is missing.
func TestRunRefusesAnIncompleteAdapter(t *testing.T) {
	noIdentity := wholeAdapter()
	noIdentity.Offers.Identity = nil
	for want, a := range map[string]platform.Adapter{
		"none": nil, "name": &fake.Adapter{ID: "no name"}, "hass has no executor": &fake.Adapter{ID: adapterName}, "hass has no identity": noIdentity,
	} {
		dir := newCLI(t).envVars["HM_DATA_DIR"]
		msg, got := startError(t, Config{DataDir: dir}, a)
		if msg != "cannot start" || got != platform.ErrIncompleteAdapter.Error()+": "+want {
			t.Errorf("%s: %s: %s", want, msg, got)
		}
		if left, err := os.ReadDir(dir); err != nil || len(left) > 0 {
			t.Errorf("%s: the start went on: %v, %v", want, left, err)
		}
	}
}

// A gateway runs once: the second Run does not reach the adapter.
func TestTheSecondRunIsRefused(t *testing.T) {
	a, logs := &changingAdapter{Adapter: wholeAdapter()}, &lockedBuffer{}
	srv := New(Config{DataDir: filepath.Join(t.TempDir(), "missing", "data")}, a, Program{}, logs)
	if code := srv.Run(t.Context()); code != ExitFailure || a.asked != 1 {
		t.Fatalf("exit %d, asked %d times", code, a.asked)
	}
	if code := srv.Run(t.Context()); code != ExitFailure || a.asked != 1 || !strings.Contains(logs.String(), "ran already") {
		t.Errorf("exit %d, asked %d times: %s", code, a.asked, logs)
	}
}

func TestErrorsWithoutContentHaveAText(t *testing.T) {
	for _, err := range []error{ConfigError(nil), ConfigError{}, ConfigError{{}}, SettingError{}, SettingError{Setting: "HM_X"}} {
		if err.Error() == "" {
			t.Errorf("%#v has no text", err)
		}
	}
}

// A command line that lacks a part says so where the part is needed; the rest works.
func TestACommandLineWithoutAPartSaysSo(t *testing.T) {
	c := newCLI(t)
	e, _, stderr := c.env("")
	whole := commandLine(e)
	for want, tc := range map[string]struct {
		edit func(*CommandLine)
		args []string
	}{
		"no check of the platform's channels": {func(c *CommandLine) { c.CheckChannel = nil }, []string{"approver", "add", "u1", "mobile_app_x"}},
		"no gateway":                          {func(c *CommandLine) { c.Serve = nil }, []string{"serve"}},
	} {
		stderr.Reset()
		line := whole
		tc.edit(&line)
		if code := line.Run(t.Context(), tc.args); code != ExitFailure || !strings.Contains(stderr.String(), want) {
			t.Errorf("%v: exit %d, %q", tc.args, code, stderr)
		}
		if code := line.Run(t.Context(), []string{"approver", "list"}); code != ExitOK {
			t.Errorf("without %s, approver list: exit %d, %q", want, code, stderr)
		}
	}
}

// Why a device is refused is the adapter's text, without the contract's words before it and
// fit for a terminal; an error of any other form is shown as it is.
func TestApproverAddShowsTheReasonOfTheAdapter(t *testing.T) {
	for want, refusal := range map[string]error{
		`"desk" cannot be added: no phone of this house`: fmt.Errorf("%w: no phone of this house", platform.ErrInvalidChannel),
		`"desk" cannot be added: no phone`:               errors.New("no \x1bphone"),
	} {
		c := newCLI(t)
		e, _, stderr := c.env("")
		line := commandLine(e)
		line.CheckChannel = func(platform.Channel) error { return refusal }
		code := line.Run(t.Context(), []string{"approver", "add", "u1", "desk"})
		if first, _, _ := strings.Cut(stderr.String(), "\n"); code != ExitUsage || first != "home-mandate: "+want {
			t.Errorf("%v: exit %d, %q, want %q", refusal, code, first, want)
		}
	}
}

// The endpoint for other gateways listens on an IP address only, so a name is refused before
// anything is opened, and the text says what to write instead.
func TestThePDPAtANameSaysWhatToWrite(t *testing.T) {
	const want = "HM_PDP_ADDR must name a loopback IP address such as 127.0.0.1, not localhost"
	if msg, got := startError(t, Config{DataDir: dataDirFor(t), PDPAddr: "localhost:8766"}, wholeAdapter()); msg != "invalid configuration" || got != want {
		t.Errorf("%s: %s", msg, got)
	}
}
