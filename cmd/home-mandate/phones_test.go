// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"database/sql"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/config"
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
