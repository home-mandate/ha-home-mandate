// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// The gateway's approvers see Home Assistant's phones (#297): a phone stored by its
// service alone is bound to the one Companion App device that has the service.
func TestGatewayBindsTheApproversPhones(t *testing.T) {
	s := gatewayWithPhone(t, &fakeHomeAssistant{t: t})
	waitUntil(t, func() bool {
		list, err := s.approvers.List(context.Background())
		return err == nil && len(list) == 1 && list[0].Devices[0].Channel.Binding == "dev-markus" && list[0].Devices[0].State == "ok"
	})
}

// Home Assistant answers before its notify services are registered: the phone is not
// given up then, and it is bound once Home Assistant has started, without a request or a
// change of the registry.
func TestGatewayBindsThePhonesOnceHomeAssistantHasStarted(t *testing.T) {
	fake := &fakeHomeAssistant{t: t, starting: 3}
	s := gatewayWithPhone(t, fake)
	sawStart := false
	waitUntil(t, func() bool {
		var binding sql.NullString
		var needsChoice bool
		if err := s.store.DB().QueryRow(`SELECT binding, needs_choice FROM approver_devices`).Scan(&binding, &needsChoice); err != nil || needsChoice {
			t.Fatalf("needs a choice: %v, %v", needsChoice, err)
		}
		fake.mu.Lock()
		sawStart = sawStart || fake.lateServices > 0
		fake.mu.Unlock()
		return binding.String == "dev-markus"
	})
	if !sawStart {
		t.Error("the services were never read during the start")
	}
}

// gatewayWithPhone runs a gateway against fake for the test, with the owner as approver
// whose phone is stored by its service alone.
func gatewayWithPhone(t *testing.T, fake *fakeHomeAssistant) *state {
	t.Helper()
	ctx := context.Background()
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(haSrv.Close)
	c := newCLI(t)
	s, err := openStore(ctx, c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.store.Close() })
	if err := s.approvers.Put(ctx, approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: phoneChannel("mobile_app_markus"), Critical: true}}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", ApprovalTimeout: 2 * time.Minute}
	runCtx, cancel := context.WithCancel(ctx)
	g, err := newGateway(runCtx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	done := make(chan int, 1)
	go func() { done <- g.run(runCtx) }()
	t.Cleanup(func() {
		cancel()
		<-done
	})
	return s
}

// watchApprovers opens the UI's event stream of g as the owner and reads the approvers
// whenever approvers.changed comes, as the settings do. It returns the devices read and the
// phones offered, one entry per event.
func watchApprovers(t *testing.T, g *gateway) <-chan string {
	t.Helper()
	const supervisor = "172.30.32.2:1234"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = supervisor
		g.ingress.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	get := func(path string) []byte {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = supervisor
		req.Header.Set("X-Remote-User-Id", ownerID)
		rec := httptest.NewRecorder()
		g.ingress.Handler.ServeHTTP(rec, req)
		if rec.Code != http.StatusOK {
			t.Errorf("%s = %d %s", path, rec.Code, rec.Body)
		}
		return rec.Body.Bytes()
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if err := json.Unmarshal(get("/api/session"), &session); err != nil || session.CSRF == "" {
		t.Fatalf("session: %v", err)
	}
	ctx, cancel := context.WithCancel(context.Background())
	t.Cleanup(cancel)
	conn, _, err := websocket.Dial(ctx, "ws"+strings.TrimPrefix(srv.URL, "http")+"/api/events", &websocket.DialOptions{
		HTTPHeader: http.Header{"X-Remote-User-Id": {ownerID}, "Origin": {"https://ha.example.org"}, "Sec-Fetch-Site": {"same-origin"}}})
	if err != nil {
		t.Fatal(err)
	}
	hello, _ := json.Marshal(map[string]string{"csrf": session.CSRF})
	if err := conn.Write(ctx, websocket.MessageText, hello); err != nil {
		t.Fatal(err)
	}
	seen := make(chan string, 100)
	done := make(chan struct{})
	t.Cleanup(func() {
		conn.CloseNow()
		<-done
	})
	go func() {
		defer close(done)
		for {
			_, data, err := conn.Read(ctx)
			if err != nil {
				return
			}
			if !strings.Contains(string(data), `"approvers.changed"`) {
				continue
			}
			var list struct {
				Approvers []struct {
					Devices []struct{ Service, State, Name string } `json:"devices"`
				} `json:"approvers"`
				Candidates struct {
					Devices []struct{ Service, State string } `json:"devices"`
				} `json:"candidates"`
			}
			_ = json.Unmarshal(get("/api/approvers"), &list)
			seen <- fmt.Sprint(list.Approvers, list.Candidates.Devices)
		}
	}()
	return seen
}

// A phone renamed in its app shows in the open settings without a reload: the gateway
// tells the UI once a look found another state, name or binding, and again once the phone
// can be chosen under its new service. A change of the registry
// that changes nothing of the approvers' devices tells nothing, and reading the list,
// which the UI does each time, never makes another event.
func TestAChangeOfAPhoneIsToldToTheUI(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer haSrv.Close()
	s, err := openStore(context.Background(), newCLI(t).envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	if err := s.approvers.Put(context.Background(), approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: phoneChannel("mobile_app_markus")}}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", IngressAddr: "127.0.0.1:0", IngressProxy: config.SupervisorAddr, ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newGateway(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	const every = 20 * time.Millisecond
	g.phones.every = every
	var looks atomic.Int32
	look := g.phones.look
	g.phones.look = func(ctx context.Context) { look(ctx); looks.Add(1) }
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	defer func() { cancel(); <-done }()
	waitUntil(t, func() bool { return g.status().HAConnected && looks.Load() > 0 && g.serviceUser() != "" })

	seen := watchApprovers(t, g)
	told := func(want string) {
		t.Helper()
		last := "nothing"
		for deadline := time.After(testwait.Long); last != want; {
			select {
			case last = <-seen:
			case <-deadline:
				t.Fatalf("the UI last read %s, want %s", last, want)
			}
		}
	}
	// Home Assistant offers the new service only a moment after the new name.
	fake.offer("mobile_app_markus")
	fake.touchPhone("Markus neu")
	told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus no_device}]")
	fake.offer("")
	told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus_neu ok}]")
	for range 5 {
		before := looks.Load()
		fake.touchPhone("Markus neu")
		waitUntil(t, func() bool { return looks.Load() > before })
	}
	time.Sleep(5 * every)
	select {
	case got := <-seen:
		t.Errorf("told again without a change: %s", got)
	default:
	}
}
