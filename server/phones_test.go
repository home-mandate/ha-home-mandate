// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// gatewayWithPhone is a gateway on a platform with the phone phone, whose owner is an
// approver with a phone at mobile_app_markus bound to binding ("" for one stored by its
// address alone, as the command line does).
func gatewayWithPhone(t *testing.T, phone *onePhone, binding string, before func(*gateway)) *fakePlatform {
	t.Helper()
	return newFakePlatform(t, func(f *fakePlatform) {
		ch := phoneChannel("mobile_app_markus")
		ch.Binding = binding
		if err := f.state.approvers.Put(t.Context(), approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: ch}}}, localAdmin); err != nil {
			t.Fatal(err)
		}
		f.state.cfg.UIAddr = "127.0.0.1:0"
		f.adapter.Offers.Channels, f.adapter.Offers.Frontend, f.before = phone, fake.Frontend{}, before
	})
}

// comes brings a connection up and tells that the phones may have changed since the last
// one, as an adapter does.
func (f *fakePlatform) comes() {
	f.t.Helper()
	f.connects()
	f.send(fake.Step{Channels: true})
}

// storedBinding is the binding of the only approver's only phone as the database has it. A
// phone given up is an error.
func (f *fakePlatform) storedBinding() string {
	f.t.Helper()
	var binding sql.NullString
	var needsChoice bool
	if err := f.state.store.DB().QueryRow(`SELECT binding, needs_choice FROM approver_devices`).Scan(&binding, &needsChoice); err != nil || needsChoice {
		f.t.Fatalf("needs a choice: %v, %v", needsChoice, err)
	}
	return binding.String
}

// The gateway's approvers see the platform's phones (#297): a phone stored by its address
// alone is bound to the one device that has it, without a request.
func TestGatewayBindsTheApproversPhones(t *testing.T) {
	f := gatewayWithPhone(t, &onePhone{id: "dev-markus", name: "Markus"}, "", nil)
	f.comes()
	waitUntil(t, func() bool { return f.storedBinding() == "dev-markus" })
	list, err := f.state.approvers.List(t.Context())
	if err != nil || len(list) != 1 || list[0].Devices[0].Channel.Binding != "dev-markus" || list[0].Devices[0].State != platform.ChannelOK {
		t.Errorf("approvers %+v, %v", list, err)
	}
}

// A platform that is still starting cannot tell which phones it has: the phone is not
// given up then, and it is bound once the platform says that its channels changed, without
// a request.
func TestGatewayBindsThePhonesOnceThePlatformHasStarted(t *testing.T) {
	phone := &onePhone{id: "dev-markus", name: "Markus", starting: true}
	f := gatewayWithPhone(t, phone, "", func(g *gateway) { g.phones.every = lookEvery })
	f.comes()
	waitUntil(t, func() bool {
		asked := 0
		phone.set(func() { asked = phone.asked })
		return asked > 0
	})
	if got := f.storedBinding(); got != "" {
		t.Errorf("bound to %q during the start", got)
	}
	phone.set(func() { phone.starting = false })
	f.send(fake.Step{Channels: true})
	waitUntil(t, func() bool { return f.storedBinding() == "dev-markus" })
}

// watchApprovers opens the UI's event stream of g as the owner and reads the approvers
// whenever approvers.changed comes, as the settings do. It returns the devices read and the
// phones offered, or the status if they cannot be read, one entry per event, and what reads it at any time.
func watchApprovers(t *testing.T, g *gateway) (<-chan string, func() string) {
	t.Helper()
	proxy := netip.AddrPortFrom(uiProxy, 1234).String()
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.RemoteAddr = proxy
		g.ingress.Handler.ServeHTTP(w, r)
	}))
	t.Cleanup(srv.Close)
	get := func(path string) (int, []byte) {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.RemoteAddr = proxy
		req.Header.Set(fake.FrontendHeader, ownerID)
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
		HTTPHeader: http.Header{fake.FrontendHeader: {ownerID}, "Origin": {"https://ha.example.org"}, "Sec-Fetch-Site": {"same-origin"}}})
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

// toldGateway is a running gateway with the owner's phone at mobile_app_markus, and what
// the open settings read of it.
type toldGateway struct {
	*fakePlatform
	phone *onePhone
	seen  <-chan string
	read  func() string
	looks atomic.Int32
}

const lookEvery = 20 * time.Millisecond

// newToldGateway is a gateway on a platform with phone whose settings are open; the owner's
// phone is bound to binding ("" for the phone there is).
func newToldGateway(t *testing.T, phone *onePhone, binding string) *toldGateway {
	t.Helper()
	tg := &toldGateway{phone: phone}
	tg.fakePlatform = gatewayWithPhone(t, phone, binding, func(g *gateway) {
		g.phones.every = lookEvery
		look := g.phones.look
		g.phones.look = func(ctx context.Context) bool { ok := look(ctx); tg.looks.Add(1); return ok }
	})
	tg.comes()
	waitUntil(t, func() bool { return tg.looks.Load() > 0 })
	tg.seen, tg.read = watchApprovers(t, tg.gateway)
	return tg
}

// change changes the phone and tells of it, as the platform does.
func (g *toldGateway) change(change func()) {
	g.t.Helper()
	g.phone.set(change)
	g.send(fake.Step{Channels: true})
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
// can be chosen under its new address. A change of the channels that changes nothing of
// the approvers' devices tells nothing, and reading the list, which the UI does each
// time, never makes another event.
func TestAChangeOfAPhoneIsToldToTheUI(t *testing.T) {
	phone := &onePhone{id: "dev-markus", name: "Markus"}
	g := newToldGateway(t, phone, "")
	// The platform offers the new address only a moment after the new name.
	g.change(func() { phone.name, phone.offered = "Markus neu", "mobile_app_markus" })
	g.told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus no_device}]")
	g.change(func() { phone.offered = "" })
	g.told("[{[{mobile_app_markus changed Markus neu}]}] [{mobile_app_markus_neu ok}]")
	for range 5 {
		before := g.looks.Load()
		g.change(func() {})
		waitUntil(t, func() bool { return g.looks.Load() > before })
	}
	g.quiet()
}

// A device whose phone is gone waits for another one: a phone that can be chosen now, or
// under another address, is told to the UI though the device shows the same.
func TestAPhoneThatCanBeChosenIsToldToTheUI(t *testing.T) {
	phone := &onePhone{id: "dev-markus", name: "Neu", offered: "mobile_app_other"}
	g := newToldGateway(t, phone, "dev-old")
	g.change(func() { phone.offered = "" })
	g.told("[{[{mobile_app_markus missing }]}] [{mobile_app_neu ok}]")
	g.change(func() { phone.name = "Neuer" })
	g.told("[{[{mobile_app_markus missing }]}] [{mobile_app_neuer ok}]")
	g.quiet()
}

// While the platform is gone the list cannot be read (its candidates come from there),
// but the UI is told: when the connection ends and when the phones are known again.
func TestThePlatformGoneAndBackIsToldToTheUI(t *testing.T) {
	phone := &onePhone{id: "dev-markus", name: "Markus"}
	g := newToldGateway(t, phone, "")
	g.goes()
	g.change(func() { phone.away = true }) // the adapter says so at the end of the connection
	g.told("503")
	phone.set(func() { phone.away = false })
	g.comes()
	g.told("[{[{mobile_app_markus ok Markus}]}] [{mobile_app_markus ok}]")
}
