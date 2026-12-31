// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

// reason drops the prefix of ErrInvalidConfig for a log line that already says the
// configuration is invalid; other errors stay as they are.
func TestReason(t *testing.T) {
	tests := []struct {
		name string
		err  error
		want string
	}{
		{"invalid", fmt.Errorf("%w: HM_DATA_DIR must be absolute", ErrInvalidConfig), "HM_DATA_DIR must be absolute"},
		{"wrapped further", fmt.Errorf("%w; hint", fmt.Errorf("%w: read x: denied", ErrInvalidConfig)), "read x: denied; hint"},
		{"other error", errors.New("config: invalid configuration: not wrapped"), "config: invalid configuration: not wrapped"},
		{"prefix not at the start", fmt.Errorf("start: %w: x", ErrInvalidConfig), "start: config: invalid configuration: x"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			if got := reason(tc.err); got != tc.want {
				t.Errorf("reason = %q, want %q", got, tc.want)
			}
		})
	}
}

// The commands take the data directory of the platform where it decides, else HM_DATA_DIR.
func TestDataDirOfTheCommands(t *testing.T) {
	for _, tc := range []struct {
		platform, env string
		want          string
		ok            bool
	}{
		{"", "", "/data", true}, {"/data", "/elsewhere", "/data", true}, {"", "/var/lib/hm", "/var/lib/hm", true}, {"", "data", "", false},
	} {
		c := CommandLine{DataDir: tc.platform, Env: Env{Getenv: env(map[string]string{"HM_DATA_DIR": tc.env})}}
		if got, err := c.dataDir(); got != tc.want || (err == nil) != tc.ok {
			t.Errorf("platform %q, HM_DATA_DIR=%q: %q, %v", tc.platform, tc.env, got, err)
		}
	}
}

func env(m map[string]string) func(string) string { return func(k string) string { return m[k] } }

// LoadConfig names every setting that cannot be used, so that the platform's part can put
// its own between them, and calls each as names do.
func TestLoadConfigNamesEveryWrongSetting(t *testing.T) {
	_, err := LoadConfig(Env{Getenv: env(map[string]string{"HM_DATA_DIR": "x", "HM_DPOP": "yes", "HM_CT_WATCH": "yes", "HM_LOG_LEVEL": "loud", "HM_PDP_ADDR": "x"})},
		map[string]string{"HM_DPOP": "dpop"})
	var wrong ConfigError
	if !errors.As(err, &wrong) || !errors.Is(err, ErrInvalidConfig) {
		t.Fatalf("error %v", err)
	}
	var got []string
	for _, w := range wrong {
		got = append(got, w.Setting+": "+reason(w))
	}
	want := []string{"HM_DATA_DIR: HM_DATA_DIR must be absolute", "HM_PDP_ADDR: HM_PDP_ADDR must be a loopback address",
		"HM_DPOP: dpop must be off, optional or required", "HM_CT_WATCH: HM_CT_WATCH must be on or off", "HM_LOG_LEVEL: log level must be debug, info, warning or error"}
	if strings.Join(got, "\n") != strings.Join(want, "\n") {
		t.Errorf("got\n%s", strings.Join(got, "\n"))
	}
	if reason(err) != reason(wrong[0]) {
		t.Errorf("text %q", err)
	}
}

func TestLoadConfigWithoutSettings(t *testing.T) {
	got, err := LoadConfig(Env{Getenv: env(nil)}, nil)
	if want := (Config{DataDir: "/data", MCPAddr: "127.0.0.1:8765", ApprovalTimeout: 2 * time.Minute, ApprovalWait: 45 * time.Second, DPoP: "off", CTWatch: true}); err != nil || got != want {
		t.Errorf("%+v, %v", got, err)
	}
}

// names reach the errors of these three settings and no other (LoadConfig).
func TestTheNamesOfTheErrors(t *testing.T) {
	vars, names := map[string]string{}, map[string]string{}
	for _, s := range settingOrder {
		vars[s], names[s] = "x y", "option_"+strings.ToLower(s)
	}
	_, err := LoadConfig(Env{Getenv: env(vars), Unsetenv: func(string) error { return nil }}, names)
	var wrong ConfigError
	if !errors.As(err, &wrong) {
		t.Fatal(err)
	}
	var refused, renamed []string
	for _, w := range wrong {
		refused = append(refused, w.Setting)
		if strings.Contains(w.Error(), "option_") {
			renamed = append(renamed, w.Setting)
		}
	}
	if want := []string{"HM_DPOP", "HM_CT_WATCH", "HM_CT_SSLMATE_KEY"}; !slices.Equal(renamed, want) || !slices.Equal(refused, settingOrder) {
		t.Errorf("renamed %v, want %v; refused %v, want %v", renamed, want, refused, settingOrder)
	}
}
