// SPDX-License-Identifier: AGPL-3.0-or-later

package server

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
	g, err := newGatewayForHomeAssistant(runCtx, s, slog.New(slog.DiscardHandler))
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
// phones offered, or the status if they cannot be read, one entry per event, and what reads it at any time.
func watchApprovers(t *testing.T, g *gateway) (<-chan string, func() string) {
	t.Helper()
	const supervisor = "172.30.32.2:1234"
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = supervisor
		g.ingress.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	get := func(path string) (int, []byte) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = supervisor
		req.Header.Set("X-Remote-User-Id", ownerID)
		rec := httptest.NewRecorder()
		g.ingress.Handler.ServeHTTP(rec, req)
		return rec.Code, rec.Body.Bytes()
	}
	var session struct {
		CSRF string `json:"csrf_token"`
	}
	if _, body := get("/api/session"); json.Unmarshal(body, &session) != nil || session.CSRF == "" {
		t.Fatalf("session: %s", body)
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
	// read is the list as the settings read it, or the status that says why not.
	read := func() string {
		var list struct {
			Approvers []struct {
				Devices []struct{ Service, State, Name string } `json:"devices"`
			} `json:"approvers"`
			Candidates struct {
				Devices []struct{ Service, State string } `json:"devices"`
			} `json:"candidates"`
		}
		code, body := get("/api/approvers")
		if code != http.StatusOK {
			return fmt.Sprint(code)
		}
		_ = json.Unmarshal(body, &list)
		return fmt.Sprint(list.Approvers, list.Candidates.Devices)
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
			seen <- read()
		}
	}()
	return seen, read
}

// toldGateway is a running gateway with the owner's phone at mobile_app_markus, bound to
// binding ("" for the phone there is), and what the open settings read of it.
type toldGateway struct {
	t     *testing.T
	seen  <-chan string
	read  func() string
	looks atomic.Int32
}

const lookEvery = 20 * time.Millisecond

func newToldGateway(t *testing.T, fake *fakeHomeAssistant, binding string) *toldGateway {
	t.Helper()
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	t.Cleanup(haSrv.Close)
	s, err := openStore(context.Background(), newCLI(t).envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.store.Close() })
	ch := phoneChannel("mobile_app_markus")
	ch.Binding = binding
	if err := s.approvers.Put(context.Background(), approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: ch}}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws" + strings.TrimPrefix(haSrv.URL, "http") + "/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", IngressAddr: "127.0.0.1:0", IngressProxy: config.SupervisorAddr, ApprovalTimeout: 2 * time.Minute}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newGatewayForHomeAssistant(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	tg := &toldGateway{t: t}
	g.phones.every = lookEvery
	look := g.phones.look
	g.phones.look = func(ctx context.Context) bool { ok := look(ctx); tg.looks.Add(1); return ok }
	done := make(chan int, 1)
	go func() { done <- g.run(ctx) }()
	t.Cleanup(func() { cancel(); <-done })
	waitUntil(t, func() bool { return g.status().HAConnected && tg.looks.Load() > 0 && g.serviceUser() != "" })
	tg.seen, tg.read = watchApprovers(t, g)
	return tg
}

// told waits until the settings read want after an event.
func (g *toldGateway) told(want string) {
	g.t.Helper()
	last := "nothing"
	for deadline := time.After(testwait.Long); last != want; {
		select {
		case last = <-g.seen:
		case <-deadline:
			g.t.Fatalf("the UI last read %s, want %s", last, want)
		}
	}
}

// quiet wants no event within a few looks.
func (g *toldGateway) quiet() {
	g.t.Helper()
	time.Sleep(5 * lookEvery)
	select {
	case got := <-g.seen:
		g.t.Errorf("told again without a change: %s", got)
	default:
	}
}

// A phone renamed in its app shows in the open settings without a reload: the gateway
// tells the UI once a look found another state, name or binding, and again once the phone
// can be chosen under its new service. A change of the registry that changes nothing of
// the approvers' devices tells nothing, and reading the list, which the UI does each
// time, never makes another event.
func TestAChangeOfAPhoneIsToldToTheUI(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	g := newToldGateway(t, fake, "")
	// Home Assistant offers the new service only a moment after the new name.
	fake.offer("mobile_app_markus")
	fake.touchPhone("Markus neu")
	g.told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus no_device}]")
	fake.offer("")
	g.told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus_neu ok}]")
	for range 5 {
		before := g.looks.Load()
		fake.touchPhone("Markus neu")
		waitUntil(t, func() bool { return g.looks.Load() > before })
	}
	g.quiet()
}

// A device whose phone is gone waits for another one: a phone that can be chosen now, or
// under another service, is told to the UI though the device shows the same.
func TestAPhoneThatCanBeChosenIsToldToTheUI(t *testing.T) {
	fake := &fakeHomeAssistant{t: t, phoneName: "Neu", offered: "mobile_app_other"}
	g := newToldGateway(t, fake, "dev-old")
	fake.offer("")
	fake.touchPhone("Neu")
	g.told("[{[{mobile_app_markus missing }]}] [{mobile_app_neu ok}]")
	fake.touchPhone("Neuer")
	g.told("[{[{mobile_app_markus missing }]}] [{mobile_app_neuer ok}]")
	g.quiet()
}

// While Home Assistant is gone the list cannot be read (its candidates come from there),
// but the UI is told: when the connection ends and when the phones are known again.
func TestHomeAssistantGoneAndBackIsToldToTheUI(t *testing.T) {
	fake := &fakeHomeAssistant{t: t}
	g := newToldGateway(t, fake, "")
	fake.leave(true)
	g.told("503")
	fake.leave(false)
	select {
	case <-g.seen:
	case <-time.After(testwait.Long):
		t.Fatal("the UI was not told of the return")
	}
	// The read right after may come too early for the people of the household; the UI reads
	// again until the phone is there.
	const back = "[{[{mobile_app_markus ok Markus}]}] [{mobile_app_markus ok}]"
	last := ""
	for deadline := time.Now().Add(testwait.Long); last != back; time.Sleep(lookEvery) {
		if time.Now().After(deadline) {
			t.Fatalf("the UI last read %s, want %s", last, back)
		}
		last = g.read()
	}
}
