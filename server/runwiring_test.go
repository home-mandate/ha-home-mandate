// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/netip"
	"os"
	"regexp"
	"strings"
	"testing"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// What Run hands from the configuration, the program and the adapter to the parts of the
// gateway, seen from outside: each is one argument that nothing else would miss.

// running is a gateway started by Run, with its UI behind the platform's interface.
type running struct {
	t       *testing.T
	logs    *lockedBuffer
	ui, mcp string // the addresses of its listeners
	stop    func()
}

var uiListens, mcpListens = regexp.MustCompile(`"UI listening for Ingress","addr":"([^"]+)"`), regexp.MustCompile(`"MCP endpoint listening","addr":"([^"]+)"`)

// runGateway starts the gateway of cfg on a and waits until it runs.
func runGateway(t *testing.T, cfg Config, a platform.Adapter) *running {
	t.Helper()
	cfg.InPlatform, cfg.MCPAddr, cfg.UIAddr, cfg.UIProxy = true, "127.0.0.1:0", "127.0.0.1:0", netip.MustParseAddr("127.0.0.1")
	r := &running{t: t, logs: &lockedBuffer{}}
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- New(cfg, a, Program{Version: "1.2.3-test", Commit: "c0ffee"}, r.logs).Run(ctx) }()
	stopped := false
	r.stop = func() {
		if cancel(); stopped {
			return
		}
		stopped = true
		if code := <-done; code != ExitOK {
			t.Errorf("exit %d: %s", code, r.logs)
		}
	}
	t.Cleanup(r.stop)
	waitUntil(t, func() bool { return strings.Contains(r.logs.String(), "home-mandate started") })
	log := r.logs.String()
	r.ui, r.mcp = uiListens.FindStringSubmatch(log)[1], mcpListens.FindStringSubmatch(log)[1]
	return r
}

// asks sends the UI's API a request of the owner and decodes the answer into out.
func (r *running) asks(method, path string, body, out any) int {
	r.t.Helper()
	data, err := json.Marshal(body)
	if err != nil {
		r.t.Fatal(err)
	}
	req, err := http.NewRequestWithContext(r.t.Context(), method, "http://"+r.ui+path, nil)
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("X-Remote-User-Id", ownerID)
	if method != http.MethodGet {
		var session struct {
			CSRFToken string `json:"csrf_token"`
		}
		r.asks(http.MethodGet, "/api/session", nil, &session)
		req.Body, req.ContentLength = io.NopCloser(bytes.NewReader(data)), int64(len(data))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-HM-CSRF", session.CSRFToken)
	}
	res, err := (&http.Client{Timeout: testwait.Long}).Do(req)
	if err != nil {
		r.t.Fatal(err)
	}
	defer res.Body.Close()
	answer, err := io.ReadAll(res.Body)
	if err == nil && out != nil {
		err = json.Unmarshal(answer, out)
	}
	if err != nil {
		r.t.Fatalf("%s %s: %d %s: %v", method, path, res.StatusCode, answer, err)
	}
	return res.StatusCode
}

// addPhone makes the owner an approver with their phone, as the UI does.
func (r *running) addPhone() (status int) {
	r.t.Helper()
	var list struct {
		Version string `json:"version"`
	}
	r.asks(http.MethodGet, "/api/approvers", nil, &list)
	return r.asks(http.MethodPut, "/api/approvers/"+ownerID, map[string]any{"base_version": list.Version, "ui": false, "ui_critical": false, "language": nil,
		"devices": []map[string]any{{"service": ownersPhone.Address, "binding": ownersPhone.Binding, "critical": true}}}, nil)
}

// household is an adapter with the owner and their phone; check, if set, is its check of
// the channels.
func household(check func(platform.Channel) error) *fake.Adapter {
	a := wholeAdapter()
	a.Offers.Identity = fake.NewIdentity([]platform.Person{{Subject: ownerID, Name: "Markus", Admin: true, Active: true}},
		[]platform.HouseholdPerson{{Subject: ownerID, Name: "Markus", Devices: []string{ownersPhone.Binding}}})
	a.Offers.Channels = checkedChannels{fake.Channels{Devices: []platform.ChannelCandidate{{Channel: ownersPhone, Name: "Markus", Owner: ownerID}}}, check}
	return a
}

type checkedChannels struct {
	platform.ChannelDirectory
	check func(platform.Channel) error
}

func (c checkedChannels) CheckChannel(ch platform.Channel) error {
	if c.check != nil {
		return c.check(ch)
	}
	return c.ChannelDirectory.CheckChannel(ch)
}

func dataDirFor(t *testing.T) string { return newCLI(t).envVars["HM_DATA_DIR"] }

// The store of the approvers asks the adapter whether it delivers to a phone, and what the
// adapter says of a refusal reaches the log only fit for it.
func TestTheApproversAreCheckedByTheAdapter(t *testing.T) {
	r := runGateway(t, Config{DataDir: dataDirFor(t)}, household(nil))
	if status := r.addPhone(); status != http.StatusOK {
		t.Errorf("a phone the adapter delivers to: %d, log %s", status, r.logs)
	}
	refusing := runGateway(t, Config{DataDir: dataDirFor(t)}, household(func(platform.Channel) error { return errHostile }))
	status := refusing.addPhone()
	if log := refusing.logs.String(); status != http.StatusBadRequest || !strings.Contains(log, "approver not stored") || !strings.Contains(log, "lost the wire") || !fitForTheLog(log) {
		t.Errorf("a phone it refuses: %d, log %s", status, log)
	}
}

// The first start creates the key of the checkpoints, and the gateway signs with it what the
// log holds, here at the next start.
func TestTheFirstStartCreatesTheKeyTheLogIsSignedWith(t *testing.T) {
	cfg := Config{DataDir: dataDirFor(t)}
	r := runGateway(t, cfg, household(nil))
	created, err := readKey(keyPath(cfg.DataDir, ""))
	if err != nil {
		t.Error(err)
	}
	if status := r.addPhone(); status != http.StatusOK { // an entry to sign
		t.Fatalf("%d, log %s", status, r.logs)
	}
	r.stop()
	runGateway(t, cfg, household(nil))
	s, err := openTestStore(t.Context(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	waitUntil(t, func() bool {
		signed, err := s.log.HasCheckpoints(t.Context())
		return err == nil && signed
	})
	if key, err := readKey(keyPath(cfg.DataDir, "")); err != nil || !key.Equal(created) {
		t.Errorf("another key after the second start, %v", err)
	}
}

// The key is the one of the configuration, where it names one.
func TestTheKeyOfTheConfigurationCounts(t *testing.T) {
	key := keyPath(dataDirFor(t), "")
	runGateway(t, Config{DataDir: dataDirFor(t), AuditKeyFile: key}, household(nil)).stop()
	if _, err := os.Stat(key); err != nil {
		t.Error(err)
	}
}

// What changed among the settings since the last start is in the audit log.
func TestTheStartRecordsChangedSettings(t *testing.T) {
	cfg := Config{DataDir: dataDirFor(t), PublicURL: "https://hm.example.org"}
	runGateway(t, cfg, household(nil)).stop()
	cfg.PublicURL = "https://hm.example.net"
	runGateway(t, cfg, household(nil)).stop()
	s, err := openTestStore(t.Context(), cfg.DataDir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	var log bytes.Buffer
	if err := s.log.Export(t.Context(), &log); err != nil || !strings.Contains(log.String(), `"setting":"public_origin","value":"https://hm.example.net"`) {
		t.Errorf("%v\n%s", err, log.String())
	}
}

// The mode of DPoP reaches the authorization server, which offers it, and the MCP endpoint,
// which refuses a token without a key where it is required.
func TestTheDPoPModeReachesBothServers(t *testing.T) {
	for mode, wantStatus := range map[string]int{"optional": http.StatusOK, "required": http.StatusUnauthorized} {
		dir := dataDirFor(t)
		r := runGateway(t, Config{DataDir: dir, PublicURL: "https://hm.example.org", DPoP: mode}, household(nil))
		res, err := http.Get("http://" + r.mcp + "/.well-known/oauth-authorization-server")
		if err != nil {
			t.Fatal(err)
		}
		metadata, err := io.ReadAll(res.Body)
		_ = res.Body.Close()
		if err != nil || !strings.Contains(string(metadata), "dpop_signing_alg_values_supported") {
			t.Errorf("%s: metadata %s, %v", mode, metadata, err)
		}
		req, err := http.NewRequest(http.MethodPost, "http://"+r.mcp+"/mcp", strings.NewReader(
			`{"jsonrpc":"2.0","id":1,"method":"initialize","params":{"protocolVersion":"2025-06-18","capabilities":{},"clientInfo":{"name":"x","version":"1"}}}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+agentToken(t, dir))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		res, err = http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		_ = res.Body.Close()
		if res.StatusCode != wantStatus {
			t.Errorf("%s: a token without a key: %d, want %d", mode, res.StatusCode, wantStatus)
		}
	}
}

// agentToken registers an agent in the database of a running gateway, as the command line
// does with other things, and returns its access token, which is bound to no key.
func agentToken(t *testing.T, dir string) string {
	t.Helper()
	s, err := openTestStore(t.Context(), dir)
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	a, err := s.agents.Register(t.Context(), "Voice assistant", localAdmin)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := s.agents.IssueTokens(t.Context(), a.ClientID, fakeResource)
	if err != nil {
		t.Fatal(err)
	}
	return tokens.AccessToken
}

// Agents and the UI see the version of the program.
func TestTheVersionReachesAgentsAndTheUI(t *testing.T) {
	dir := dataDirFor(t)
	r := runGateway(t, Config{DataDir: dir, PublicURL: "https://hm.example.org"}, household(nil))
	agent, err := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(t.Context(), &sdk.StreamableClientTransport{
		Endpoint: "http://" + r.mcp + "/mcp", HTTPClient: &http.Client{Transport: bearer{agentToken(t, dir)}}, MaxRetries: -1}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer agent.Close()
	if info := agent.InitializeResult().ServerInfo; info.Version != "1.2.3-test" {
		t.Errorf("MCP: %+v", info)
	}
	var system struct{ Version, Commit string }
	if status := r.asks(http.MethodGet, "/api/system", nil, &system); status != http.StatusOK || system.Version != "1.2.3-test" || system.Commit != "c0ffee" {
		t.Errorf("UI: %d, %+v", status, system)
	}
}

// The admission says in the gateway's log whom it left out of the approvers.
func TestTheAdmissionLogs(t *testing.T) {
	logs := &lockedBuffer{}
	logger := slog.New(slog.NewJSONHandler(logs, nil))
	cfg := Config{DataDir: dataDirFor(t)}
	s, _ := New(cfg, wholeAdapter(), Program{}, logs).open(t.Context(), cfg, wholeAdapter().Offers, logger)
	if s == nil {
		t.Fatalf("not opened: %s", logs)
	}
	defer s.store.Close()
	_, _, _ = s.admission.Resolved(t.Context(), "hm-read-only", audit.Actor{Kind: audit.ActorUser, ID: "stranger"})
	if log := logs.String(); !strings.Contains(log, "left out of the approvers placeholder") {
		t.Errorf("log %s", log)
	}
}

// The hint on the platform's board says where the UI is: in the platform itself only if it
// runs the gateway.
func TestTheHintSaysWhereTheUIIs(t *testing.T) {
	hint := func(inPlatform bool) string {
		board := &fake.Board{}
		f := newFakePlatform(t, func(f *fakePlatform) {
			f.state.cfg.InPlatform, f.adapter.Offers.Board, f.adapter.Offers.Frontend = inPlatform, board, homeAssistantFrontend
			if err := f.state.approvers.Put(t.Context(), approval.Approver{UserID: ownerID, UI: true, UICritical: true}, localAdmin); err != nil {
				t.Fatal(err)
			}
			if err := f.state.store.SetSetting(t.Context(), "approval_bell", "on"); err != nil {
				t.Fatal(err)
			}
		})
		f.admit()
		f.connects()
		f.asks("lock.front", "unlock")
		waitUntil(t, func() bool { return len(board.Rung()) > 0 })
		return board.Rung()[0].Message.Body
	}
	if in, out := hint(true), hint(false); in == out {
		t.Errorf("both say %q", in)
	}
}
