// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/example"
)

// The adapter docs/adapters.md is built on, under the gateway itself: what
// platform/adaptertest cannot see, as the core's own vocabulary, and what the guide says
// an agent gets to see.

// newExample runs the gateway on the example, with an agent.
func newExample(t *testing.T, password platform.Secret) (*fakePlatform, *example.Bus) {
	t.Helper()
	dir := newCLI(t).envVars["HM_DATA_DIR"]
	noPhone := func(platform.Channel) error { return errors.New("the example has no phones") }
	s, err := openStore(t.Context(), dir, peopleOf{adapter: example.Name, check: noPhone})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.store.Close() })
	if err := attachSigner(t.Context(), s, keyPath(dir, ""), true); err != nil {
		t.Fatal(err)
	}
	s.cfg = Config{Mode: "container", MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org",
		UIProxy: uiProxy, ApprovalTimeout: 2 * time.Minute, ApprovalWait: agentWait}
	resident, err := s.persons.EnsureSignIn(t.Context(), example.Resident, people.SightingSignIn)
	if err == nil {
		err = s.approvers.Put(t.Context(), approval.Approver{UserID: resident, UI: true}, localAdmin)
	}
	if err != nil {
		t.Fatal(err)
	}
	bus := example.NewBus("open-the-bus")
	f := &fakePlatform{t: t, state: s, logs: &lockedBuffer{}, done: make(chan int, 1), approver: resident}
	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	if f.gateway, err = newCheckedGateway(ctx, s, example.New(bus, password, slog.New(slog.DiscardHandler)), jsonLogger(f.logs)); err != nil {
		cancel()
		t.Fatal(err)
	}
	go func() { f.done <- f.gateway.run(ctx) }()
	t.Cleanup(func() { cancel(); f.ended() })
	return f, bus
}

// reads returns what get_state tells the agent of the device id.
func (f *fakePlatform) reads(id string) string {
	f.t.Helper()
	res, err := f.agent.CallTool(f.t.Context(), &sdk.CallToolParams{Name: "get_state", Arguments: map[string]any{"entity_id": id}})
	if err != nil {
		f.t.Fatal(err)
	}
	out, _ := json.Marshal(res.StructuredContent)
	return string(out)
}

func TestTheExampleUnderTheGateway(t *testing.T) {
	f, bus := newExample(t, "open-the-bus")
	f.admit()
	waitUntil(t, func() bool { return f.gateway.catalog.Ready() && f.gateway.householdTimeZone() != "" })

	if got := f.asks(example.Lamp, "turn_on"); !strings.Contains(got, `"executed"`) {
		t.Errorf("turn_on: %s", got)
	}
	waitUntil(t, func() bool {
		return f.reads(example.Lamp) == `{"attributes":{"brightness":100,"color_modes":["brightness"]},"entity_id":"dimmer-0001","state":"on"}`
	})
	if got, want := f.reads(example.Thermo), `{"attributes":{"class":"temperature","unit":"°C"},"entity_id":"thermo-0001","state":"21.5"}`; got != want {
		t.Errorf("the thermometer: %s, want %s", got, want)
	}

	// Out of reach: an agent sees no old value, and a command still goes to the adapter.
	bus.SetReachable(example.Lamp, false)
	waitUntil(t, func() bool {
		return f.reads(example.Lamp) == `{"attributes":{"color_modes":["brightness"]},"entity_id":"dimmer-0001","state":"unavailable"}`
	})
	if got := f.asks(example.Lamp, "turn_on"); !strings.Contains(got, `"failed"`) {
		t.Errorf("turn_on out of reach: %s", got)
	}
	if log := f.logs.String(); !strings.Contains(log, `"outcome":"refused_by_platform"`) {
		t.Errorf("log: %s", log)
	}
}

func TestTheExampleWithAWrongPasswordEndsTheGateway(t *testing.T) {
	f, _ := newExample(t, "wrong")
	if code := f.ended(); code == 0 {
		t.Error("the gateway ended without a failure")
	}
	if !strings.Contains(f.logs.String(), "the platform refused the gateway's credentials") {
		t.Errorf("log: %s", f.logs)
	}
}
