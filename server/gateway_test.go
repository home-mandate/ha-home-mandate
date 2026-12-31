// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	ownerID      = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	leftoverBell = "hm_approval_00112233445566778899aabbccddeeff"
)

// fakeHomeAssistant answers the WebSocket API with a small household.
type fakeHomeAssistant struct {
	t  *testing.T
	mu sync.Mutex
	// calls are the service calls received, as domain.service.
	calls []string
	// failConfig and failUser make that many get_config and auth/current_user commands
	// fail; negative: all of them.
	failConfig, failUser int
	// starting is how many answers to get_config say Home Assistant is still starting.
	starting int
	// lateServices counts the answers to get_services without the phone's service, given
	// until Home Assistant said it has started.
	lateServices int
	started      bool
	// asked are the commands received in order, get_config with the state it answered.
	asked []string
	// phoneName is the name Markus' phone registered with, "" for Markus.
	phoneName string
	// offered is the notify service Home Assistant offers for the phone, "" for its name's.
	offered string
	// registryChanged sends device_registry_updated to the connection that subscribed it.
	registryChanged func()
	// gone refuses new connections; drop ends the one there is.
	gone bool
	drop func()
	// holdConfig, if set, holds the answers to get_config until it is closed.
	holdConfig chan struct{}
	// refused are the event types whose subscription is refused; rejectToken refuses the
	// access token.
	refused     []string
	rejectToken bool
	// actions are the buttons of the last notification with any; tell sends an event to the
	// connection that subscribed its type.
	actions []string
	tell    map[string]func(data map[string]any, user string)
}

// press reports that user pressed the button action, as the Companion App does.
func (f *fakeHomeAssistant) press(user, action string) {
	f.mu.Lock()
	tell := f.tell["mobile_app_notification_action"]
	f.mu.Unlock()
	tell(map[string]any{"action": action}, user)
}

// takeActions keeps the buttons of a notification.
func (f *fakeHomeAssistant) takeActions(msg map[string]any) {
	data, _ := msg["service_data"].(map[string]any)
	data, _ = data["data"].(map[string]any)
	list, _ := data["actions"].([]any)
	if len(list) == 0 {
		return
	}
	f.actions = nil
	for _, a := range list {
		button, _ := a.(map[string]any)
		id, _ := button["action"].(string)
		f.actions = append(f.actions, id)
	}
}

// leave ends the connection and takes no new one, as Home Assistant while it restarts,
// until away is false.
func (f *fakeHomeAssistant) leave(away bool) {
	f.mu.Lock()
	f.gone = away
	drop := f.drop
	f.mu.Unlock()
	if away {
		drop()
	}
}

// phone is the name of Markus' phone and the notify service Home Assistant offers for it.
func (f *fakeHomeAssistant) phone() (name, service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	name = cmp.Or(f.phoneName, "Markus")
	return name, cmp.Or(f.offered, "mobile_app_"+strings.ToLower(strings.ReplaceAll(name, " ", "_")))
}

// touchPhone gives the phone name, as its app does, and tells of a change of the registry.
func (f *fakeHomeAssistant) touchPhone(name string) {
	f.mu.Lock()
	f.phoneName = name
	tell := f.registryChanged
	f.mu.Unlock()
	tell()
}

// offer sets the notify service offered, without telling anything, as Home Assistant does.
func (f *fakeHomeAssistant) offer(service string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.offered = service
}

// fails tells whether the command with *remaining failures left fails now.
func (f *fakeHomeAssistant) fails(remaining *int) bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	if *remaining == 0 {
		return false
	}
	if *remaining > 0 {
		*remaining--
	}
	return true
}

func (f *fakeHomeAssistant) serve(w http.ResponseWriter, r *http.Request) {
	f.mu.Lock()
	gone := f.gone
	f.mu.Unlock()
	if gone {
		http.Error(w, "gone", http.StatusBadGateway)
		return
	}
	conn, err := websocket.Accept(w, r, nil)
	if err != nil {
		return
	}
	defer conn.CloseNow()
	f.mu.Lock()
	f.drop = func() { _ = conn.CloseNow() }
	f.mu.Unlock()
	ctx := r.Context()
	write := func(v any) {
		data, _ := json.Marshal(v)
		_ = conn.Write(ctx, websocket.MessageText, data)
	}
	write(map[string]any{"type": "auth_required"})
	if _, _, err := conn.Read(ctx); err != nil {
		return
	}
	f.mu.Lock()
	rejected, refused, hold := f.rejectToken, f.refused, f.holdConfig
	f.mu.Unlock()
	if rejected {
		write(map[string]any{"type": "auth_invalid", "message": "Invalid access token or password"})
		return
	}
	write(map[string]any{"type": "auth_ok", "ha_version": "2026.9.4"})
	for {
		_, data, err := conn.Read(ctx)
		if err != nil {
			return
		}
		var msg map[string]any
		_ = json.Unmarshal(data, &msg)
		id, typ := msg["id"], msg["type"]
		f.ask(typ)
		var result any = nil
		switch typ {
		case "ping":
			write(map[string]any{"id": id, "type": "pong"})
			continue
		case "get_config":
			if f.fails(&f.failConfig) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unknown_error", "message": "starting"}})
				continue
			}
			state := "RUNNING"
			if f.fails(&f.starting) {
				state = "STARTING"
			}
			f.mu.Lock()
			f.started = f.started || state == "RUNNING"
			f.mu.Unlock()
			f.ask("get_config:" + state)
			result = map[string]any{"state": state, "version": "2026.9.4", "time_zone": "Europe/Berlin", "language": "de", "country": "DE",
				"unit_system": map[string]string{"temperature": "°C", "length": "km"}}
			if hold != nil {
				go func() {
					<-hold
					write(map[string]any{"id": id, "type": "result", "success": true, "result": result})
				}()
				continue
			}
		case "auth/current_user":
			if f.fails(&f.failUser) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unknown_error", "message": "starting"}})
				continue
			}
			result = map[string]any{"id": "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b", "name": "Home-Mandate", "is_admin": true}
		case "config/auth/list":
			result = []map[string]any{{"id": ownerID, "name": "Markus", "is_owner": true, "is_active": true, "group_ids": []string{"system-admin"}},
				{"id": "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b", "name": "Home-Mandate", "is_active": true, "group_ids": []string{"system-admin"}}}
		case "persistent_notification/get":
			result = []map[string]any{{"notification_id": leftoverBell}, {"notification_id": "someone_else"}}
		case "call_service":
			f.mu.Lock()
			f.calls = append(f.calls, msg["domain"].(string)+"."+msg["service"].(string))
			f.takeActions(msg)
			f.mu.Unlock()
			result = map[string]any{}
		case "config/device_registry/list": // Markus' phone: the gateway checks it before every send (#297)
			name, _ := f.phone()
			result = []map[string]any{{"id": "dev-markus", "name": name, "identifiers": [][]string{{"mobile_app", "app-markus"}}}}
		case "get_services": // and the notify service Home Assistant offers for it
			_, service := f.phone()
			notify := map[string]any{service: map[string]any{}}
			f.mu.Lock()
			if !f.started {
				f.lateServices++
				notify = map[string]any{}
			}
			f.mu.Unlock()
			result = map[string]any{"notify": notify}
		case "subscribe_events":
			event, _ := msg["event_type"].(string)
			if slices.Contains(refused, event) {
				write(map[string]any{"id": id, "type": "result", "success": false, "error": map[string]any{"code": "unauthorized", "message": "Unauthorized"}})
				continue
			}
			f.mu.Lock()
			if f.tell == nil {
				f.tell = map[string]func(map[string]any, string){}
			}
			f.tell[event] = func(data map[string]any, user string) {
				write(map[string]any{"id": id, "type": "event", "event": map[string]any{"event_type": event, "data": data, "context": map[string]any{"user_id": user}}})
			}
			f.mu.Unlock()
			if msg["event_type"] == "device_registry_updated" {
				f.mu.Lock()
				f.registryChanged = func() {
					write(map[string]any{"id": id, "type": "event", "event": map[string]any{"event_type": "device_registry_updated", "data": map[string]any{"action": "update", "device_id": "dev-markus"}}})
				}
				f.mu.Unlock()
			}
		case "get_states", "config/entity_registry/list", "config/area_registry/list":
			result = []any{}
		}
		write(map[string]any{"id": id, "type": "result", "success": true, "result": result})
	}
}

func (f *fakeHomeAssistant) ask(typ any) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if s, ok := typ.(string); ok {
		f.asked = append(f.asked, s)
	}
}

func (f *fakeHomeAssistant) askedSoFar() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.asked)
}

func (f *fakeHomeAssistant) received() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.calls)
}

// The gateway as serve starts it: connected to Home Assistant, it reads the household's
// configuration, removes approval hints a crash left in the bell, reports its state to
// the UI and serves the UI on the Ingress listener only to the Supervisor.
func TestGatewayWithHomeAssistantAndIngress(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer haSrv.Close()
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	certFile, keyFile := selfSigned(t, t.TempDir())
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile, PublicURL: "https://hm.example.org:8765",
		HABrowserURL: "https://ha.example.org", HAHTTPURL: "https://ha.example.org", IngressAddr: "127.0.0.1:0",
		IngressProxy:    config.SupervisorAddr,
		ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newGatewayForHomeAssistant(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	defer func() {
		cancel()
		<-done
	}()

	deadline := time.Now().Add(testwait.Long)
	for !(g.status().HAConnected && g.householdTimeZone() != "" && slices.Contains(fake.received(), "persistent_notification.dismiss")) {
		if time.Now().After(deadline) {
			t.Fatalf("status %+v, calls %v", g.status(), fake.received())
		}
		time.Sleep(10 * time.Millisecond)
	}
	st := g.status()
	if st.HAVersion != "2026.9.4" || st.TimeZone != "Europe/Berlin" || st.Language != "de" || st.Country != "DE" || st.Units["temperature"] != "°C" ||
		st.ServiceUser != "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b" || st.HASince.IsZero() || g.householdLanguage() != "de" {
		t.Errorf("status = %+v", st)
	}
	if calls := fake.received(); slices.Contains(calls, "persistent_notification.create") || len(calls) != 1 {
		t.Errorf("calls = %v, want one dismiss of the leftover", calls)
	}

	// Over the network the Ingress listener answers nobody but the Supervisor.
	resp, err := http.Get("http://" + g.ingressL.Addr().String() + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("from 127.0.0.1 = %d", resp.StatusCode)
	}
	// As the Supervisor: the API with the gateway's state.
	req := httptest.NewRequest(http.MethodGet, "/api/system", nil)
	req.RemoteAddr = "172.30.32.2:1234"
	req.Header.Set("X-Remote-User-Id", ownerID)
	rec := httptest.NewRecorder()
	g.ingress.Handler.ServeHTTP(rec, req)
	var sys struct {
		Mode   string  `json:"mode"`
		MCPURL *string `json:"mcp_url"`
		HA     struct {
			Connected bool    `json:"connected"`
			UserName  *string `json:"user_name"`
		} `json:"ha"`
		TLS struct {
			Present    bool    `json:"present"`
			ValidUntil *string `json:"valid_until"`
		} `json:"tls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sys); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("system = %d %s", rec.Code, rec.Body)
	}
	if sys.Mode != "container" || sys.MCPURL == nil || *sys.MCPURL != "https://hm.example.org:8765/mcp" || !sys.HA.Connected ||
		sys.HA.UserName == nil || *sys.HA.UserName != "Home-Mandate" || !sys.TLS.Present || sys.TLS.ValidUntil == nil {
		t.Errorf("system = %+v", sys)
	}
	// The UI itself (the embedded build or its placeholder).
	req = httptest.NewRequest(http.MethodGet, "/", nil)
	req.RemoteAddr = "172.30.32.2:1234"
	rec = httptest.NewRecorder()
	g.ingress.Handler.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("UI = %d %v", rec.Code, rec.Header())
	}

	g.host.Status(platform.Status{})
	if g.status().HAConnected && g.householdTimeZone() != "" {
		t.Error("disconnect not recorded")
	}
}

func TestIngressListenerNeedsAFreeAddress(t *testing.T) {
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	busy := httptest.NewServer(http.NotFoundHandler())
	defer busy.Close()
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws://localhost:1/api/websocket", HAToken: "t", MCPAddr: "127.0.0.1:0",
		IngressAddr: strings.TrimPrefix(busy.URL, "http://"), ApprovalTimeout: 2 * time.Minute}
	if _, err := newGatewayForHomeAssistant(context.Background(), s, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("gateway started on a busy Ingress address")
	}
}

func TestTLSStatusWithoutCertificate(t *testing.T) {
	if st := (&gateway{}).tlsStatus(); st.Present || !st.ValidUntil.IsZero() || st.RenewalFailed || st.Proxy {
		t.Errorf("status = %+v", st)
	}
	if st := (&gateway{proxied: true}).tlsStatus(); st.Present || !st.Proxy {
		t.Errorf("behind a proxy: status = %+v", st)
	}
}

// Decision U8: the Home Assistant token is never stored. After a gateway ran with it,
// no file of the data directory contains it.
func TestTheHomeAssistantTokenIsNeverStored(t *testing.T) {
	c := newCLI(t)
	const token = "ha-secret-token-must-not-be-stored-7f3a9c"
	c.envVars["HM_HA_TOKEN"] = token
	e, _, _ := c.env("")
	stderr := &lockedBuffer{}
	e.stderr = stderr
	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan int, 1)
	go func() { done <- run(ctx, []string{"serve"}, e) }()
	for deadline := time.Now().Add(testwait.Long); !strings.Contains(stderr.String(), "home-mandate started"); {
		if time.Now().After(deadline) {
			t.Fatalf("gateway did not start: %s", stderr)
		}
		time.Sleep(10 * time.Millisecond)
	}
	c.register("Agent")
	cancel()
	<-done
	entries, err := os.ReadDir(c.envVars["HM_DATA_DIR"])
	if err != nil || len(entries) == 0 {
		t.Fatalf("data directory: %v", err)
	}
	for _, entry := range entries {
		data, err := os.ReadFile(filepath.Join(c.envVars["HM_DATA_DIR"], entry.Name()))
		if err != nil {
			t.Fatal(err)
		}
		if strings.Contains(string(data), token) {
			t.Errorf("%s contains the Home Assistant token", entry.Name())
		}
	}
	if strings.Contains(stderr.String(), token) {
		t.Error("the log contains the Home Assistant token")
	}
}

// Decision U2: in app mode the Supervisor must be at the trusted address, else the UI
// stays locked; in container mode the configured proxy is taken as it is.
func TestTrustedProxy(t *testing.T) {
	logger := slog.New(slog.DiscardHandler)
	supervisor := config.SupervisorAddr
	at := func(addrs ...string) func(context.Context, string) ([]netip.Addr, error) {
		return func(_ context.Context, host string) ([]netip.Addr, error) {
			if host != "supervisor" {
				t.Errorf("looked up %q", host)
			}
			var out []netip.Addr
			for _, a := range addrs {
				out = append(out, netip.MustParseAddr(a))
			}
			return out, nil
		}
	}
	app := config.Config{Mode: config.ModeApp, IngressProxy: supervisor}
	for _, tc := range []struct {
		name   string
		lookup func(context.Context, string) ([]netip.Addr, error)
		want   netip.Addr
	}{
		{"as expected", at("172.30.32.2"), supervisor},
		{"IPv4-mapped, with IPv6 too", at("fd0c:ac1e:2100::2", "::ffff:172.30.32.2"), supervisor},
		{"moved", at("172.30.40.2"), netip.Addr{}},
		{"nothing", at(), netip.Addr{}},
		{"lookup failed", func(context.Context, string) ([]netip.Addr, error) { return nil, errors.New("no such host") }, netip.Addr{}},
	} {
		if got := trustedProxy(context.Background(), app, tc.lookup, logger); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	proxy := netip.MustParseAddr("10.0.0.2")
	container := config.Config{Mode: config.ModeContainer, IngressProxy: proxy}
	if got := trustedProxy(context.Background(), container, nil, logger); got != proxy {
		t.Errorf("container mode = %v", got)
	}
	if addrs, err := lookupHost(context.Background(), "localhost"); err != nil || len(addrs) == 0 {
		t.Errorf("lookupHost(localhost) = %v, %v", addrs, err)
	}
}

// startBehindProxy runs a gateway in container mode behind the reverse proxy at proxy,
// without a certificate of its own, until the test ends.
func startBehindProxy(t *testing.T, haURL, proxy string) *gateway {
	t.Helper()
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.store.Close() })
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haURL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", Proxy: netip.MustParseAddr(proxy), PublicURL: "https://hm.example.org",
		HABrowserURL: "https://ha.example.org", HAHTTPURL: "https://ha.example.org", IngressAddr: "127.0.0.1:0",
		IngressProxy: config.SupervisorAddr, ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newGatewayForHomeAssistant(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return g
}

// Behind a reverse proxy (HM_PROXY) the MCP listener speaks plaintext to the proxy only:
// the UI runs in direct mode without a certificate of its own, the UI shows the MCP
// address, and any other sender gets an empty 403.
func TestGatewayBehindAProxy(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer haSrv.Close()
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	t.Run("served to the proxy", func(t *testing.T) {
		g := startBehindProxy(t, haSrv.URL, "127.0.0.1")
		if g.certs != nil || g.direct == nil {
			t.Fatalf("certificate %v, direct mode %v", g.certs, g.direct != nil)
		}
		base := "http://" + g.listener.Addr().String()
		resp, err := noRedirect.Get(base + "/ui/signin")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, "https://ha.example.org/auth/authorize?") ||
			!strings.Contains(loc, "redirect_uri=https%3A%2F%2Fhm.example.org%2Fui%2Fsignin%2Fcallback") {
			t.Errorf("sign-in = %d %q", resp.StatusCode, loc)
		}
		resp, err = http.Get(base + "/.well-known/oauth-authorization-server")
		if err != nil {
			t.Fatal(err)
		}
		var meta struct{ Issuer string }
		err = json.NewDecoder(resp.Body).Decode(&meta)
		resp.Body.Close()
		if err != nil || meta.Issuer != "https://hm.example.org" {
			t.Errorf("issuer %q, %v", meta.Issuer, err)
		}
		// The administrator check asks Home Assistant: wait until the gateway is connected.
		for deadline := time.Now().Add(testwait.Long); !g.status().HAConnected; {
			if time.Now().After(deadline) {
				t.Fatal("gateway did not connect to Home Assistant")
			}
			time.Sleep(10 * time.Millisecond)
		}
		req := httptest.NewRequest(http.MethodGet, "/api/system", nil)
		req.RemoteAddr = "172.30.32.2:1234"
		req.Header.Set("X-Remote-User-Id", ownerID)
		rec := httptest.NewRecorder()
		g.ingress.Handler.ServeHTTP(rec, req)
		var sys struct {
			MCPURL *string `json:"mcp_url"`
			TLS    struct {
				Present, Proxy bool
			} `json:"tls"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &sys); err != nil || sys.MCPURL == nil || *sys.MCPURL != "https://hm.example.org/mcp" ||
			sys.TLS.Present || !sys.TLS.Proxy {
			t.Errorf("system = %d %s", rec.Code, rec.Body)
		}
	})

	// Issue #161: the proxy passes the public name on over loopback.
	t.Run("an agent through the proxy on the same host", func(t *testing.T) {
		g := startBehindProxy(t, haSrv.URL, "127.0.0.1")
		ctx := context.Background()
		a, err := g.state.agents.Register(ctx, "Proxy", localAdmin)
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := g.state.agents.IssueTokens(ctx, a.ClientID, "https://hm.example.org/mcp")
		if err != nil {
			t.Fatal(err)
		}
		for host, want := range map[string]int{"hm.example.org": http.StatusOK, "evil.example": http.StatusForbidden} {
			req, _ := http.NewRequest(http.MethodPost, "http://"+g.listener.Addr().String()+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("Host %s = %d %q, want %d", host, resp.StatusCode, body, want)
			}
		}
	})

	t.Run("refused to anyone else", func(t *testing.T) {
		g := startBehindProxy(t, haSrv.URL, "192.0.2.10")
		for _, path := range []string{"/ui/signin", "/mcp", "/.well-known/oauth-authorization-server"} {
			resp, err := noRedirect.Get("http://" + g.listener.Addr().String() + path)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || len(body) != 0 {
				t.Errorf("%s from 127.0.0.1 with another proxy = %d %q", path, resp.StatusCode, body)
			}
		}
	})
}

// Announcements started by Home Assistant's callbacks read the database; run returns only
// after they ended, so that nothing reads it once it is closed.
func TestRunWaitsForBackgroundAnnouncements(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer haSrv.Close()
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newGatewayForHomeAssistant(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	var finished atomic.Bool
	release := make(chan struct{})
	g.background.Go(func() {
		<-release
		finished.Store(true)
	})
	cancel()
	select {
	case <-done:
		t.Fatal("run returned while an announcement was still running")
	case <-time.After(testwait.Never):
	}
	close(release)
	<-done
	if !finished.Load() {
		t.Error("announcement did not finish")
	}
}

// startGateway runs a gateway against fake until the test ends; stop ends it early and
// returns run's result.
func startGateway(t *testing.T, fake *fakeHomeAssistant) (g *gateway, stop func() int) {
	t.Helper()
	return startGatewayLogging(t, fake, slog.New(slog.DiscardHandler))
}

// startGatewayLogging is startGateway with a logger.
func startGatewayLogging(t *testing.T, fake *fakeHomeAssistant, logger *slog.Logger) (g *gateway, stop func() int) {
	t.Helper()
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(haSrv.Close)
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { s.store.Close() })
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	cfg := homeAssistantConfig(ctx, s.cfg, logger)
	cfg.RetryMin = 5 * time.Millisecond
	adapter, err := hass.NewAdapter(cfg)
	if err == nil {
		g, err = newGateway(ctx, s, adapter, s.cfg.IngressProxy, logger)
	}
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	var once sync.Once
	code := 0
	stop = func() int {
		once.Do(func() {
			cancel()
			code = <-done
		})
		return code
	}
	t.Cleanup(func() { stop() })
	return g, stop
}

// Nothing is decided without the household's time zone and Home-Mandate's own user: if
// Home Assistant cannot answer at first, they are asked for again until it does.
func TestConfigurationIsReadUntilHomeAssistantAnswers(t *testing.T) {
	g, _ := startGateway(t, &fakeHomeAssistant{t: t, failConfig: 3, failUser: 3})
	deadline := time.Now().Add(testwait.Long)
	for g.householdTimeZone() != "Europe/Berlin" || g.serviceUser() != "5e4d3c2b1a0f9e8d7c6b5a4f3e2d1c0b" {
		if time.Now().After(deadline) {
			t.Fatalf("status %+v", g.status())
		}
		time.Sleep(10 * time.Millisecond)
	}
}

// Home Assistant answers while it is still starting: the directory is read only once it
// says it has started, so that agents never see a part of the household's devices.
func TestTheDirectoryIsReadOnceHomeAssistantHasStarted(t *testing.T) {
	fake := &fakeHomeAssistant{t: t, starting: 2}
	g, _ := startGateway(t, fake)
	deadline := time.Now().Add(testwait.Long)
	for !g.catalog.Ready() {
		if time.Now().After(deadline) {
			t.Fatalf("catalog not ready; asked %v", fake.askedSoFar())
		}
		time.Sleep(10 * time.Millisecond)
	}
	asked := fake.askedSoFar()
	states, running := slices.Index(asked, "get_states"), slices.Index(asked, "get_config:RUNNING")
	if starting := slices.Index(asked, "get_config:STARTING"); starting < 0 || running < 0 || states < 0 || states < running {
		t.Errorf("get_states at %d, get_config STARTING at %d and RUNNING at %d: %v", states, starting, running, asked)
	}
}

// The retries end with the connection: a stop does not wait for Home Assistant.
func TestConfigurationRetriesEndWithTheConnection(t *testing.T) {
	fake := &fakeHomeAssistant{t: t, failConfig: -1}
	g, stop := startGateway(t, fake)
	deadline := time.Now().Add(testwait.Long)
	for !g.status().HAConnected {
		if time.Now().After(deadline) {
			t.Fatal("not connected")
		}
		time.Sleep(10 * time.Millisecond)
	}
	// One get_config waits for Home Assistant's start (haStarted); from the third on,
	// the configuration is retried.
	for configs := 0; configs < 3; {
		configs = 0
		for _, q := range fake.askedSoFar() {
			if q == "get_config" {
				configs++
			}
		}
		if time.Now().After(deadline) {
			t.Fatalf("get_config asked %d times, want a retry", configs)
		}
		time.Sleep(10 * time.Millisecond)
	}
	stopped := make(chan int, 1)
	go func() { stopped <- stop() }()
	select {
	case <-stopped:
	case <-time.After(testwait.Long):
		t.Fatal("run did not return while the configuration was retried")
	}
	if g.householdTimeZone() != "" || g.serviceUser() != "" {
		t.Errorf("status %+v", g.status())
	}
}
