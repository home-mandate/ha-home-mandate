// SPDX-License-Identifier: AGPL-3.0-or-later

package hassconfig

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"regexp"
	"runtime/pprof"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/server"
)

// The whole gateway on the adapter of Home Assistant over a replica of it, seen from
// outside: what the two packages do together and neither shows alone. What the core does
// with any adapter is tested in server, what the adapter reports in internal/hass.

const (
	// waitLong bounds the wait for something that must happen; a passing test never waits
	// that long.
	waitLong = 30 * time.Second
	// waitNever is how long a test gives something that must not happen.
	waitNever = 200 * time.Millisecond
	// retryFast is the adapter's first pause in these tests.
	retryFast = 5 * time.Millisecond

	token = "ha-secret-token-must-not-be-stored-7f3a9c"
)

// lockedBuffer is a buffer the gateway may write while the test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	for deadline := time.Now().Add(waitLong); !cond(); time.Sleep(10 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("waited in vain: %s", what)
		}
	}
}

// running is a gateway on a replica, with the UI open to the owner.
type running struct {
	t    *testing.T
	env  server.Env
	dir  string // the data directory
	logs *lockedBuffer
	// ui and mcp are the addresses of its listeners.
	ui, mcp string
	// stop ends the gateway and returns its exit code; ended is closed at its end.
	stop  func() int
	ended <-chan struct{}
}

var uiListens, mcpListens = regexp.MustCompile(`"UI listening for Ingress","addr":"([^"]+)"`), regexp.MustCompile(`"MCP endpoint listening","addr":"([^"]+)"`)

// start runs a gateway in container mode on ha, configured by vars, after the commands ran
// on its new data directory.
func start(t *testing.T, ha *replica, vars map[string]string, commands ...string) *running {
	t.Helper()
	srv := httptest.NewServer(http.HandlerFunc(ha.serve))
	t.Cleanup(srv.Close)
	r := &running{t: t, logs: &lockedBuffer{}, dir: filepath.Join(t.TempDir(), "data")}
	if err := os.Mkdir(r.dir, 0o700); err != nil {
		t.Fatal(err)
	}
	all := map[string]string{"HM_HA_URL": "ws" + strings.TrimPrefix(srv.URL, "http") + "/api/websocket", "HM_HA_TOKEN": token, "HM_DATA_DIR": r.dir,
		"HM_MCP_ADDR": "127.0.0.1:0", "HM_INGRESS_ADDR": "127.0.0.1:8099", "HM_INGRESS_PROXY": "127.0.0.1"}
	maps.Copy(all, vars)
	r.env = server.Env{Getenv: func(k string) string { return all[k] }, ReadFile: os.ReadFile, Stat: os.Stat,
		Unsetenv: func(string) error { return nil }, Stdin: strings.NewReader(""), Stdout: io.Discard, Stderr: r.logs}
	for _, c := range commands {
		r.command(c)
	}
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("log: %s", r.logs)
		}
	})
	own, adapter := fastAdapter(t, r.env)
	ctx, cancel := context.WithCancel(context.Background())
	code, ended := 0, make(chan struct{})
	go func() {
		defer close(ended)
		code = server.New(own, adapter, server.Program{Version: "test"}, r.logs).Run(ctx)
	}()
	r.ended = ended
	r.stop = func() int {
		cancel()
		select {
		case <-ended:
			return code
		case <-time.After(waitLong):
			t.Error("the gateway did not end")
			return -1
		}
	}
	t.Cleanup(func() { r.stop() })
	begun := false
	t.Cleanup(func() {
		if !begun { // where it hangs
			var stacks bytes.Buffer
			_ = pprof.Lookup("goroutine").WriteTo(&stacks, 1)
			t.Logf("goroutines: %s", &stacks)
		}
	})
	waitUntil(t, "the start", func() bool {
		if strings.Contains(r.logs.String(), "home-mandate started") {
			return true
		}
		select {
		case <-ended:
			t.Fatalf("the gateway ended with %d", code)
		default:
		}
		return false
	})
	begun = true
	log := r.logs.String()
	r.ui, r.mcp = uiListens.FindStringSubmatch(log)[1], mcpListens.FindStringSubmatch(log)[1]
	return r
}

// fastAdapter is what Connect makes of e, except that the adapter's pauses are short and
// the UI listens on any free port, which the configuration does not take.
func fastAdapter(t *testing.T, e server.Env) (server.Config, *hass.Adapter) {
	t.Helper()
	cfg, err := Load(e)
	if err != nil {
		t.Fatal(err)
	}
	cfg.UIAddr = "127.0.0.1:0"
	ac := homeAssistantConfig(t.Context(), cfg, slog.New(slog.NewJSONHandler(e.Stderr, nil)))
	ac.RetryMin, ac.Connection.ReconnectMin, ac.Connection.ReconnectMax = retryFast, retryFast, 10*retryFast
	adapter, err := hass.NewAdapter(ac)
	if err != nil {
		t.Fatal(err)
	}
	return cfg.Config, adapter
}

// command runs a command of the administration on the data directory.
func (r *running) command(line string) {
	r.t.Helper()
	c := server.CommandLine{Env: r.env, Adapter: hass.AdapterName, CheckChannel: hass.CheckChannel}
	if code := c.Run(r.t.Context(), strings.Fields(line)); code != server.ExitOK {
		r.t.Fatalf("%s: exit %d, %s", line, code, r.logs)
	}
}

// asOwner are the headers Home Assistant's Ingress sends with a request of the owner, and
// the browser with one of the UI.
func asOwner() http.Header {
	return http.Header{"X-Remote-User-Id": {ownerID}, "Origin": {"https://ha.example.org"}, "Sec-Fetch-Site": {"same-origin"}}
}

// asks sends the UI's API a request of the owner without a body and decodes the answer
// into out, if it is one.
func (r *running) asks(method, path string, out any) int {
	r.t.Helper()
	req, err := http.NewRequestWithContext(r.t.Context(), method, "http://"+r.ui+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header = asOwner()
	if method != http.MethodGet {
		req.Header.Set("X-HM-CSRF", r.session().CSRF)
	}
	res, err := (&http.Client{Timeout: waitLong}).Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	body, err := io.ReadAll(res.Body)
	if err == nil && res.StatusCode == http.StatusOK {
		err = json.Unmarshal(body, out)
	}
	if err != nil {
		r.t.Fatalf("%s %s: %d %s: %v", method, path, res.StatusCode, body, err)
	}
	return res.StatusCode
}

// reads asks for what the UI shows, and leaves out as it is while the gateway does not know
// the people of the household (503). Any other refusal fails the test: it is no empty answer.
func (r *running) reads(path string, out any) {
	r.t.Helper()
	if code := r.asks(http.MethodGet, path, out); code != http.StatusOK && code != http.StatusServiceUnavailable {
		r.t.Fatalf("GET %s: %d", path, code)
	}
}

type session struct {
	CSRF      string `json:"csrf_token"`
	Household struct {
		TimeZone string            `json:"time_zone"`
		Language string            `json:"language"`
		Country  string            `json:"country"`
		Units    map[string]string `json:"unit_system"`
	} `json:"household"`
}

func (r *running) session() (s session) {
	r.t.Helper()
	r.reads("/api/session", &s)
	return s
}

// platformShown is what the UI shows of Home Assistant.
type platformShown struct {
	Connected bool   `json:"connected"`
	Version   string `json:"version"`
	UserName  string `json:"user_name"`
}

func (r *running) platform() platformShown {
	r.t.Helper()
	var system struct {
		HA platformShown `json:"ha"`
	}
	r.reads("/api/system", &system)
	return system.HA
}

// timeZone is the household's time zone as the UI shows it, "" while it is unknown (the UI
// then shows UTC, or nothing to an administrator who is not known yet either).
func (r *running) timeZone() string {
	r.t.Helper()
	return strings.TrimPrefix(r.session().Household.TimeZone, "UTC")
}

// devices are the names of the devices agents may see.
func (r *running) devices() []string {
	r.t.Helper()
	var list struct {
		Devices []struct{ Name string } `json:"devices"`
	}
	r.asks(http.MethodGet, "/api/devices", &list)
	names := []string{}
	for _, d := range list.Devices {
		names = append(names, d.Name)
	}
	return names
}

// ready waits until the gateway knows what it decides by: the household, its own account
// and the devices.
func (r *running) ready() {
	r.t.Helper()
	waitUntil(r.t, "the household, the own account and the devices", func() bool {
		return r.timeZone() == "Europe/Berlin" && r.platform().UserName == "Home-Mandate" && slices.Equal(r.devices(), []string{"Hall light"})
	})
}

// phones is the list of the approvers' phones and of those to choose from, as the settings
// show it, or the status that says why there is none.
func (r *running) phones() string {
	r.t.Helper()
	var list struct {
		Approvers []struct {
			Devices []struct{ Service, State, Name, Binding string } `json:"devices"`
		} `json:"approvers"`
		Candidates struct {
			Devices []struct{ Service, State string } `json:"devices"`
		} `json:"candidates"`
	}
	if code := r.asks(http.MethodGet, "/api/approvers", &list); code != http.StatusOK {
		return fmt.Sprint(code)
	}
	return fmt.Sprint(list.Approvers, list.Candidates.Devices)
}
