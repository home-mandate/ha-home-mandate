// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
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
	ctx := context.Background()
	fake := &fakeHomeAssistant{t: t}
	haSrv := httptest.NewServer(http.HandlerFunc(fake.serve))
	defer haSrv.Close()
	c := newCLI(t)
	s, err := openStore(ctx, c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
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
	defer func() {
		cancel()
		<-done
	}()
	waitUntil(t, func() bool {
		list, err := s.approvers.List(ctx)
		return err == nil && len(list) == 1 && list[0].Devices[0].Channel.Binding == "dev-markus" && list[0].Devices[0].State == "ok"
	})
}
