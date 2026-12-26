// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"cmp"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"io/fs"
	"log/slog"
	"maps"
	"math"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/spec"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/spec/ratelimit"
)

const (
	household       = "household:hm-0123456789ab"
	testResource    = "https://hm.test/mcp"
	testMetadataURL = "https://hm.test/.well-known/oauth-protected-resource/mcp"
)

var admin = audit.Actor{Kind: audit.ActorUser, ID: "user-1"}

type fakeCatalog struct {
	mu      sync.Mutex
	devices map[string]haDevice
	areas   []catalog.Area
	ready   bool
	behind  bool
	// afterLookup runs once after the next Lookup (onNextLookup).
	afterLookup func()
}

// Lookup returns the device as the catalog would hold it: its state of Home Assistant
// as the adapter maps it, checked by the platform.
func (f *fakeCatalog) Lookup(id string) (catalog.Device, bool) {
	f.mu.Lock()
	d, ok := f.devices[id]
	after := f.afterLookup
	f.afterLookup = nil
	f.mu.Unlock()
	if after != nil {
		defer after()
	}
	if !ok {
		return catalog.Device{}, false
	}
	return d.device(), true
}

// onNextLookup runs fn once, right after the next Lookup: as if the catalog changed between
// the lookup and what follows.
func (f *fakeCatalog) onNextLookup(fn func()) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.afterLookup = fn
}

// resource returns the device id as the test gave it, and whether there is one.
func (f *fakeCatalog) resource(id string) (haDevice, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	d, ok := f.devices[id]
	return d, ok
}

// raw returns the device id as the test gave it.
func (f *fakeCatalog) raw(id string) haDevice {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.devices[id]
}

// Room is the first area that is no floor of the areas.
func (f *fakeCatalog) Room(areas []string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	for _, a := range areas {
		if !slices.ContainsFunc(f.areas, func(x catalog.Area) bool { return x.ID == a && x.Floor }) {
			return a
		}
	}
	return ""
}

func (f *fakeCatalog) All() []catalog.Device {
	f.mu.Lock()
	ids := slices.Sorted(maps.Keys(f.devices))
	f.mu.Unlock()
	var out []catalog.Device
	for _, id := range ids {
		if d, ok := f.Lookup(id); ok {
			out = append(out, d)
		}
	}
	return out
}

func (f *fakeCatalog) Areas() []catalog.Area {
	f.mu.Lock()
	defer f.mu.Unlock()
	return slices.Clone(f.areas)
}

func (f *fakeCatalog) Ready() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready
}

func (f *fakeCatalog) setReady(ready bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready, f.behind = ready, false
}

// Readable: ready, or behind a registry change that is fetched (setBehind).
func (f *fakeCatalog) Readable() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.ready || f.behind
}

// setBehind makes the catalog readable but not ready, as while a registry change is
// fetched.
func (f *fakeCatalog) setBehind() {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.ready, f.behind = false, true
}

type fakeHA struct {
	mu        sync.Mutex
	connected bool
	err       error
	calls     []hass.ServiceCall
	// onCall runs before each call, outside the lock.
	onCall func()
}

func (f *fakeHA) CallService(_ context.Context, call hass.ServiceCall) error {
	f.mu.Lock()
	onCall := f.onCall
	f.mu.Unlock()
	if onCall != nil {
		onCall()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.err != nil {
		return f.err
	}
	f.calls = append(f.calls, call)
	return nil
}

func (f *fakeHA) Connected() bool {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.connected
}

func (f *fakeHA) set(fn func(*fakeHA)) {
	f.mu.Lock()
	defer f.mu.Unlock()
	fn(f)
}

// adapter is Home Assistant's executor (hass.Executor) on calls, with the catalog of the
// harness as its directory and the household's unit: the gateway's commands reach the
// fake Home Assistant as service calls, exactly as in the gateway (#238 step 3).
func (h *harness) adapter(calls hass.Caller) Executor {
	return hass.NewExecutor(hass.ExecutorConfig{Calls: calls, Resources: adapterDirectory{h}, TemperatureUnit: h.temperatureUnit})
}

// adapterDirectory is the directory as the adapter has it: the catalog's devices, with
// the identity a test set for the adapter alone (harness.identities).
type adapterDirectory struct{ h *harness }

func (a adapterDirectory) Resource(id string) (category, identity string, ok bool) {
	a.h.mu.Lock()
	identity, changed := a.h.identities[id]
	a.h.mu.Unlock()
	d, ok := a.h.catalog.resource(id)
	if !changed {
		identity = d.Identity
	}
	return d.Category, identity, ok
}

// Modes are the modes of action in the caps of the catalog's device, as the adapter has
// them.
func (a adapterDirectory) Modes(id, action string) []string {
	d, ok := a.h.catalog.resource(id)
	if !ok {
		return nil
	}
	return d.device().Caps[action].Modes
}

// setAdapterIdentity makes the adapter know id under identity from now on, while the
// catalog keeps what it had: another device under the same ID, as the adapter sees it
// before the core does.
func (h *harness) setAdapterIdentity(id, identity string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.identities == nil {
		h.identities = map[string]string{}
	}
	h.identities[id] = identity
}

func (f *fakeHA) recorded() []hass.ServiceCall {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]hass.ServiceCall(nil), f.calls...)
}

// fakeClock answers whether the clock is behind the audit log.
type fakeClock struct {
	mu     sync.Mutex
	behind bool
	err    error
}

func (f *fakeClock) ClockBehind(context.Context) (bool, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.behind, f.err
}

func (f *fakeClock) set(behind bool, err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.behind, f.err = behind, err
}

// fakeNow is a clock that moves only when told to.
type fakeNow struct {
	mu sync.Mutex
	t  time.Time
}

func (f *fakeNow) Now() time.Time {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.t
}

func (f *fakeNow) advance(d time.Duration) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.t = f.t.Add(d)
}

type harness struct {
	clock    *fakeClock
	now      *fakeNow // the gateway's clock
	dpopMode dpop.Mode
	proofs   *dpop.Verifier
	t        testing.TB
	url      string
	token    string
	agent    agent.Agent
	agents   *agent.Store
	ha       *fakeHA
	catalog  *fakeCatalog
	log      *audit.Log
	db       *sql.DB
	pdp      *pdp.PDP
	mandates *mandate.Store
	approver Approver
	decider  Decider // replaces pdp when set
	journal  *approval.Journal
	// journalOverride replaces journal in the gateway when set.
	journalOverride Journal
	intents         *intent.Store
	// intentsOverride replaces intents in the gateway when set.
	intentsOverride Intents
	logger          *slog.Logger
	approvalWait    time.Duration    // the gateway's ApprovalWait; zero: the default
	limiterNow      func() time.Time // the clock of the agent's hourly limit; nil: the real one
	gw              *Gateway         // the gateway serve started last

	mu   sync.Mutex
	tz   string
	self string // Home-Mandate's own Home Assistant user
	unit string // the household's temperature unit; empty: unknown
	// identities are the identities the adapter has for entities, where a test changed
	// them (setAdapterIdentity).
	identities map[string]string
}

func (h *harness) timeZone() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.tz
}

func (h *harness) temperatureUnit() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.unit
}

func (h *harness) serviceUser() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.self
}

// setHousehold sets what Home Assistant's configuration told: the time zone and
// Home-Mandate's own user.
func (h *harness) setHousehold(tz, self string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.tz, h.self = tz, self
}

// newHarness runs the gateway on real stores with the voice assistant mandate of
// the specification, edited by edit.
// testCallTimeout bounds calls and waits for a device's turn in the tests. A test holds a
// device with hang() for as long as it needs, also on a loaded machine, so the bound is
// generous; tests of the bound itself set their own short CallTimeout.
const testCallTimeout = time.Minute

func newHarness(t testing.TB, edit func(map[string]any)) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := audit.New(st.DB(), household)
	agents := agent.New(st.DB(), log)
	mandates := mandate.New(st.DB(), log, household, "urn:uuid:5b0c9f4e-8f1a-4c2e-9d3b-7a6e5f4d3c2b")

	a, err := agents.Register(ctx, "Voice assistant", admin)
	if err != nil {
		t.Fatal(err)
	}
	tokens, err := agents.IssueTokens(ctx, a.ClientID, testResource)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mandates.Put(ctx, mandateDoc(t, a.ClientID, edit), admin); err != nil {
		t.Fatal(err)
	}

	h := &harness{t: t, token: tokens.AccessToken, agent: a, agents: agents, log: log, db: st.DB(), mandates: mandates, tz: "Europe/Berlin", self: "hm-service-user", unit: "°C", clock: &fakeClock{}, now: &fakeNow{t: time.Now()},
		ha: &fakeHA{connected: true}, journal: approval.NewJournal(st.DB(), nil), intents: intent.New(st.DB(), nil),
		catalog: &fakeCatalog{ready: true, areas: []catalog.Area{{ID: "garden", Name: "Garden"}, {ID: "hallway", Name: "Hallway"}, {ID: "kitchen", Name: "Kitchen", FloorID: "floor:ground"}, {ID: "porch", Name: "Porch"},
			{ID: "floor:ground", Name: "Ground floor", Floor: true}},
			devices: map[string]haDevice{
				"light.kitchen":            {EntityID: "light.kitchen", Category: "light", Areas: []string{"kitchen", "floor:ground"}, State: "off", Attributes: map[string]any{"friendly_name": "Kitchen"}},
				"lock.front_door":          {EntityID: "lock.front_door", Category: "lock", Areas: []string{"hallway", "floor:ground"}, State: "locked"},
				"lock.back_door":           {EntityID: "lock.back_door", Category: "lock", Areas: []string{"garden"}, State: "locked"},
				"lock.garden_gate":         {EntityID: "lock.garden_gate", Category: "lock", Areas: []string{"garden"}, State: "locked"},
				"camera.porch":             {EntityID: "camera.porch", Category: "camera", Areas: []string{"porch"}, State: "idle", Attributes: map[string]any{"entity_picture": "/api/camera_proxy/camera.porch?token=secret"}},
				"alarm_control_panel.home": {EntityID: "alarm_control_panel.home", Category: "alarm", State: "armed_away"},
				"climate.living_room":      {EntityID: "climate.living_room", Category: "climate", State: "heat"},
				"number.wallbox":           {EntityID: "number.wallbox", Category: "other", State: "16"},
			}}}
	h.pdp = pdp.New(pdp.Config{Principal: household, Mandates: mandates, Catalog: h.catalog, TimeZone: h.timeZone})
	h.url = h.serve(log)
	return h
}

// serve starts a gateway on the harness with auditor and returns its URL.
func (h *harness) serve(auditor Auditor) string {
	var decider Decider = h.pdp
	if h.decider != nil {
		decider = h.decider
	}
	g := New(Config{Resource: testResource, ResourceMetadataURL: testMetadataURL, Agents: h.agents, PDP: decider, Approvals: h.approver, Journal: h.gatewayJournal(), Intents: h.gatewayIntents(), Keys: h.keys(), Catalog: h.catalog, HA: h.adapter(h.ha), Limiter: ratelimit.New(h.limiterNow), Audit: auditor, Version: "test", CallTimeout: testCallTimeout,
		TimeZone: h.timeZone, ServiceUser: h.serviceUser, TemperatureUnit: h.temperatureUnit, Now: h.now.Now, Logger: h.logger, ApprovalWait: h.approvalWait,
		DPoPMode: h.dpopMode})
	g.cfg.Clock = h.clock
	h.gw = g
	h.proofs = g.cfg.DPoP
	srv := httptest.NewServer(g.Handler())
	h.t.Cleanup(srv.Close)
	return srv.URL + Path
}

func (h *harness) gatewayIntents() Intents {
	if h.intentsOverride != nil {
		return h.intentsOverride
	}
	return h.intents
}

func (h *harness) gatewayJournal() Journal {
	if h.journalOverride != nil {
		return h.journalOverride
	}
	return h.journal
}

// issue returns a new access token of clientID for the test resource.
func (h *harness) issue(clientID string) string {
	h.t.Helper()
	p, err := h.agents.IssueTokens(context.Background(), clientID, testResource)
	if err != nil {
		h.t.Fatal(err)
	}
	return p.AccessToken
}

func mandateDoc(t testing.TB, clientID string, edit func(map[string]any)) []byte {
	t.Helper()
	data, err := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	_ = json.Unmarshal(data, &doc)
	doc["principal"] = household
	doc["agent"] = map[string]any{"client_id": clientID, "display_name": "Voice assistant"}
	if edit != nil {
		edit(doc)
	}
	out, _ := json.Marshal(doc)
	return out
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

func (h *harness) session() *sdk.ClientSession {
	h.t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil)
	s, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{
		Endpoint: h.url, HTTPClient: &http.Client{Transport: bearer{h.token}},
	}, nil)
	if err != nil {
		h.t.Fatalf("connect: %v", err)
	}
	h.t.Cleanup(func() { _ = s.Close() })
	return s
}

// call returns the structured output or the error text of a tool call.
func (h *harness) call(s *sdk.ClientSession, tool string, args map[string]any) (map[string]any, string) {
	h.t.Helper()
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return nil, "protocol: " + err.Error()
	}
	if res.IsError {
		var texts []string
		for _, c := range res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				texts = append(texts, tc.Text)
			}
		}
		return nil, strings.Join(texts, " ")
	}
	var out map[string]any
	data, _ := json.Marshal(res.StructuredContent)
	_ = json.Unmarshal(data, &out)
	return out, ""
}

func (h *harness) auditLog() string {
	h.t.Helper()
	var buf bytes.Buffer
	if err := h.log.Export(context.Background(), &buf); err != nil {
		h.t.Fatal(err)
	}
	return buf.String()
}

func (h *harness) lastEntry() map[string]any {
	h.t.Helper()
	lines := strings.Split(strings.TrimSpace(h.auditLog()), "\n")
	var e map[string]any
	_ = json.Unmarshal([]byte(lines[len(lines)-1]), &e)
	return e
}

// entries are all entries of the audit log, decoded.
func (h *harness) entries() []map[string]any {
	h.t.Helper()
	var out []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(h.auditLog()), "\n") {
		var e map[string]any
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			h.t.Fatal(err)
		}
		out = append(out, e)
	}
	return out
}

func path(m map[string]any, keys ...string) any {
	var v any = m
	for _, k := range keys {
		mm, ok := v.(map[string]any)
		if !ok {
			return nil
		}
		v = mm[k]
	}
	return v
}

func mustJSON(v any) string {
	data, _ := json.Marshal(v)
	return string(data)
}

func TestAllowedActionIsExecutedAndLogged(t *testing.T) {
	h := newHarness(t, nil)
	out, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "" || out["status"] != "executed" {
		t.Fatalf("perform_action = %v, %q", out, errText)
	}
	calls := h.ha.recorded()
	if len(calls) != 1 || calls[0].Domain != "light" || calls[0].Service != "turn_on" || calls[0].EntityID != "light.kitchen" {
		t.Errorf("HA calls = %+v", calls)
	}
	e := h.lastEntry()
	if e["event"] != "decision" || path(e, "result", "status") != "executed" || path(e, "evaluation", "decision") != "allow" ||
		path(e, "request", "resource", "category") != "light" || path(e, "request", "timezone") != "Europe/Berlin" ||
		path(e, "agent", "client_id") != h.agent.ClientID || path(e, "mandate", "id") != "m-voice-assistant" {
		t.Errorf("audit entry = %v", e)
	}
	if strings.Contains(h.auditLog(), h.token) {
		t.Error("token in the audit log")
	}
	if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
		t.Errorf("audit log = %+v, %v", r, err)
	}
}

func TestAskIsRefusedUntilApprovalsExist(t *testing.T) {
	h := newHarness(t, nil)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "lock.front_door", "action": "unlock"})
	if !strings.HasPrefix(errText, "approval_required") || len(h.ha.recorded()) != 0 {
		t.Errorf("unlock: %q, HA calls %d", errText, len(h.ha.recorded()))
	}
	e := h.lastEntry()
	if path(e, "result", "denied_by") != "approval" || path(e, "evaluation", "decision") != "ask" || path(e, "evaluation", "approval_timeout") != "PT2M" {
		t.Errorf("audit entry = %v", e)
	}
}

func TestDeniedActionOnAReadableDevice(t *testing.T) {
	h := newHarness(t, nil)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "alarm_control_panel.home", "action": "disarm"})
	if errText != "denied: rule" || len(h.ha.recorded()) != 0 {
		t.Errorf("disarm: %q", errText)
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "mandate" || path(e, "evaluation", "rule_id") != "r-no-alarm" {
		t.Errorf("audit entry = %v", e)
	}
}

// TESTING.md section 4: an entity outside the mandate gets the same answer as one that
// does not exist; E2E scenario 5: the camera is not listed.
func TestUnreadableDevicesDoNotExistForTheAgent(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	_, camera := h.call(s, "get_state", map[string]any{"entity_id": "camera.porch"})
	_, missing := h.call(s, "get_state", map[string]any{"entity_id": "camera.nowhere"})
	if camera != "not_found" || missing != camera {
		t.Errorf("camera %q, missing %q; want identical not_found", camera, missing)
	}
	_, cameraAction := h.call(s, "perform_action", map[string]any{"entity_id": "camera.porch", "action": "snapshot"})
	_, missingAction := h.call(s, "perform_action", map[string]any{"entity_id": "camera.nowhere", "action": "snapshot"})
	if cameraAction != "not_found" || missingAction != cameraAction {
		t.Errorf("actions: camera %q, missing %q", cameraAction, missingAction)
	}
	out, errText := h.call(s, "list_devices", nil)
	if errText != "" {
		t.Fatal(errText)
	}
	if listed := mustJSON(out); strings.Contains(listed, "camera") || !strings.Contains(listed, "light.kitchen") {
		t.Errorf("list_devices = %s", listed)
	}
}

func TestGetStateHidesTokenAttributes(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"}}
	})
	out, errText := h.call(h.session(), "get_state", map[string]any{"entity_id": "camera.porch"})
	if errText != "" || out["state"] != "idle" {
		t.Fatalf("get_state = %v, %q", out, errText)
	}
	if s := mustJSON(out); strings.Contains(s, "token=secret") || strings.Contains(s, "entity_picture") {
		t.Errorf("attributes leak the camera token: %s", s)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "executed" || path(e, "request", "action") != "read" {
		t.Errorf("audit entry = %v", e)
	}
}

func TestListMyPermissions(t *testing.T) {
	h := newHarness(t, nil)
	out, errText := h.call(h.session(), "list_my_permissions", nil)
	if errText != "" {
		t.Fatal(errText)
	}
	got := permissionsByDevice(out)
	if got["light.kitchen"]["turn_on"] != "allow" || got["lock.front_door"]["unlock"] != "ask" || got["lock.front_door"]["read"] != "allow" {
		t.Errorf("permissions = %v", got)
	}
	if _, ok := got["camera.porch"]; ok {
		t.Error("camera listed in permissions")
	}
	if _, ok := got["alarm_control_panel.home"]["disarm"]; ok {
		t.Error("denied action listed")
	}
}

func TestRateLimit(t *testing.T) {
	h := newHarness(t, func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 2} })
	s := h.session()
	for i := range 2 {
		if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "" {
			t.Fatalf("request %d: %q", i+1, errText)
		}
	}
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "rate_limited" {
		t.Errorf("request 3: %q, want rate_limited", errText)
	}
	if n := len(h.ha.recorded()); n != 2 {
		t.Errorf("HA calls = %d", n)
	}
	if e := h.lastEntry(); path(e, "result", "denied_by") != "rate_limit" || e["evaluation"] != nil {
		t.Errorf("audit entry = %v", e)
	}
}

// E2E scenario 12, unit level: without Home Assistant every request is refused and
// logged; nothing is queued.
func TestUnavailableHomeAssistant(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	h.ha.set(func(f *fakeHA) { f.connected = false })
	calls := map[string]map[string]any{
		"perform_action":      {"entity_id": "light.kitchen", "action": "turn_on"},
		"get_state":           {"entity_id": "light.kitchen"},
		"list_devices":        nil,
		"list_my_permissions": nil,
	}
	for tool, args := range calls {
		if _, errText := h.call(s, tool, args); errText != "unavailable" {
			t.Errorf("%s: %q, want unavailable", tool, errText)
		}
	}
	if !strings.Contains(h.auditLog(), `"error":"ha_unavailable"`) {
		t.Error("refusal not logged")
	}
	h.ha.set(func(f *fakeHA) { f.connected = true })
	if len(h.ha.recorded()) != 0 {
		t.Error("a refused request was executed later")
	}
}

func TestCatalogNotLoadedOrTimeZoneUnknown(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	h.catalog.setReady(false)
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "unavailable" {
		t.Errorf("catalog not ready: %q", errText)
	}
	h.catalog.setReady(true)
	for _, tc := range []struct{ tz, self, code string }{
		{"", "hm-service-user", "timezone_unknown"},
		{"Europe/Berlin", "", "service_user_unknown"},
	} {
		h.setHousehold(tc.tz, tc.self)
		// Lists too: time windows would be evaluated in the host's zone.
		for tool, args := range map[string]map[string]any{
			"perform_action":      {"entity_id": "light.kitchen", "action": "turn_on"},
			"get_state":           {"entity_id": "light.kitchen"},
			"list_devices":        nil,
			"list_my_permissions": nil,
		} {
			if _, errText := h.call(s, tool, args); errText != "unavailable" {
				t.Errorf("%s unknown, %s: %q", tc.code, tool, errText)
			}
		}
		if e := h.lastEntry(); path(e, "result", "error") != tc.code {
			t.Errorf("audit entry = %v", e)
		}
	}
	if len(h.ha.recorded()) != 0 {
		t.Error("executed without the household's configuration")
	}
}

func TestExecutionFailures(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	for code, err := range map[string]error{
		"ha_unavailable": hass.ErrDisconnected,
		"ha_error":       &hass.CommandError{Code: "home_assistant_error", Message: "secret detail"},
	} {
		h.ha.set(func(f *fakeHA) { f.err = err })
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_off"})
		if errText != "failed" {
			t.Errorf("%s: %q, want failed without details", code, errText)
		}
		if e := h.lastEntry(); path(e, "result", "error") != code {
			t.Errorf("%s: audit entry = %v", code, e)
		}
	}
}

func TestParametersAreChecked(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-all", "resource": map[string]any{"any": true}, "actions": []any{"read", "set", "set_temperature", "set_mode", "arm", "snapshot"},
				"decision": "allow", "allow_critical": true},
		}
	})
	s := h.session()
	tests := []struct {
		args map[string]any
		want string
	}{
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 40}}, ""},
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 150}}, "invalid_params: brightness must be an integer between 0 and 100 (percent)"},
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 40.5}}, "invalid_params: brightness must be an integer between 0 and 100 (percent)"},
		// Read by the exact value the agent sent, not as floating point (SPEC-v0 section 4.5).
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": json.Number("50.00000000000000000001")}}, "invalid_params: brightness must be an integer between 0 and 100 (percent)"},
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": json.Number("2e1")}}, ""},
		// The names of Home Assistant are refused with the new ones (S4-F1).
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness_pct": 40}},
			"invalid_params: brightness_pct is no parameter of light.set; use brightness (percent, 0 to 100)"},
		{map[string]any{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"entity_id": "lock.front_door"}}, "invalid_params"},
		{map[string]any{"entity_id": "light.kitchen", "action": "set"}, "invalid_params"},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_temperature"}, "invalid_params"},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_mode", "params": map[string]any{"mode": "sauna"}}, "invalid_params"},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_temperature", "params": map[string]any{"temperature": 2150}}, ""},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_temperature", "params": map[string]any{"temperature": 21.5}},
			"invalid_params: temperature is in hundredths of a degree Celsius: 21.5 °C is 2150"},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_mode", "params": map[string]any{"mode": "auto"}}, ""},
		{map[string]any{"entity_id": "climate.living_room", "action": "set_mode", "params": map[string]any{"hvac_mode": "heat_cool"}},
			"invalid_params: hvac_mode is no parameter of climate.set_mode; use mode (heat_cool is auto)"},
		{map[string]any{"entity_id": "alarm_control_panel.home", "action": "arm", "params": map[string]any{"mode": "night"}}, ""},
		{map[string]any{"entity_id": "camera.porch", "action": "snapshot"}, "not_supported"},
		{map[string]any{"entity_id": "number.wallbox", "action": "set"}, "not_supported"},
	}
	for _, tt := range tests {
		_, errText := h.call(s, "perform_action", tt.args)
		if tt.want == "" && errText != "" || tt.want != "" && !strings.HasPrefix(errText, tt.want) {
			t.Errorf("%v: %q, want %q", tt.args, errText, tt.want)
		}
	}
	calls := h.ha.recorded()
	if len(calls) != 5 || calls[0].Data["brightness_pct"] != 40 || calls[1].Data["brightness_pct"] != 20 ||
		calls[2].Data["temperature"] != 21.5 || calls[3].Data["hvac_mode"] != "auto" || calls[4].Service != "alarm_arm_night" {
		t.Errorf("HA calls = %+v", calls)
	}
	// The mode is evaluated and logged as the agent gave it; Home Assistant got its own
	// (auto: the thermostat reports no modes).
	entries := h.entries()
	var logged []any
	for _, e := range entries {
		if path(e, "request", "action") == "set_mode" && path(e, "result", "status") == "executed" {
			logged = append(logged, path(e, "request", "parameters", "mode"))
		}
	}
	if len(logged) != 1 || logged[0] != "auto" {
		t.Errorf("logged modes = %v", logged)
	}
}

// TESTING.md section 4, MCP interface.
func TestMalformedToolCalls(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	tests := []struct {
		tool string
		args map[string]any
	}{
		{"unlock_everything", nil},
		{"get_state", map[string]any{}},
		{"get_state", map[string]any{"entity_id": 42}},
		{"get_state", map[string]any{"entity_id": "light.kitchen", "extra": true}},
		{"get_state", map[string]any{"entity_id": "LIGHT.Kitchen"}},
		{"get_state", map[string]any{"entity_id": "light.kitchen; lock.front_door"}},
		{"get_state", map[string]any{"entity_id": strings.Repeat("a", 300) + ".x"}},
		{"perform_action", map[string]any{"entity_id": "light.kitchen"}},
		{"perform_action", map[string]any{"entity_id": "light.kitchen", "action": "read"}},
		{"perform_action", map[string]any{"entity_id": "light.kitchen", "action": "TurnOn"}},
		{"perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "params": "x"}},
		{"create_mandate", map[string]any{"rules": []any{}}},
		{"revoke_agent", map[string]any{"client_id": "x"}},
	}
	for _, tt := range tests {
		out, errText := h.call(s, tt.tool, tt.args)
		if errText == "" {
			t.Errorf("%s %v succeeded: %v", tt.tool, tt.args, out)
		}
		if strings.Contains(errText, "goroutine") || strings.Contains(errText, ".go:") || strings.Contains(errText, "sql") {
			t.Errorf("%s: internal details in %q", tt.tool, errText)
		}
	}
	if len(h.ha.recorded()) != 0 {
		t.Error("a malformed call reached Home Assistant")
	}
}

// The six tools; none of them answers an approval request (SPEC-v0 section 11.1 item 4):
// approval_status only reads, approval_cancel only withdraws.
func TestOnlyTheSixToolsExist(t *testing.T) {
	h := newHarness(t, nil)
	res, err := h.session().ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	var names []string
	for _, tool := range res.Tools {
		names = append(names, tool.Name)
	}
	if strings.Join(names, ",") != "approval_cancel,approval_status,get_state,list_devices,list_my_permissions,perform_action" {
		t.Errorf("tools = %v", names)
	}
}

func TestAuthentication(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`
	for name, header := range map[string]string{
		"no token":     "",
		"wrong scheme": "Basic " + h.token,
		"unknown":      "Bearer hma_" + strings.Repeat("A", 43),
		"garbage":      "Bearer x",
	} {
		req, _ := http.NewRequest(http.MethodPost, h.url, strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if header != "" {
			req.Header.Set("Authorization", header)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusUnauthorized {
			t.Errorf("%s: status %d, want 401", name, resp.StatusCode)
		}
	}
	// Revocation takes effect for the next request.
	s := h.session()
	if err := h.agents.Revoke(context.Background(), h.agent.ClientID, admin); err != nil {
		t.Fatal(err)
	}
	if _, errText := h.call(s, "list_devices", nil); errText == "" {
		t.Error("revoked agent still served")
	}
}

// An agent whose mandate is revoked stays admitted and hears why it is refused, for every
// device alike, so the answer tells it nothing about the devices (#123).
func TestRevokedMandateIsNamedToTheAgent(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	if err := h.mandates.Revoke(context.Background(), "m-voice-assistant", admin); err != nil {
		t.Fatal(err)
	}
	const want = "denied: revoked: a human has to store a new mandate"
	for _, c := range []struct {
		tool string
		args map[string]any
	}{
		{"perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}},
		{"perform_action", map[string]any{"entity_id": "light.nowhere", "action": "turn_on"}},
		{"perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on", "params": map[string]any{"bogus": 1}}},
		{"perform_action", map[string]any{"entity_id": "light.nowhere", "action": "turn_on", "params": map[string]any{"bogus": 1}}},
		{"get_state", map[string]any{"entity_id": "light.kitchen"}},
	} {
		if _, errText := h.call(s, c.tool, c.args); errText != want {
			t.Errorf("%s %v = %q, want %q", c.tool, c.args, errText, want)
		}
	}
}

func TestOversizedRequestIsRejected(t *testing.T) {
	h := newHarness(t, nil)
	body := `{"jsonrpc":"2.0","id":1,"method":"tools/call","params":{"name":"get_state","arguments":{"entity_id":"` + strings.Repeat("a", 100000) + `"}}}`
	req, _ := http.NewRequest(http.MethodPost, h.url, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+h.token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode < 400 {
		t.Errorf("status %d for an oversized request", resp.StatusCode)
	}
}

func TestMissingMandateIsNotFound(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	other, err := h.agents.Register(ctx, "No mandate", admin)
	if err != nil {
		t.Fatal(err)
	}
	h.token = h.issue(other.ClientID)
	_, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"})
	if errText != "not_found" {
		t.Errorf("agent without mandate: %q", errText)
	}
	if e := h.lastEntry(); path(e, "evaluation", "reason") != "no_mandate" || e["mandate"] != nil {
		t.Errorf("audit entry = %v", e)
	}
}

// failingAuditor cannot write anything.
type failingAuditor struct{}

func (failingAuditor) Append(context.Context, audit.Entry) (int64, error) {
	return 0, errors.New("disk full")
}
func (failingAuditor) Recordable(context.Context, audit.Entry) error {
	return errors.New("disk full")
}

func TestNothingIsExecutedOrReadWithoutAnAuditEntry(t *testing.T) {
	h := newHarness(t, nil)
	h.url = h.serve(failingAuditor{})
	s := h.session()
	if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "unavailable" {
		t.Errorf("perform_action: %q, want unavailable", errText)
	}
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "unavailable" {
		t.Errorf("get_state: %q, want unavailable", errText)
	}
	if len(h.ha.recorded()) != 0 {
		t.Error("Home Assistant was called without an audit entry")
	}
}

func TestFailedActionLeavesOnlyAFailedEntry(t *testing.T) {
	h := newHarness(t, nil)
	h.ha.set(func(f *fakeHA) { f.err = hass.ErrDisconnected })
	if _, errText := h.call(h.session(), "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "failed" {
		t.Fatalf("perform_action: %q", errText)
	}
	log := h.auditLog()
	if strings.Contains(log, `"status":"executed"`) || !strings.Contains(log, `"error":"ha_unavailable"`) {
		t.Errorf("audit log:\n%s", log)
	}
}

// SECURITY.md: an agent never learns of a device it may not read. Neither list mentions
// it, and every refusal on it is the answer for a device that does not exist. What the
// mandate allows on it stays possible for an agent that knows the ID.
func TestUnreadableDevicesAreNeitherListedNorMentioned(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-no-kitchen-read", "resource": map[string]any{"entity_id": "light.kitchen"}, "actions": []any{"read"}, "decision": "deny"},
			map[string]any{"id": "r-kitchen-on", "resource": map[string]any{"entity_id": "light.kitchen"}, "actions": []any{"turn_on"}, "decision": "allow"},
			map[string]any{"id": "r-kitchen-off", "resource": map[string]any{"entity_id": "light.kitchen"}, "actions": []any{"turn_off"}, "decision": "ask"},
			map[string]any{"id": "r-no-camera-read", "resource": map[string]any{"category": "camera"}, "actions": []any{"read"}, "decision": "deny"},
			map[string]any{"id": "r-camera", "resource": map[string]any{"category": "camera"}, "actions": []any{"snapshot"}, "decision": "ask"},
		}
	})
	h.approver = &fakeApprover{result: approval.Result{Outcome: approval.OutcomeApproved, By: approverID, At: answeredAt}}
	h.url = h.serve(h.log)
	s := h.session()
	for _, tool := range []string{"list_devices", "list_my_permissions"} {
		out, errText := h.call(s, tool, nil)
		if errText != "" {
			t.Fatal(errText)
		}
		if listed := mustJSON(out); strings.Contains(listed, "light.kitchen") || strings.Contains(listed, "camera.porch") ||
			!strings.Contains(listed, "lock.front_door") {
			t.Errorf("%s = %s", tool, listed)
		}
	}
	for _, args := range []map[string]any{
		{"entity_id": "light.kitchen", "action": "turn_off"}, // ask: nobody is asked
		{"entity_id": "light.kitchen", "action": "set", "params": map[string]any{"brightness": 10}},
		{"entity_id": "camera.porch", "action": "snapshot"},
	} {
		_, unreadable := h.call(s, "perform_action", args)
		missing := maps.Clone(args)
		missing["entity_id"] = "light.nowhere"
		if _, absent := h.call(s, "perform_action", missing); unreadable != "not_found" || absent != unreadable {
			t.Errorf("%v: %q, for a missing device %q", args, unreadable, absent)
		}
	}
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "not_found" {
		t.Errorf("get_state = %q", errText)
	}
	if len(h.approver.(*fakeApprover).requests()) != 0 {
		t.Error("an approver was asked about an unreadable device")
	}
	if out, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "" || out["status"] != "executed" {
		t.Errorf("allowed action on an unreadable device = %v, %q", out, errText)
	}
}

func TestAskReadIsNotListedAndAskOnUnreadableIsNotFound(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-lock-read", "resource": map[string]any{"category": "lock"}, "actions": []any{"read"}, "decision": "ask"},
			map[string]any{"id": "r-no-camera-read", "resource": map[string]any{"category": "camera"}, "actions": []any{"read"}, "decision": "deny"},
			map[string]any{"id": "r-camera", "resource": map[string]any{"category": "camera"}, "actions": []any{"snapshot"}, "decision": "ask"},
		}
	})
	s := h.session()
	out, errText := h.call(s, "list_devices", nil)
	if errText != "" {
		t.Fatal(errText)
	}
	if listed := mustJSON(out); strings.Contains(listed, "lock.front_door") || strings.Contains(listed, "camera.porch") || !strings.Contains(listed, "light.kitchen") {
		t.Errorf("list_devices = %s", listed)
	}
	// No approval service in this harness: refused, nobody asked (issue #46 asks a human).
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "lock.front_door"}); !strings.HasPrefix(errText, "approval_required") {
		t.Errorf("get_state on ask-read lock: %q", errText)
	}
	// The camera may not be read; asking to snapshot it must not reveal that it exists.
	_, camera := h.call(s, "perform_action", map[string]any{"entity_id": "camera.porch", "action": "snapshot"})
	_, missing := h.call(s, "perform_action", map[string]any{"entity_id": "camera.nowhere", "action": "snapshot"})
	if camera != "not_found" || missing != camera {
		t.Errorf("ask on an unreadable camera: %q, missing %q", camera, missing)
	}
}

func TestRateLimitRefusalsAreLoggedOncePerInterval(t *testing.T) {
	h := newHarness(t, func(d map[string]any) { d["limits"] = map[string]any{"max_actions_per_hour": 1} })
	s := h.session()
	for range 5 {
		h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"})
	}
	if n := strings.Count(h.auditLog(), `"denied_by":"rate_limit"`); n != 1 {
		t.Errorf("%d rate-limit entries for 4 refusals within a minute, want 1", n)
	}
	if _, errText := h.call(s, "list_devices", nil); errText != "rate_limited" {
		t.Errorf("list_devices beyond the limit: %q", errText)
	}
}

func TestAgentsWithoutMandateAreRateLimited(t *testing.T) {
	h := newHarness(t, nil)
	ctx := context.Background()
	other, err := h.agents.Register(ctx, "No mandate", admin)
	if err != nil {
		t.Fatal(err)
	}
	h.token = h.issue(other.ClientID)
	s := h.session()
	last := ""
	for range noMandateLimit + 1 {
		_, last = h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"})
	}
	if last != "rate_limited" {
		t.Errorf("request %d without a mandate: %q, want rate_limited", noMandateLimit+1, last)
	}
}

// The UI offers per category exactly the actions of the vocabulary the PEP enforces.
func TestActionsOfTheVocabulary(t *testing.T) {
	if got := Actions("light"); !slices.Equal(got, []string{"read", "set", "turn_off", "turn_on"}) {
		t.Errorf("Actions(light) = %v", got)
	}
	if got := Actions("lock"); !slices.Equal(got, []string{"lock", "open", "read", "unlock"}) {
		t.Errorf("Actions(lock) = %v", got)
	}
	if got := Actions("paperless:document"); len(got) != 0 {
		t.Errorf("unknown category = %v", got)
	}
}

// While the household's temperature unit is unknown (Home Assistant's configuration not
// read yet, or no unit in it), a temperature cannot be checked: the gateway is not ready,
// which is not the agent's fault, so the answer is unavailable, never invalid_params, and
// a value in °F can never pass a limit meant in °C (#42, #44).
func TestUnknownTemperatureUnitIsUnavailable(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"},
				"decision": "allow", "constraints": map[string]any{"temperature": map[string]any{"min": 1600, "max": 2300}}},
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		}
	})
	h.setUnit("")
	s := h.session()
	_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
		"params": map[string]any{"temperature": 2000}})
	if errText != "unavailable" {
		t.Fatalf("20 with an unknown unit: %q, want unavailable", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("HA calls = %+v, want none", calls)
	}
	if e := h.lastEntry(); path(e, "result", "status") != "failed" || path(e, "result", "error") != "temperature_unit_unknown" || e["evaluation"] != nil {
		t.Errorf("audit entry = %v", e)
	}
}

func (h *harness) setUnit(unit string) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.unit = unit
}

func (h *harness) addDevice(d haDevice) {
	h.catalog.mu.Lock()
	defer h.catalog.mu.Unlock()
	h.catalog.devices[d.EntityID] = d
}

// A value that the unit of the vocabulary cannot express is refused before the decision,
// also under a rule without a limit (SPEC-v0 section 4.5, #44): with the reason for a
// device the agent may read, as not_found for any other. A whole number of steps is
// accepted, and its value in Home Assistant's unit is what Home Assistant receives.
func TestParameterValuesTheUnitCannotExpress(t *testing.T) {
	const volumeRule = "invalid_params: volume is in percent: a level of 0.33 is 33"
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-hidden", "resource": map[string]any{"entity_id": "media_player.bedroom"}, "actions": []any{"read"}, "decision": "deny"},
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
			map[string]any{"id": "r-media", "resource": map[string]any{"category": "media"}, "actions": []any{"set_volume"}, "decision": "allow"},
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"}, "decision": "allow"},
		}
	})
	h.addDevice(haDevice{EntityID: "media_player.kitchen", Category: "media", State: "playing"})
	h.addDevice(haDevice{EntityID: "media_player.bedroom", Category: "media", State: "idle"})
	s := h.session()
	tests := []struct {
		name     string
		entity   string
		params   map[string]any
		unit     string
		wantErr  string  // exact error text; empty: executed
		wantSent float64 // the value Home Assistant receives when executed
		unknown  bool    // the device does not exist: denied by the mandate as always
	}{
		{name: "a level, readable", entity: "media_player.kitchen", params: map[string]any{"volume": 0.335}, wantErr: volumeRule},
		{name: "a level, not readable", entity: "media_player.bedroom", params: map[string]any{"volume": 0.335}, wantErr: "not_found"},
		{name: "a level, missing device", entity: "media_player.nowhere", params: map[string]any{"volume": 0.335}, wantErr: "not_found", unknown: true},
		{name: "a percent", entity: "media_player.kitchen", params: map[string]any{"volume": 29}, wantSent: 0.29},
		{name: "full volume", entity: "media_player.kitchen", params: map[string]any{"volume": 100}, wantSent: 1.0},
		{name: "silence", entity: "media_player.kitchen", params: map[string]any{"volume": 0}, wantSent: 0.0},
		{name: "temperature finer than the unit", entity: "climate.living_room", params: map[string]any{"temperature": 2155.5},
			wantErr: "invalid_params: temperature is in hundredths of a degree Celsius: 21.5 °C is 2150"},
		// Spec #21 part B: executed in the household's unit, evaluated as temperature_f.
		{name: "temperature in a Fahrenheit household", entity: "climate.living_room", params: map[string]any{"temperature_f": 7000}, unit: "°F", wantSent: 70.0},
		{name: "Fahrenheit above the Celsius range", entity: "climate.living_room", params: map[string]any{"temperature_f": 10100}, unit: "°F", wantSent: 101.0},
		{name: "Fahrenheit finer than the unit", entity: "climate.living_room", params: map[string]any{"temperature_f": 7000.5}, unit: "°F",
			wantErr: "invalid_params: temperature_f is in hundredths of a degree Fahrenheit: 70.5 °F is 7050"},
		{name: "Celsius in a Fahrenheit household", entity: "climate.living_room", params: map[string]any{"temperature": 2100}, unit: "°F",
			wantErr: "invalid_params: temperature is in hundredths of a degree Celsius, and this household uses °F: use temperature_f"},
		{name: "temperature in °C", entity: "climate.living_room", params: map[string]any{"temperature": 2150}, wantSent: 21.5},
		{name: "hundredths in °C", entity: "climate.living_room", params: map[string]any{"temperature": 1999}, wantSent: 19.99},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			h.setUnit(cmp.Or(tt.unit, "°C"))
			action := "set_volume"
			if strings.HasPrefix(tt.entity, "climate.") {
				action = "set_temperature"
			}
			before := len(h.ha.recorded())
			_, errText := h.call(s, "perform_action", map[string]any{"entity_id": tt.entity, "action": action, "params": tt.params})
			if errText != tt.wantErr {
				t.Fatalf("perform_action = %q, want %q", errText, tt.wantErr)
			}
			calls := h.ha.recorded()[before:]
			e := h.lastEntry()
			if tt.wantErr != "" {
				if len(calls) != 0 {
					t.Errorf("HA calls = %+v, want none", calls)
				}
				refused := path(e, "result", "status") == "failed" && path(e, "result", "error") == "invalid_params" && e["evaluation"] == nil
				if tt.unknown {
					refused = path(e, "result", "denied_by") == "mandate" && path(e, "evaluation", "reason") == "unknown_resource"
				}
				if !refused {
					t.Errorf("audit entry = %v", e)
				}
				return
			}
			if len(calls) != 1 {
				t.Fatalf("HA calls = %+v", calls)
			}
			for name, value := range calls[0].Data {
				if v, _ := value.(float64); math.Float64bits(v) != math.Float64bits(tt.wantSent) {
					t.Errorf("sent %s = %v, want %v", name, value, tt.wantSent)
				}
			}
			if path(e, "result", "status") != "executed" {
				t.Errorf("audit entry = %v", e)
			}
		})
	}
	if r, err := h.log.Verify(context.Background()); err != nil || !r.Valid {
		t.Errorf("audit log = %+v, %v", r, err)
	}
}

// A limit on the volume admits a whole percent within it; the evaluated percent is in the
// audit log and goes to Home Assistant as its level.
func TestConstraintsLimitTheVolume(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-media", "resource": map[string]any{"category": "media"}, "actions": []any{"set_volume"},
				"decision": "allow", "constraints": map[string]any{"volume": map[string]any{"max": 50}}},
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		}
	})
	h.addDevice(haDevice{EntityID: "media_player.kitchen", Category: "media", State: "playing"})
	s := h.session()
	set := func(value float64) string {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "media_player.kitchen", "action": "set_volume",
			"params": map[string]any{"volume": value}})
		return errText
	}
	if errText := set(33); errText != "" {
		t.Fatalf("33 within the limit: %q", errText)
	}
	if e := h.lastEntry(); path(e, "request", "parameters", "volume") != float64(33) || path(e, "evaluation", "rule_id") != "r-media" {
		t.Errorf("audit entry = %v", e)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Data["volume_level"] != 0.33 {
		t.Errorf("HA calls = %+v", calls)
	}
	if errText := set(60); !strings.HasPrefix(errText, "denied") {
		t.Errorf("60 above the limit: %q, want denied", errText)
	}
}

// A constraint of the mandate limits what the agent may set; the evaluated value is the
// one in the audit log and the one sent to Home Assistant (SPEC-v0 section 4.5).
func TestConstraintsLimitParameters(t *testing.T) {
	h := newHarness(t, func(d map[string]any) {
		d["rules"] = []any{
			map[string]any{"id": "r-heating", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"},
				"decision": "allow", "constraints": map[string]any{"temperature": map[string]any{"min": 1600, "max": 2300}}},
			map[string]any{"id": "r-read", "resource": map[string]any{"any": true}, "actions": []any{"read"}, "decision": "allow"},
		}
	})
	s := h.session()
	set := func(value any) string {
		_, errText := h.call(s, "perform_action", map[string]any{"entity_id": "climate.living_room", "action": "set_temperature",
			"params": map[string]any{"temperature": value}})
		return errText
	}
	if errText := set(2150); errText != "" {
		t.Fatalf("21.5 degrees within the limits: %q", errText)
	}
	e := h.lastEntry()
	if path(e, "request", "parameters", "temperature") != float64(2150) || path(e, "evaluation", "rule_id") != "r-heating" {
		t.Errorf("audit entry = %v", e)
	}
	if calls := h.ha.recorded(); len(calls) != 1 || calls[0].Data["temperature"] != 21.5 {
		t.Errorf("HA calls = %+v", calls)
	}
	for _, value := range []any{2350, 1500} {
		if errText := set(value); !strings.HasPrefix(errText, "denied") {
			t.Errorf("%v degrees: %q, want denied", value, errText)
		}
		if e := h.lastEntry(); path(e, "evaluation", "reason") != "no_match" {
			t.Errorf("%v degrees: audit entry = %v", value, e)
		}
	}
	// Finer than the unit: refused with the reason, not denied (#44).
	if errText := set(2155.5); !strings.HasPrefix(errText, "invalid_params: temperature") {
		t.Errorf("21.555 degrees: %q, want invalid_params", errText)
	}
	if calls := h.ha.recorded(); len(calls) != 1 {
		t.Errorf("a denied value reached Home Assistant: %+v", calls)
	}
}

// SPEC-v0 section 11.4: while the clock is behind the newest audit entry nothing is
// decided; a failed check counts as behind.
func TestNothingIsDecidedWhileTheClockIsBehind(t *testing.T) {
	for name, tc := range map[string]struct {
		behind bool
		err    error
	}{"behind": {behind: true}, "check failed": {err: errors.New("database gone")}} {
		t.Run(name, func(t *testing.T) {
			h := newHarness(t, nil)
			h.clock.set(tc.behind, tc.err)
			s := h.session()
			if _, errText := h.call(s, "perform_action", map[string]any{"entity_id": "light.kitchen", "action": "turn_on"}); errText != "unavailable" {
				t.Errorf("perform_action = %q", errText)
			}
			if calls := h.ha.recorded(); len(calls) != 0 {
				t.Errorf("Home Assistant called: %v", calls)
			}
			if e := h.lastEntry(); path(e, "result", "error") != "clock_behind" {
				t.Errorf("audit entry = %v", e)
			}
			if _, errText := h.call(s, "list_devices", map[string]any{}); errText != "unavailable" {
				t.Errorf("list_devices = %q", errText)
			}
		})
	}
}

// Agents learn what a climate device's state means: the mode, not what it does now.
func TestToolsExplainTheClimateState(t *testing.T) {
	h := newHarness(t, nil)
	res, err := h.session().ListTools(context.Background(), nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, tool := range res.Tools {
		if (tool.Name == "get_state" || tool.Name == "list_devices") && !strings.Contains(tool.Description, "the attribute action tells that") {
			t.Errorf("%s: %q", tool.Name, tool.Description)
		}
	}
}

// The emergency stop denies every call that reaches Home Assistant or tells about it, with
// the agent still signed in: it can say why, and carries on after the release.
func TestEmergencyStopDeniesEveryToolWithTheTokenStillValid(t *testing.T) {
	h := newHarness(t, nil)
	s := h.session()
	if _, err := h.agents.SetEmergencyStop(context.Background(), true, admin); err != nil {
		t.Fatal(err)
	}
	for tool, args := range map[string]map[string]any{
		"list_devices":        {},
		"list_my_permissions": {},
		"get_state":           {"entity_id": "light.kitchen"},
		"perform_action":      {"entity_id": "light.kitchen", "action": "turn_on"},
	} {
		if _, errText := h.call(s, tool, args); errText != "denied: emergency_stop" {
			t.Errorf("%s during the stop = %q", tool, errText)
		}
	}
	if calls := h.ha.recorded(); len(calls) != 0 {
		t.Errorf("Home Assistant called: %v", calls)
	}
	if _, err := h.agents.SetEmergencyStop(context.Background(), false, admin); err != nil {
		t.Fatal(err)
	}
	if _, errText := h.call(s, "get_state", map[string]any{"entity_id": "light.kitchen"}); errText != "" {
		t.Errorf("after the release = %q", errText)
	}
}
