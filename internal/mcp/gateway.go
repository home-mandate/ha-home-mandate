// SPDX-License-Identifier: AGPL-3.0-or-later

// Package mcp is the MCP server for agents and the Policy Enforcement Point. Every tool
// call that touches a device goes token (bound to this resource) → emergency stop →
// availability → PDP → rate limit → (ask: parameters checked, a human confirms, then
// emergency stop and mandate checked again) → execution → audit log. Administrative
// functions do not exist here.
package mcp

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"regexp"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/google/jsonschema-go/jsonschema"
	sdkauth "github.com/modelcontextprotocol/go-sdk/auth"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	specaudit "github.com/home-mandate/spec/audit"
	"github.com/home-mandate/spec/evaluator"
	"github.com/home-mandate/spec/ratelimit"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Path is where the MCP endpoint is served.
const Path = "/mcp"

const (
	maxRequestBytes    = 64 << 10
	defaultCallTimeout = 10 * time.Second
	// errClockBehind is the error of a request refused because the clock is wrong.
	errClockBehind = "clock_behind"
	// errJournal is the error of a request the approval journal could not follow.
	errJournal = "journal_unavailable"
	// errLogUnwritable is the error of a request that was not executed because its intent
	// or its entry could not be written (SPEC-v0 section 9, RECOMMENDED code).
	errLogUnwritable = "log_unwritable"
	// maxDeferred is how many denials the audit log could not record are kept until it
	// can be written again (SPEC-v0 section 9: at least the newest 64).
	maxDeferred = 64
	// journalTimeout bounds storing an intent: below the database's lock wait (15 s), so a
	// locked database fails closed in bounded time.
	journalTimeout = 12 * time.Second
	// defaultApprovalLimit is the upper limit of an approval wait without configuration.
	defaultApprovalLimit = 2 * time.Minute
	// noMandateLimit bounds requests of agents without a usable mandate, which would
	// otherwise fill the audit log with denials.
	noMandateLimit = 60
	// rateLimitLogInterval is the minimum time between two audit entries for rate-limit
	// refusals of one agent.
	rateLimitLogInterval = time.Minute
)

// Error codes returned to agents: short, without internal details (ARCHITECTURE §5).
const (
	codeNotFound         = "not_found"
	codeDenied           = "denied"
	codeApprovalRequired = "approval_required"
	codeRateLimited      = "rate_limited"
	codeUnavailable      = "unavailable"
	codeInvalidParams    = "invalid_params"
	codeNotSupported     = "not_supported"
	codeFailed           = "failed"
)

var (
	// Entity IDs and actions are checked before anything else; they also bound what the
	// audit log stores. Entity IDs and areas are those of SPEC-v0 section 3.4: opaque, 1
	// to 255 (entity_id) or 1 to 64 (area) printable ASCII characters without space.
	entityIDPattern = regexp.MustCompile(`^[\x21-\x7e]{1,255}$`)
	areaPattern     = regexp.MustCompile(`^[\x21-\x7e]{1,64}$`)
	actionPattern   = regexp.MustCompile(`^[a-z_]{1,64}$`)
)

// errNoSuchEntity answers a request for an entity ID outside the pattern: no device has
// it, so the agent gets what it gets for a device that does not exist. There is no audit
// entry, as the ID is none an entry could hold.
var errNoSuchEntity = errors.New(codeNotFound)

// Interfaces to the rest of the gateway.
type (
	Authenticator interface {
		Authenticate(ctx context.Context, token, resource, jkt string) (agent.Agent, error)
		// StillAuthorized is Authenticate without the token's expiry, for the check after
		// a late answer to an approval request.
		StillAuthorized(ctx context.Context, token, resource string) (agent.Agent, error)
		EmergencyStopActive(ctx context.Context) (bool, error)
	}
	Decider interface {
		Snapshot(ctx context.Context, clientID string) (*pdp.Snapshot, error)
	}
	Catalog interface {
		Lookup(entityID string) (catalog.Device, bool)
		// All returns the devices sorted by entity ID; the lists page along that order.
		All() []catalog.Device
		Areas() []catalog.Area
		// Room is the area of areas that is no floor; empty if none is.
		Room(areas []string) string
		// Ready: actions can be decided on the catalog. Readable: it can be read, also while
		// a registry change is fetched (catalog.Catalog.Readable).
		Ready() bool
		Readable() bool
	}
	// Executor is the adapter that carries out commands (platform.Executor), called
	// through platform.Dispatch only, and tells whether the platform is connected.
	Executor interface {
		platform.Executor
		Connected() bool
	}
	// Clock tells whether the clock lies behind the newest audit entry (audit.Log).
	Clock interface {
		ClockBehind(ctx context.Context) (bool, error)
	}
	Limiter interface {
		// Allow counts a request for key (pdp.RateKey) against perHour.
		Allow(key string, perHour int) bool
	}
	Auditor interface {
		Append(ctx context.Context, e audit.Entry) (int64, error)
		// Recordable returns nil if the entry could be written now, without writing it.
		Recordable(ctx context.Context, e audit.Entry) error
	}
	// Approver asks a human to confirm an action with the decision ask; the request
	// lives on after Start returns, until it ends (approval.Pending). CancelRequest
	// withdraws an open one.
	Approver interface {
		Start(ctx context.Context, req approval.Request) (approval.Pending, error)
		CancelRequest(id string) bool
		// StopAnswers closes the door on shutdown; IsOpen tells whether a request still
		// waits for an answer.
		StopAnswers()
		IsOpen(id string) bool
	}
	// Journal follows approval requests in the approval journal (approval.Journal): a
	// confirmed one is marked executing before Home Assistant is called, and every one
	// ends together with the audit entry that records its end (End), or on its own when
	// that failed (EndNow).
	Journal interface {
		Executing(ctx context.Context, id string, a audit.Approval) error
		End(id string, a *audit.Approval, result audit.Result) func(context.Context, *sql.Tx) error
		EndNow(ctx context.Context, id string, a *audit.Approval, result audit.Result) error
		Lookup(ctx context.Context, ref, clientID string) (approval.Status, bool, error)
		Replay(ctx context.Context, clientID, entityID, digest string, now time.Time) (approval.Replayed, bool, error)
		ByKey(ctx context.Context, clientID, key string) (approval.Keyed, bool, error)
	}
	// Intents keeps the intent of a direct execution (intent.Store, SPEC-v0 section 9):
	// stored before Home Assistant is called, ended together with the audit entry that
	// records the result (End), or on its own when that failed (EndNow).
	Intents interface {
		Begin(ctx context.Context, e audit.Entry) (string, error)
		End(id string) func(context.Context, *sql.Tx) error
		EndNow(ctx context.Context, id string) error
	}
)

// Config wires the gateway.
type Config struct {
	// Resource is this endpoint's RFC 8707 resource identifier (public URL + Path);
	// access tokens must be bound to it. Empty refuses every token (OAuth off).
	Resource string
	// ResourceMetadataURL is announced in WWW-Authenticate on 401 (RFC 9728).
	ResourceMetadataURL string

	Agents  Authenticator
	PDP     Decider
	Catalog Catalog
	HA      Executor
	Limiter Limiter
	// Clock, if set, stops all decisions while the clock is behind (SPEC-v0 section 11.4).
	Clock Clock
	Audit Auditor
	// Approvals asks humans for ask decisions; nil refuses every ask.
	Approvals Approver
	// Journal, if set, follows the requests Approvals made (ARCHITECTURE section 7).
	Journal Journal
	// Intents, if set, keeps the intent of every direct execution before Home Assistant is
	// called (SPEC-v0 section 9); nil only in tests.
	Intents Intents
	// Keys, if set, ties the idempotency key of a direct action to its outcome (intent.Store,
	// directkey.go); nil only in tests, and then a key is not checked for direct actions.
	Keys    Keys
	Logger  *slog.Logger
	Version string
	// TimeZone returns the household's time zone and ServiceUser Home-Mandate's own Home
	// Assistant user, both read from Home Assistant. While either is unknown (nil or
	// empty) nothing is decided: time windows would be evaluated in the host's zone, and
	// approval requests could not leave Home-Mandate's own user out.
	TimeZone    func() string
	ServiceUser func() string
	// TemperatureUnit returns the unit Home Assistant uses for temperatures ("°C" or
	// "°F"). Nil or empty means unknown: a request with a temperature is then
	// unavailable, never taken for degrees Celsius (#42, #44).
	TemperatureUnit func() string
	Now             func() time.Time
	CallTimeout     time.Duration
	// ApprovalLimit is the upper limit of a wait for an approval (HM_APPROVAL_TIMEOUT); a
	// confirmation is valid for the request's timeout, at most this long.
	ApprovalLimit time.Duration
	// ApprovalWait is how long a tool call waits for the answer to an approval request
	// before it returns the pending result (HM_APPROVAL_WAIT, default 45 s).
	ApprovalWait time.Duration
	// DPoPMode is whether DPoP is offered; DPoP checks proofs, shared with the
	// authorization server (one nonce key, one replay cache). Nil makes one on Now.
	DPoPMode dpop.Mode
	DPoP     *dpop.Verifier
}

// Gateway serves the MCP tools.
type Gateway struct {
	cfg    Config
	server *sdk.Server

	mu           sync.Mutex
	rateLimitLog map[string]time.Time    // last rate-limit entry per agent
	pendingAsks  map[string]int          // approval requests until they end, per agent
	waits        map[string]*waiting     // approval requests followed, by the agent's approval ID
	open         map[string]*waiting     // the open request per agent and device (deviceKey)
	byKey        map[string]*waiting     // open requests by agent and idempotency key
	keyLocks     lockMap                 // per idempotency key of an agent (dedup.go, directkey.go)
	deviceLocks  [lockStripes]sync.Mutex // dedup.go
	cooldowns    map[string]cooldown     // waits after requests not approved, per agent and device
	rejectedLog  map[string]time.Time    // last auth.rejected entry per error code (invalid token or proof)
	// statusLimiter bounds approval_status and approval_cancel per agent.
	statusLimiter *ratelimit.Limiter
	// awaiting counts the calls waiting in await for an outcome: tests wait for a caller
	// to be in place by it, not by sleeping (docs/TESTING.md section 6).
	awaiting atomic.Int64
	// closing: after Close, requests that end are left to the next start.
	closing bool
	// deferred are denials by the audit log that could not be recorded yet (SPEC-v0
	// section 9), oldest first; they are written before the next entry that succeeds, by
	// one flusher at a time, outside the mutex.
	deferMu  sync.Mutex
	deferred []deferredDenial
	flushing bool
	// gates give the turn on a device to one command at a time (recheck.go).
	gates lockMap
	// ranges logs readings read shows as null for being out of range (ranges.go).
	ranges rangeWarnings
}

// deferredDenial is a denial (or the failure of a call) waiting to be written, with what
// ends its journal row or intent if the entry's own attempt to do so fails. sent: the call
// went to Home Assistant, or may have.
type deferredDenial struct {
	entry  audit.Entry
	appr   approvalRef
	result audit.Result
	sent   bool
}

// New registers the tools.
func New(cfg Config) *Gateway {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.DPoPMode == "" {
		cfg.DPoPMode = dpop.ModeOff
	}
	if cfg.DPoP == nil {
		cfg.DPoP = dpop.NewVerifier(cfg.Now)
	}
	if cfg.ApprovalLimit <= 0 {
		cfg.ApprovalLimit = defaultApprovalLimit
	}
	if cfg.CallTimeout <= 0 {
		cfg.CallTimeout = defaultCallTimeout
	}
	if cfg.CallTimeout > platform.MaxCommandHorizon {
		// A command's deadline may lie at most this far ahead (platform.CheckCommand).
		cfg.Logger.Warn("call timeout above the horizon of a command, lowered", "call_timeout", cfg.CallTimeout, "max", platform.MaxCommandHorizon)
		cfg.CallTimeout = platform.MaxCommandHorizon
	}
	if cfg.ApprovalWait <= 0 {
		cfg.ApprovalWait = defaultApprovalWait
	}
	g := &Gateway{cfg: cfg, rateLimitLog: map[string]time.Time{}, rejectedLog: map[string]time.Time{}, pendingAsks: map[string]int{}, waits: map[string]*waiting{}, open: map[string]*waiting{},
		byKey:         map[string]*waiting{},
		statusLimiter: ratelimit.New(cfg.Now), cooldowns: map[string]cooldown{}, server: sdk.NewServer(&sdk.Implementation{Name: "home-mandate", Version: cfg.Version}, nil)}
	addTool(g.server, &sdk.Tool{Name: "list_devices",
		Description: "Lists the devices you may read, with category, area and state, one page at a time (next_cursor). " +
			"The first page without filters also lists the areas and categories with their number of devices; filter by area, category " +
			"or search to get what you need without reading every page. " + climateStateHint}, g.listDevices)
	addTool(g.server, &sdk.Tool{Name: "get_state",
		Description: "Returns the state of one device. Reading some devices needs a human to confirm; give a short reason " +
			"for them. If nobody has answered after a while, the result has status \"pending\" and no state yet: " +
			"approval_status with the approval_id gives the state once a human confirmed. " + readUnitsHint + " " + climateStateHint}, g.getState)
	addTool(g.server, &sdk.Tool{Name: "perform_action",
		Description: "Performs an action on one device, e.g. turn_on or unlock. Some actions need a human to confirm; " +
			"give a short reason for them. The call waits a while for the answer; if nobody has answered by then, the result " +
			"has status \"pending\": the action is NOT executed yet, and approval_status with the approval_id tells the outcome. " +
			"The error outcome_unknown means the action may have been carried out: check with get_state. A repeat with the same " +
			"idempotency_key is never sent again (it returns the earlier outcome); use a new key if the action is still wanted."}, g.performAction)
	addTool(g.server, &sdk.Tool{Name: "approval_status",
		Description: "Returns the outcome of an action that waits for a human's approval, by the approval_id perform_action " +
			"gave: executed, refused (an error with the reason) or still pending. Waits a while for the outcome itself."}, g.approvalStatus)
	addTool(g.server, &sdk.Tool{Name: "approval_cancel",
		Description: "Withdraws your own request that still waits for a human's approval, by its approval_id; it is then never " +
			"executed. A request already answered cannot be withdrawn."}, g.approvalCancel)
	addTool(g.server, &sdk.Tool{Name: "list_my_permissions",
		Description: "Lists what you may do on the devices you may read: allow (immediately) or ask (a human confirms). " +
			"Devices with the same category and permissions form one group; paged and filtered like list_devices."}, g.listPermissions)
	return g
}

// readUnitsHint tells an agent that read uses the names and units of the parameters it
// sends (#238 step 4b), and why a thermostat may show no temperature.
const readUnitsHint = "The attributes have the names and units of perform_action's parameters, as whole numbers: " +
	"brightness, position and volume in percent, temperatures in 0.01 °C, or under names ending in _f in 0.01 °F where " +
	"the household uses Fahrenheit; while the household's unit is unknown, temperatures are left out."

// climateStateHint explains the state of a climate device, which models take for "heating
// now" (acceptance test 2026-10-13).
const climateStateHint = "For climate devices, state is the operating mode (heat, cool, auto, off, ...), not whether the device " +
	"is heating or cooling right now; the attribute action tells that (heating, cooling, idle, ...)."

// addTool registers a tool with an output schema that accepts fields added later.
// Clients cache tools/list across server updates and validate structuredContent against
// the cached outputSchema (MCP: clients SHOULD validate); with the inferred schema
// (additionalProperties: false on every struct) a result with a new optional field
// failed in Claude Desktop until it reloaded the tools (acceptance test 2026-10-10). The
// SDK has no option for this: the schema is inferred here, the objects are opened, and
// the SDK uses it as given. Input schemas stay strict.
func addTool[In, Out any](s *sdk.Server, t *sdk.Tool, h sdk.ToolHandlerFor[In, Out]) {
	schema, err := jsonschema.For[Out](nil)
	if err != nil {
		panic(fmt.Sprintf("mcp: output schema of %s: %v", t.Name, err)) // the types are fixed at compile time
	}
	openObjects(schema)
	t.OutputSchema = schema
	sdk.AddTool(s, t, func(ctx context.Context, req *sdk.CallToolRequest, in In) (*sdk.CallToolResult, Out, error) {
		if !argumentsAreIJSON(req) {
			var none Out
			return nil, none, errors.New(codeInvalidParams)
		}
		return h(ctx, req, in)
	})
}

// argumentsAreIJSON checks the arguments as the client sent them, before decoding replaces
// a lone surrogate and keeps only the last of duplicate names. What is not I-JSON is not a
// request: it is rejected before any evaluation and leaves no entry (SPEC-v0 section 9.1).
// The specification offers its check of I-JSON through CheckNew.
func argumentsAreIJSON(req *sdk.CallToolRequest) bool {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return true
	}
	return specaudit.CheckNew(req.Params.Arguments) == nil
}

// openObjects lets every object with declared properties carry undeclared ones too.
func openObjects(s *jsonschema.Schema) {
	if s == nil {
		return
	}
	if len(s.Properties) > 0 {
		s.AdditionalProperties = nil
	}
	for _, p := range s.Properties {
		openObjects(p)
	}
	openObjects(s.Items)
	// The values of a map (limits per action) are objects too.
	if s.AdditionalProperties != nil && len(s.Properties) == 0 {
		openObjects(s.AdditionalProperties)
	}
}

// Handler serves the endpoint at Path, for bearer tokens of active agents only.
func (g *Gateway) Handler() http.Handler {
	h := sdk.NewStreamableHTTPHandler(func(*http.Request) *sdk.Server { return g.server }, &sdk.StreamableHTTPOptions{
		Stateless: true, JSONResponse: true, MaxRequestBodyBytes: maxRequestBytes, Logger: g.cfg.Logger,
		DisableLocalhostProtection: true, // rebindingGuard does it, and knows the public name
	})
	protected := g.withDPoP(sdkauth.RequireBearerToken(g.verify, &sdkauth.RequireBearerTokenOptions{
		ResourceMetadataURL: g.cfg.ResourceMetadataURL, AllowMissingExpiration: true})(rebindingGuard(g.cfg.Resource, h)))
	mux := http.NewServeMux()
	mux.Handle(Path, protected)
	return mux
}

// verify checks the token with the key withDPoP found proved, if any; then the proof's
// jti is recorded, so that only the holder of a valid token can fill the replay cache.
func (g *Gateway) verify(ctx context.Context, token string, r *http.Request) (*sdkauth.TokenInfo, error) {
	st := proofOf(r)
	jkt := ""
	if st != nil {
		jkt = st.proof.JKT
	}
	a, err := g.cfg.Agents.Authenticate(ctx, token, g.cfg.Resource, jkt)
	if err == nil && st != nil {
		if err := g.cfg.DPoP.Accept(st.proof); err != nil {
			st.replayed = true
			g.recordRejectedCode(ctx, errInvalidDPoPProof, audit.AuthReplay)
			return nil, sdkauth.ErrInvalidToken
		}
	}
	if err != nil {
		if !errors.Is(err, agent.ErrUnauthorized) {
			g.cfg.Logger.Error("token check failed", "error", err)
		}
		g.recordRejectedCode(ctx, errInvalidToken, agent.ReasonOf(err))
		return nil, sdkauth.ErrInvalidToken
	}
	// The token stays with the request so that it can be checked again after a human
	// approved; it is never logged.
	return &sdkauth.TokenInfo{UserID: a.ClientID, Extra: map[string]any{"agent": a, "token": token}}, nil
}

func tokenOf(req *sdk.CallToolRequest) string {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return ""
	}
	token, _ := req.Extra.TokenInfo.Extra["token"].(string)
	return token
}

// recordRejectedCode logs at most one auth.rejected entry per interval, code and reason:
// an invalid token or proof names no agent, and anyone on the network could otherwise fill
// the audit log; per kind, so that a flood of one kind hides no other. code is
// errInvalidToken, errInvalidDPoPProof or errDPoPRequired; reason is that of audit/v1.
func (g *Gateway) recordRejectedCode(ctx context.Context, code, reason string) {
	now := g.cfg.Now()
	kind := code + "/" + reason
	g.mu.Lock()
	if last, ok := g.rejectedLog[kind]; ok && now.Sub(last) < rateLimitLogInterval {
		g.mu.Unlock()
		return
	}
	g.rejectedLog[kind] = now
	g.mu.Unlock()
	if _, err := g.cfg.Audit.Append(context.WithoutCancel(ctx), audit.Entry{Event: audit.EventAuthRejected,
		Result: &audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAuthentication, Error: code},
		Auth:   &audit.Auth{Reason: reason}}); err != nil {
		g.cfg.Logger.Error("audit log write failed", "error", err)
	}
}

// stopped reports whether the emergency stop is active; an unreadable stop counts as
// active. This is what blocks the agents: the stop leaves their tokens valid, unless the
// human withdrew them too.
func (g *Gateway) stopped(ctx context.Context) bool {
	on, err := g.cfg.Agents.EmergencyStopActive(ctx)
	if err != nil {
		g.cfg.Logger.Error("reading the emergency stop failed", "error", err)
		return true
	}
	return on
}

func agentOf(req *sdk.CallToolRequest) (agent.Agent, error) {
	if req == nil || req.Extra == nil || req.Extra.TokenInfo == nil {
		return agent.Agent{}, errors.New(codeDenied)
	}
	a, ok := req.Extra.TokenInfo.Extra["agent"].(agent.Agent)
	if !ok {
		return agent.Agent{}, errors.New(codeDenied)
	}
	return a, nil
}

// unavailable tells why requests cannot be decided and executed now, as the error of
// their audit entry; empty if they can.
func (g *Gateway) unavailable() string {
	return g.availability(g.cfg.Catalog.Ready())
}

// unreadable is unavailable for reads that need no human: they may use the last
// directory while a registry change is fetched (#285), for at most catalog.StaleReadMax.
// Actions, and reads a human is asked for, wait for the new one (unavailable).
func (g *Gateway) unreadable() string {
	readable := g.cfg.Catalog.Readable()
	if readable && !g.cfg.Catalog.Ready() {
		g.cfg.Logger.Debug("reading the last directory while a new one is fetched")
	}
	return g.availability(readable)
}

// unavailableFor is unreadable for a read, otherwise unavailable.
func (g *Gateway) unavailableFor(action string) string {
	if action == "read" {
		return g.unreadable()
	}
	return g.unavailable()
}

// availability tells why requests cannot be served now, given whether the catalog can be
// used for them; empty if they can.
func (g *Gateway) availability(catalogUsable bool) string {
	switch {
	case !g.cfg.HA.Connected() || !catalogUsable:
		return "ha_unavailable"
	case known(g.cfg.TimeZone) == "":
		return "timezone_unknown"
	case known(g.cfg.ServiceUser) == "":
		return "service_user_unknown"
	}
	return ""
}

// known returns what value returns; empty without it.
func known(value func() string) string {
	if value == nil {
		return ""
	}
	return value()
}

// clockWrong reports whether the clock lies behind the newest audit entry: validity
// periods and time windows cannot be trusted then (SPEC-v0 section 11.4), and nothing is
// decided. A failed check counts as wrong.
func (g *Gateway) clockWrong(ctx context.Context) bool {
	if g.cfg.Clock == nil {
		return false
	}
	behind, err := g.cfg.Clock.ClockBehind(ctx)
	if err != nil {
		g.cfg.Logger.Error("cannot check the clock against the audit log", "error", err)
		return true
	}
	if behind {
		g.cfg.Logger.Error("the clock is behind the newest audit entry; no request is decided until it is right")
	}
	return behind
}

// Tool inputs and outputs.
type (
	entityInput struct {
		EntityID string `json:"entity_id" jsonschema:"entity ID, e.g. light.kitchen"`
		Reason   string `json:"reason,omitempty" jsonschema:"why you want to read it; shown to the human if reading needs a confirmation, marked as your claim"`
	}
	actionInput struct {
		EntityID string         `json:"entity_id" jsonschema:"entity ID, e.g. lock.front_door"`
		Action   string         `json:"action" jsonschema:"action from the device category, e.g. turn_on"`
		Params   map[string]any `json:"params,omitempty" jsonschema:"parameters of the action as whole numbers, by the names of the vocabulary: light set: brightness 0-100 %, color_temp_kelvin; climate set_temperature: temperature, or temperature_low and temperature_high, in 0.01 °C (temperature_f, temperature_low_f, temperature_high_f in 0.01 °F where the household uses Fahrenheit); set_mode: mode (off, auto, cool, heat, dry, fan_only); cover set_position: position 0-100 %; media set_volume: volume 0-100 %; alarm arm: mode"`
		Reason   string         `json:"reason,omitempty" jsonschema:"why you want this; shown to the human who confirms, marked as your claim"`
		// IdempotencyKey ties repeated calls to one approval request or one direct execution
		// (issue #27, directkey.go).
		IdempotencyKey string `json:"idempotency_key,omitempty" jsonschema:"optional key of 8 to 64 letters, digits, _ or -: the same key within 24 hours returns the outcome of the first call instead of asking or executing again"`
	}
	stateOut struct {
		EntityID   string         `json:"entity_id"`
		State      string         `json:"state"` // empty while a confirmation is pending
		Attributes map[string]any `json:"attributes,omitempty"`
		// TemperatureUnit is the unit of a climate device's temperatures: the household's
		// unit, which Home Assistant gives nowhere in the attributes.
		TemperatureUnit string `json:"temperature_unit,omitempty"`
		// A read that needs a confirmation (issue #46) is pending like an action: these
		// fields are those of actionOut; the state comes with approval_status.
		Status     string `json:"status,omitempty"`
		Phase      string `json:"phase,omitempty"`
		ApprovalID string `json:"approval_id,omitempty"`
		OpenUntil  string `json:"open_until,omitempty"`
		Next       string `json:"next,omitempty"`
		PollAgain  bool   `json:"poll_again,omitempty"`
		RetryAfter int    `json:"retry_after,omitempty"`
		RetryAt    string `json:"retry_at,omitempty"`
	}
	// readOut is the state read after a confirmation, for approval_status.
	readOut struct {
		EntityID        string         `json:"entity_id"`
		State           string         `json:"state"`
		Attributes      map[string]any `json:"attributes,omitempty"`
		TemperatureUnit string         `json:"temperature_unit,omitempty"`
	}
	actionOut struct {
		// Status is executed, pending (NOT executed yet) or withdrawn.
		// Status is also already_executed: the same call was executed a short while ago and
		// not again (issue #27, layer 2).
		Status string `json:"status"`
		// Phase of a pending request: waiting (for a human's answer) or answered (the
		// outcome, an execution after a confirmation, is not settled yet).
		Phase string `json:"phase,omitempty"`
		// ApprovalID names a pending request for approval_status and approval_cancel.
		ApprovalID string `json:"approval_id,omitempty"`
		// OpenUntil is when a pending request is denied without an answer (RFC 3339, UTC).
		OpenUntil string `json:"open_until,omitempty"`
		// Next is the tool to call for a pending request.
		Next string `json:"next,omitempty"`
		// ConfirmedAt is when the earlier request was confirmed, for already_executed.
		ConfirmedAt string `json:"confirmed_at,omitempty"`
		// PollAgain: the outcome is not final; call approval_status again.
		PollAgain bool `json:"poll_again,omitempty"`
		// RetryAfter (seconds) and RetryAt (RFC 3339) say when a refused call may be made
		// again (approval_cooldown, approval_pending).
		RetryAfter int    `json:"retry_after,omitempty"`
		RetryAt    string `json:"retry_at,omitempty"`
		// Read is the state read after a confirmation of a read (issue #46).
		Read *readOut `json:"read,omitempty"`
	}
	approvalInput struct {
		ApprovalID string `json:"approval_id" jsonschema:"the approval_id perform_action returned with status pending"`
	}
)

// target is the entity of a request as the catalog had it when the request came in. It
// is looked up once (lookUp), and the decision and the checks of the request all use that
// state, so that they cannot mix two states of a device that changes meanwhile (B3).
type target struct {
	entityID string
	dev      catalog.Device
	known    bool // the catalog has the entity
}

// lookUp looks entityID up in the catalog, once per request.
func (g *Gateway) lookUp(entityID string) target {
	dev, known := g.cfg.Catalog.Lookup(entityID)
	return target{entityID: entityID, dev: dev, known: known}
}

// is reports whether t is the device call was decided for: one removed or renamed since is
// not, and neither is another device that has its ID now. The identities are compared as the
// adapter reported them; one that appeared or went is another one.
func (t target) is(call plannedCall) bool { return t.known && t.dev.Identity == call.Identity }

// decide evaluates action on t with the agent's mandates in snap.
func (t target) decide(snap *pdp.Snapshot, action string, parameters map[string]evaluator.Value) pdp.Decision {
	return snap.DecideDevice(t.entityID, t.dev, t.known, action, parameters)
}

// readable reports whether the agent may learn that t exists: its read is not denied.
// Neither list names a device it may not read, and every refusal on one is not_found,
// the answer for a device that does not exist.
func readable(snap *pdp.Snapshot, t target) bool {
	return effective(t.decide(snap, "read", nil).Result) != evaluator.Deny
}

// effective is the decision the PEP enforces: allow for a deny that a mandate in audit
// mode does not enforce (SPEC-v0 section 4.6), and ask for one that requires a
// confirmation (confirm: true). The agent learns nothing else, in no answer and no list
// (section 11.6 item 2); only the audit log and the approvers learn of the deny.
func effective(r evaluator.Result) evaluator.Decision {
	switch {
	case r.NotEnforced && r.Confirm:
		return evaluator.Ask
	case r.NotEnforced:
		return evaluator.Allow
	}
	return r.Decision
}

// listSnapshot checks availability and the rate limit for a list request (one token per
// list) and loads the agent's mandate once.
func (g *Gateway) listSnapshot(ctx context.Context, req *sdk.CallToolRequest) (*pdp.Snapshot, error) {
	a, err := agentOf(req)
	if err != nil {
		return nil, err
	}
	if g.stopped(ctx) {
		return nil, errors.New(codeDenied + ": emergency_stop")
	}
	if g.unreadable() != "" || g.clockWrong(ctx) {
		return nil, errors.New(codeUnavailable)
	}
	snap, err := g.cfg.PDP.Snapshot(ctx, a.ClientID)
	if err != nil {
		g.cfg.Logger.Error("loading the mandate failed", "error", err)
	}
	if !g.cfg.Limiter.Allow(snap.RateKey(), limitOf(snap)) {
		return nil, errors.New(codeRateLimited)
	}
	return snap, nil
}

func limitOf(snap *pdp.Snapshot) int {
	if n := snap.MaxActionsPerHour(); n > 0 {
		return n
	}
	return noMandateLimit
}

func (g *Gateway) getState(ctx context.Context, req *sdk.CallToolRequest, in entityInput) (*sdk.CallToolResult, stateOut, error) {
	a, err := agentOf(req)
	if err != nil {
		return nil, stateOut{}, err
	}
	if utf8.RuneCountInString(in.Reason) > maxReasonRunes {
		return nil, stateOut{}, errors.New(codeInvalidParams)
	}
	if !entityIDPattern.MatchString(in.EntityID) {
		return nil, stateOut{}, errNoSuchEntity
	}
	// A human is asked on a directory that was ready before the device was looked up and
	// still is: the request outlives this read, and the decision is the one asked for.
	ready := g.unavailable() == ""
	t := g.lookUp(in.EntityID)
	d, err := g.enforce(ctx, a, t, "read", nil, nil)
	if errors.Is(err, errAsk) {
		code := g.unavailable()
		if code == "" && !ready {
			code = errHAUnavailable
		}
		if code != "" {
			_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: code})
			return nil, stateOut{}, errors.New(codeUnavailable)
		}
		res, out, err := g.askHuman(ctx, a, tokenOf(req), d, readCall(in.EntityID, t.dev.Identity, d.Resource.Category), in.Reason, "")
		return res, stateOf(out), err
	}
	if err != nil {
		return nil, stateOut{}, err
	}
	// The state is that of the device decided on: one that took its ID since is another.
	dev, ok := g.cfg.Catalog.Lookup(in.EntityID)
	if !ok || dev.Identity != t.dev.Identity { // removed between decision and answer
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: codeNotFound})
		return nil, stateOut{}, errors.New(codeNotFound)
	}
	// The state is returned only if the read is in the audit log.
	if err := g.record(ctx, a, d, true, audit.Result{Status: audit.StatusExecuted}); err != nil {
		return nil, stateOut{}, errors.New(codeUnavailable)
	}
	state, attrs := g.readDevice(dev)
	return nil, stateOut{EntityID: dev.EntityID, State: state, Attributes: attrs, TemperatureUnit: g.temperatureUnitOf(dev.Category)}, nil
}

// temperatureUnit is the household's unit of temperatures; empty if unknown.
func (g *Gateway) temperatureUnit() string {
	if g.cfg.TemperatureUnit == nil {
		return ""
	}
	return g.cfg.TemperatureUnit()
}

func (g *Gateway) performAction(ctx context.Context, req *sdk.CallToolRequest, in actionInput) (*sdk.CallToolResult, actionOut, error) {
	a, err := agentOf(req)
	if err != nil {
		return nil, actionOut{}, err
	}
	if !actionPattern.MatchString(in.Action) || in.Action == "read" ||
		utf8.RuneCountInString(in.Reason) > maxReasonRunes || in.IdempotencyKey != "" && !idempotencyKeyPattern.MatchString(in.IdempotencyKey) {
		return nil, actionOut{}, errors.New(codeInvalidParams)
	}
	if !entityIDPattern.MatchString(in.EntityID) {
		return nil, actionOut{}, errNoSuchEntity
	}
	// The parameters are checked before the decision, so the agent learns the real reason
	// for a refusal; the parameters of the evaluation come from what will be executed, the
	// category from the catalog. An entity the catalog does not know has neither and is
	// denied.
	// The unit is read once: the value is evaluated and executed in the same unit, also
	// if Home Assistant's configuration is read again meanwhile (spec #21 part B).
	unit := g.temperatureUnit()
	params, err := exactParams(req)
	if err != nil {
		return nil, actionOut{}, errors.New(codeInvalidParams)
	}
	in.Params = params
	var parameters map[string]evaluator.Value
	var paramErr error
	// Looked up once: the category of the parameters, the decision and the features that
	// are checked belong to the same state of the directory.
	t := g.lookUp(in.EntityID)
	dev, known := t.dev, t.known
	if known {
		parameters, paramErr = deviceParameters(dev, in.Action, in.Params, unit)
	}
	d, canRead, err := g.enforceAction(ctx, a, t, in.Action, parameters, paramErr)
	ask := errors.Is(err, errAsk)
	if err != nil && !ask {
		return nil, actionOut{}, err
	}
	call, err := buildCall(in.EntityID, dev.Identity, d.Resource.Category, in.Action, in.Params, unit)
	if err != nil {
		code := codeInvalidParams
		if errors.Is(err, errNotSupported) {
			code = codeNotSupported
		}
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: code})
		if code == codeInvalidParams {
			return nil, actionOut{}, err // names the parameter, nothing internal
		}
		return nil, actionOut{}, errors.New(code)
	}
	if known && !canDo(dev.Category, in.Action, call, dev.Caps) {
		return g.refuseUnsupported(ctx, a, d, dev, call)
	}
	if ask {
		return g.askHuman(ctx, a, tokenOf(req), d, call, in.Reason, in.IdempotencyKey)
	}
	gd := guard{token: tokenOf(req), canRead: canRead}
	if in.IdempotencyKey != "" && g.cfg.Keys != nil {
		return g.executeOnce(ctx, a, d, call, in.IdempotencyKey, gd)
	}
	return g.execute(ctx, a, d, call, approvalRef{}, gd)
}

// refuseUnsupported answers an action the entity cannot carry out without asking anyone
// (issue #89, SPEC-v0 section 11.1 item 11): failed/not_supported, without an approval.
// An agent that may read the device learns what it can do instead, of what its mandate
// does not deny; any other gets the bare code.
func (g *Gateway) refuseUnsupported(ctx context.Context, a agent.Agent, d pdp.Decision, dev catalog.Device, call plannedCall) (*sdk.CallToolResult, actionOut, error) {
	_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusFailed, Error: codeNotSupported})
	snap, err := g.cfg.PDP.Snapshot(ctx, a.ClientID)
	if err != nil || effective(snap.Decide(dev.EntityID, "read", nil).Result) != evaluator.Allow {
		return nil, actionOut{}, errors.New(codeNotSupported)
	}
	unit := g.temperatureUnit()
	can := slices.DeleteFunc(actionsItCanDo(dev.Category, dev.Caps), func(action string) bool {
		return action == "read" || effective(snap.Decide(dev.EntityID, action, probeParameters(dev.Category, action, unit)).Result) == evaluator.Deny
	})
	for i, action := range can {
		can[i] = supportedForm(dev.Category, action, dev.Caps, unit)
	}
	return nil, actionOut{}, errors.New(codeNotSupported + ": " + dev.EntityID + " cannot " + requestedForm(dev.Category, d.Action, call) + "; it can: " + strings.Join(can, ", "))
}

// exactParams reads the params of perform_action from the arguments as the agent sent
// them, numbers as json.Number: the SDK has decoded the arguments through floating point
// already, which rounds 50.00000000000000000001 to 50 (SPEC-v0 section 4.5). The SDK
// checked the arguments against the input schema before.
func exactParams(req *sdk.CallToolRequest) (map[string]any, error) {
	if req == nil || req.Params == nil || len(req.Params.Arguments) == 0 {
		return nil, nil
	}
	// Exactly the key "params", as the SDK validated it.
	var args map[string]json.RawMessage
	if err := json.Unmarshal(req.Params.Arguments, &args); err != nil {
		return nil, fmt.Errorf("arguments: %w", err)
	}
	raw, ok := args["params"]
	if !ok {
		return nil, nil
	}
	var params map[string]any
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.UseNumber()
	if err := dec.Decode(&params); err != nil {
		return nil, fmt.Errorf("arguments: params: %w", err)
	}
	return params, nil
}

// execute sends the call as one command (send) and records the result. Before the call it makes sure that
// the execution leaves an entry, whatever happens (SPEC-v0 section 9): its intent is
// committed, and the entry is one the log would take. The call itself runs outside any
// transaction: Home Assistant answers when the device is done, which may take seconds, and
// a write lock held that long would delay every other request and the emergency stop.
// Right before the call the command waits for its turn on the device, and with it what
// may have changed since the decision is checked again (recheck.go, gd). A confirmed
// action ends at gd.expires at the latest.
func (g *Gateway) execute(ctx context.Context, a agent.Agent, d pdp.Decision, call plannedCall, appr approvalRef, gd guard) (*sdk.CallToolResult, actionOut, error) {
	r := g.dispatch(ctx, a, d, call, appr, gd)
	return r.res, r.out, r.err
}

// dispatched is what execute answers, and whether the command went to the platform, or
// may have: sent if it was done, refused by the platform (ha_error) or its outcome is
// unknown (outcome_unknown); not sent if it was not sent (ha_unavailable, or abandoned when
// its agent gave up) or the adapter refused it (ha_error), as the outcome says (failureOf).
type dispatched struct {
	res  *sdk.CallToolResult
	out  actionOut
	err  error
	sent bool
}

// dispatch is execute, telling whether anything was sent (directkey.go keeps an
// idempotency key only then).
func (g *Gateway) dispatch(ctx context.Context, a agent.Agent, d pdp.Decision, call plannedCall, appr approvalRef, gd guard) dispatched {
	// A confirmed action is marked executing in the journal, a direct one enters the intent
	// store. Without that, nothing is dispatched and the request is denied by the audit log.
	if err := g.intend(ctx, a, d, &appr); err != nil {
		g.cfg.Logger.Error("intent not stored, action not executed", "error", err)
		g.denyUnrecorded(ctx, a, d, appr, causeOf(err))
		return dispatched{err: errors.New(codeUnavailable)}
	}
	g.flushDeferred(ctx)
	executed := audit.Result{Status: audit.StatusExecuted}
	if err := g.cfg.Audit.Recordable(context.WithoutCancel(ctx), g.approvalEntry(a, d, executed, appr)); err != nil {
		// The denial is recorded, with the journal or the intent ended if that works, so the
		// request does not look like an execution under way after a restart; a denial the log
		// cannot take yet is kept (denyUnrecorded).
		g.cfg.Logger.Error("audit log unavailable, action not executed", "error", err)
		g.denyUnrecorded(ctx, a, d, appr, causeOf(err))
		return dispatched{err: errors.New(codeUnavailable)}
	}
	release, err := g.deviceTurn(ctx, a.ClientID, call.EntityID)
	if err != nil {
		return dispatched{err: g.noTurn(ctx, a, d, appr, gd, err)}
	}
	// Given back however this ends, also by a panic; before the result is recorded when it
	// ends normally, so that the next command on the device need not wait for the log.
	defer release()
	// A request the agent gave up is no emergency stop: only the call below ends with it.
	if result, refusal := g.recheck(ctx, a, d, call, gd); refusal != nil {
		release()
		g.denyOrKeep(ctx, a, d, appr, result)
		return dispatched{err: refusal}
	}
	start := g.cfg.Now()
	id, r := g.send(ctx, call, gd.expires)
	release()
	if gaveUp(ctx, r) {
		g.cfg.Logger.Warn("the agent gave up before the command was sent, action not executed", "entity_id", call.EntityID,
			"action", call.Action, "command", id, "detail", r.Detail)
		g.denyOrKeep(ctx, a, d, appr, abandoned())
		return dispatched{err: errors.New(codeFailed)}
	}
	if r.Outcome != platform.OutcomeDone {
		return g.callFailed(ctx, a, d, call, appr, id, r, start)
	}
	g.cfg.Logger.Debug("command done", "entity_id", call.EntityID, "action", call.Action, "command", id)
	if err := g.recordApproval(ctx, a, d, executed, appr); err != nil {
		// Report the truth, log loudly. The intent or journal row stays and is recorded at the
		// next start as outcome_unknown.
		g.cfg.Logger.Error("action executed but its audit entry was lost; recorded as outcome_unknown at the next start", "entity_id", call.EntityID, "error", err)
	}
	return dispatched{out: actionOut{Status: "executed"}, sent: true}
}

// callFailed records a command that did not end done and returns the agent's answer,
// sent if it went to the platform, or may have (failureOf). The entry is kept if the log
// cannot take it now (recordOrKeep): a definite refusal by the platform stays one, and
// does not become outcome_unknown at the next start unless the process ends first; a
// command that was not sent never does. The log names the action, the command and the
// adapter's detail as Dispatch read it, never a parameter's value.
func (g *Gateway) callFailed(ctx context.Context, a agent.Agent, d pdp.Decision, call plannedCall, appr approvalRef, id string, r platform.Result, start time.Time) dispatched {
	code, sent := failureOf(r.Outcome)
	g.cfg.Logger.Warn("command failed", "entity_id", call.EntityID, "action", call.Action, "command", id, "outcome", string(r.Outcome),
		"result", code, "detail", r.Detail)
	took := max(g.cfg.Now().Sub(start).Milliseconds(), 0)
	g.recordOrKeep(ctx, a, d, appr, audit.Result{Status: audit.StatusFailed, Error: code, DurationMs: took}, sent)
	if code == approval.ErrorOutcomeUnknown {
		return dispatched{err: errors.New(codeFailed + ": " + code), sent: sent}
	}
	return dispatched{err: errors.New(codeFailed), sent: sent}
}

// failureOf is the result error of a command that did not end done, and whether it went to
// the platform, or may have; the audit codes are those of the time before commands (until
// audit/v2): not sent => ha_unavailable; refused by the adapter => ha_error, not sent;
// refused by the platform => ha_error, sent; unknown => outcome_unknown, sent (the platform
// may have carried it out, as after a restart during the call). Any other outcome
// Interpret made unknown. A command its agent gave up before it was sent is no failure of
// the platform: dispatch records it as abandoned (gaveUp).
func failureOf(o platform.Outcome) (code string, sent bool) {
	switch o {
	case platform.OutcomeNotSent:
		return errHAUnavailable, false
	case platform.OutcomeRefusedByAdapter:
		return errHAError, false
	case platform.OutcomeRefusedByPlatform:
		return errHAError, true
	}
	return approval.ErrorOutcomeUnknown, true
}

// guard is what execute checks again right before the call (recheck): the token of the
// request, and for a confirmed request the end of the confirmation's validity and the
// state that was shown with it.
type guard struct {
	token string
	// expires is when the confirmation ends; zero for a direct action.
	expires time.Time
	// state is the device's state shown with a confirmed request (state.go); empty: no
	// state check. canRead: the agent may learn the state from a refusal (agentCode).
	state   string
	canRead bool
}

// Result errors of commands that failed (failureOf).
const (
	// errHAUnavailable: not sent.
	errHAUnavailable = "ha_unavailable"
	// errHAError: refused, by the adapter (not sent) or by the platform (sent).
	errHAError = "ha_error"
)

// gaveUp tells whether a command that ended with r was given up by its agent before it
// was sent: the agent's context (ctx, the one dispatch got) has ended and the command was
// not sent. The gateway's own bounds of the call (CallTimeout, the end of a confirmation's
// validity) end only the command's deadline: with the agent's context still open, a
// command not sent is ha_unavailable (failureOf). If such a bound and the agent's end fall
// together, the command counts as given up: nothing was sent either way and the key is
// released, only the audit's error differs.
func gaveUp(ctx context.Context, r platform.Result) bool {
	return ctx.Err() != nil && r.Outcome == platform.OutcomeNotSent
}

// enforce runs availability, PDP, rate limit and the decision for one request and logs
// every refusal. It returns the decision only if the action is allowed. paramErr, the
// result of checking the parameters, refuses the request before the decision. An agent
// that may not read the entity gets not_found for every refusal, as for a missing entity.
func (g *Gateway) enforce(ctx context.Context, a agent.Agent, t target, action string, parameters map[string]evaluator.Value, paramErr error) (pdp.Decision, error) {
	d, _, err := g.enforceAction(ctx, a, t, action, parameters, paramErr)
	return d, err
}

// enforceAction is enforce, also telling for an allowed action, or one to ask a human for
// (errAsk), whether the agent may read the entity (readable), from the same snapshot:
// a refusal after the decision answers such an agent generically (agentCode).
func (g *Gateway) enforceAction(ctx context.Context, a agent.Agent, t target, action string, parameters map[string]evaluator.Value, paramErr error) (pdp.Decision, bool, error) {
	entityID := t.entityID
	if g.stopped(ctx) {
		d := pdp.Decision{Time: g.cfg.Now(), Resource: evaluator.Resource{EntityID: entityID}, Action: action}
		_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByEmergencyStop})
		return pdp.Decision{}, false, errors.New(codeDenied + ": emergency_stop")
	}
	if code := g.unavailableFor(action); code != "" {
		d := pdp.Decision{Time: g.cfg.Now(), Resource: evaluator.Resource{EntityID: entityID}, Action: action}
		_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusFailed, Error: code})
		return pdp.Decision{}, false, errors.New(codeUnavailable)
	}
	if g.clockWrong(ctx) {
		d := pdp.Decision{Time: g.cfg.Now(), Resource: evaluator.Resource{EntityID: entityID}, Action: action}
		_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusFailed, Error: errClockBehind})
		return pdp.Decision{}, false, errors.New(codeUnavailable)
	}
	snap, err := g.cfg.PDP.Snapshot(ctx, a.ClientID)
	if err != nil {
		g.cfg.Logger.Error("loading the mandate failed", "error", err)
	}
	d := t.decide(snap, action, parameters)
	if d.TimeZone == "" && err == nil {
		_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusFailed, Error: "timezone_unknown"})
		return pdp.Decision{}, false, errors.New(codeUnavailable)
	}
	if !g.cfg.Limiter.Allow(snap.RateKey(), limitOf(snap)) {
		g.recordRateLimited(ctx, a, d)
		return pdp.Decision{}, false, errors.New(codeRateLimited)
	}
	// The same answer for every entity and every parameter, so it says nothing about them
	// (#123).
	if d.Result.Reason == evaluator.ReasonRevoked {
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate})
		return pdp.Decision{}, false, errors.New(codeDenied + ": revoked: a human has to store a new mandate")
	}
	if paramErr != nil {
		return pdp.Decision{}, false, g.refuseParameters(ctx, a, snap, t, d, paramErr)
	}
	decision := effective(d.Result)
	if decision == evaluator.Allow {
		// Executed as an allow, also when audit mode does not enforce a deny.
		return d, readable(snap, t), nil
	}
	known := decision != evaluator.Deny
	if action != "read" {
		known = readable(snap, t)
	}
	if decision == evaluator.Ask { // also a deny that requires a confirmation
		if known && g.cfg.Approvals != nil {
			return d, true, errAsk // the caller asks a human after checking the parameters
		}
		_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByApproval})
		if !known {
			return pdp.Decision{}, false, errors.New(codeNotFound)
		}
		return pdp.Decision{}, false, errors.New(codeApprovalRequired + ": this needs a confirmation, and nobody can be asked")
	}
	_ = g.record(ctx, a, d, true, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate})
	if !known {
		return pdp.Decision{}, false, errors.New(codeNotFound) // same answer as for an entity that does not exist
	}
	// A value outside the agent's limits: it learns them, in its own units.
	if d.Result.Reason == evaluator.ReasonNoMatch && parameters != nil && d.Former == "" {
		if text := limitsText(agentLimits(snap.Limits(entityID, action), d.Resource.Category, action, g.temperatureUnit())); text != "" {
			return pdp.Decision{}, false, errors.New(codeDenied + ": no_match: allowed only with " + text)
		}
	}
	return pdp.Decision{}, false, errors.New(codeDenied + ": " + string(d.Result.Reason))
}

// refuseParameters logs and answers a request whose parameters were refused before the
// evaluation (SPEC-v0 section 4.5): invalid_params naming the parameter, or unavailable
// while a temperature cannot be checked because the household's unit is not known yet.
// The entry has no evaluation, as none took place. An agent that may not read the
// entity gets not_found, as for a missing entity.
func (g *Gateway) refuseParameters(ctx context.Context, a agent.Agent, snap *pdp.Snapshot, t target, d pdp.Decision, paramErr error) error {
	code, cause := codeInvalidParams, codeInvalidParams
	switch {
	case errors.Is(paramErr, errTemperatureUnitUnknown):
		code, cause = codeUnavailable, errTemperatureUnitUnknown.Error()
	case !errors.Is(paramErr, errInvalidParams):
		// Checked values that the vocabulary cannot express: a bug; fail closed.
		g.cfg.Logger.Error("checked parameters not expressible in the vocabulary", "error", paramErr)
		code, cause = codeUnavailable, "parameters_unexpressible"
	}
	d.Parameters = nil
	_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusFailed, Error: cause})
	switch {
	case !readable(snap, t):
		return errors.New(codeNotFound)
	case code == codeInvalidParams:
		return paramErr // names the parameter, nothing internal
	default:
		return errors.New(code)
	}
}

// recordRateLimited logs at most one rate-limit refusal per agent and interval, so an
// agent cannot fill the audit log by exceeding its limit.
func (g *Gateway) recordRateLimited(ctx context.Context, a agent.Agent, d pdp.Decision) {
	now := g.cfg.Now()
	g.mu.Lock()
	last, seen := g.rateLimitLog[a.ClientID]
	if seen && now.Sub(last) < rateLimitLogInterval {
		g.mu.Unlock()
		return
	}
	g.rateLimitLog[a.ClientID] = now
	g.mu.Unlock()
	_ = g.record(ctx, a, d, false, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByRateLimit})
}

// record writes a decision entry; a failure is logged and returned.
func (g *Gateway) record(ctx context.Context, a agent.Agent, d pdp.Decision, withEvaluation bool, result audit.Result) error {
	return g.append(ctx, g.entry(a, d, withEvaluation, result))
}

// recordApproval writes a decision entry with the outcome of an approval request (empty
// if none was asked); the request ends in the journal with it. The journal never costs
// the entry: if ending the request in the entry's transaction fails, the entry is
// written without it and the request is ended on its own, both logged.
func (g *Gateway) recordApproval(ctx context.Context, a agent.Agent, d pdp.Decision, result audit.Result, appr approvalRef) error {
	ctx = context.WithoutCancel(ctx)
	e := g.approvalEntry(a, d, result, appr)
	g.flushDeferred(ctx)
	_, err := g.cfg.Audit.Append(ctx, e)
	if err != nil && e.Also != nil && (errors.Is(err, approval.ErrJournal) || errors.Is(err, intent.ErrStore)) {
		g.cfg.Logger.Error("request not ended with the audit entry, entry written without it", "error", err)
		e.Also = nil
		if _, err = g.cfg.Audit.Append(ctx, e); err == nil {
			if endErr := g.endNow(ctx, appr, result); endErr != nil {
				g.cfg.Logger.Error("request not ended; the next start records it again", "error", endErr)
			}
		}
	}
	if err != nil {
		g.cfg.Logger.Error("audit log write failed", "error", err)
		return err
	}
	return nil
}

// approvalEntry is the decision entry of an approval request that ends it in the
// journal, or of a direct execution that ends its intent (SPEC-v0 section 9).
func (g *Gateway) approvalEntry(a agent.Agent, d pdp.Decision, result audit.Result, appr approvalRef) audit.Entry {
	e := g.entry(a, d, true, result)
	e.Approval, e.ApprovalID = appr.approval, appr.id
	switch {
	case g.cfg.Journal != nil && appr.row != "":
		e.Also = g.cfg.Journal.End(appr.row, appr.approval, result)
	case g.cfg.Intents != nil && appr.intent != "":
		e.Also = g.cfg.Intents.End(appr.intent)
	}
	return e
}

// endNow ends the journal row or the intent of appr on its own, for when ending it with
// the audit entry failed.
func (g *Gateway) endNow(ctx context.Context, appr approvalRef, result audit.Result) error {
	switch {
	case g.cfg.Journal != nil && appr.row != "":
		return g.cfg.Journal.EndNow(ctx, appr.row, appr.approval, result)
	case g.cfg.Intents != nil && appr.intent != "":
		return g.cfg.Intents.EndNow(ctx, appr.intent)
	}
	return nil
}

// intend stores what is about to be executed before anything is dispatched (SPEC-v0
// section 9): a confirmed request is marked executing in the journal, a direct action
// enters the intent store and appr learns its ID. Without an intent store (tests), a
// direct action has no intent.
func (g *Gateway) intend(ctx context.Context, a agent.Agent, d pdp.Decision, appr *approvalRef) error {
	if appr.row != "" {
		return g.executing(ctx, *appr)
	}
	if g.cfg.Intents == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalTimeout)
	defer cancel()
	id, err := g.cfg.Intents.Begin(ctx, g.entry(a, d, true, audit.Result{}))
	if err != nil {
		return err
	}
	appr.intent = id
	return nil
}

// causeOf names what could not be written, for result.error: the approval journal, or
// the audit log (the intent store is part of it).
func causeOf(err error) string {
	if errors.Is(err, approval.ErrJournal) {
		return errJournal
	}
	return errLogUnwritable
}

// denyUnrecorded records a request that was not executed because its intent or its entry
// could not be written: denied by the audit log (SPEC-v0 section 9), with cause as the
// error. The entry ends the journal row or the intent with it. While denials wait for the
// log, a new one waits behind them, so that they are written in order; if the log cannot
// take it, it is kept, at most the newest maxDeferred, and written before the next entry
// that succeeds. The oldest denial beyond the bound is lost; its intent is ended if that
// still works, else the next start records it as outcome_unknown.
func (g *Gateway) denyUnrecorded(ctx context.Context, a agent.Agent, d pdp.Decision, appr approvalRef, cause string) {
	g.denyOrKeep(ctx, a, d, appr, audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByAudit, Error: cause})
}

// denyOrKeep records result, the refusal of a request whose intent may be stored already
// and that sent nothing, or keeps it until the log can be written (recordOrKeep).
func (g *Gateway) denyOrKeep(ctx context.Context, a agent.Agent, d pdp.Decision, appr approvalRef, result audit.Result) {
	g.recordOrKeep(ctx, a, d, appr, result, false)
}

// recordOrKeep records result, the end of a request whose intent may be stored already, or
// keeps it until the log can be written (denyUnrecorded). sent: the call went to Home
// Assistant, or may have; such an entry, if dropped beyond the bound, leaves its intent
// for the next start (outcome_unknown) rather than leaving no trace of the call.
func (g *Gateway) recordOrKeep(ctx context.Context, a agent.Agent, d pdp.Decision, appr approvalRef, result audit.Result, sent bool) {
	g.flushDeferred(ctx)
	g.deferMu.Lock()
	waiting := len(g.deferred) > 0
	g.deferMu.Unlock()
	if !waiting {
		if err := g.recordApproval(ctx, a, d, result, appr); err == nil {
			return
		}
	}
	den := deferredDenial{entry: g.approvalEntry(a, d, result, appr), appr: appr, result: result, sent: sent}
	var dropped *deferredDenial
	g.deferMu.Lock()
	if len(g.deferred) >= maxDeferred {
		dropped, g.deferred = &g.deferred[0], g.deferred[1:]
	}
	g.deferred = append(g.deferred, den)
	kept := len(g.deferred)
	g.deferMu.Unlock()
	if dropped != nil {
		g.cfg.Logger.Error("audit log unavailable; the oldest entry kept for it is lost (recorded as outcome_unknown at the next start unless its intent ends now)",
			"entity_id", dropped.entry.Request.Resource.EntityID, "result", dropped.result.Status, "error", dropped.result.Error)
		if !dropped.sent {
			_ = g.endNow(context.WithoutCancel(ctx), dropped.appr, dropped.result)
		}
	}
	g.cfg.Logger.Error("audit log unavailable; entry kept until it can be written", "entity_id", d.Resource.EntityID,
		"result", result.Status, "error", result.Error, "kept", kept, "since", g.cfg.Now().UTC().Format(time.RFC3339))
}

// flushDeferred writes the denials kept by denyUnrecorded, oldest first, and stops at the
// first that still cannot be written. One flusher runs at a time; it holds the mutex only
// to take and remove entries, never while writing, so that a slow write blocks no other
// request.
func (g *Gateway) flushDeferred(ctx context.Context) {
	g.deferMu.Lock()
	if g.flushing || len(g.deferred) == 0 {
		g.deferMu.Unlock()
		return
	}
	g.flushing = true
	g.deferMu.Unlock()
	defer func() {
		g.deferMu.Lock()
		g.flushing = false
		g.deferMu.Unlock()
	}()
	for {
		g.deferMu.Lock()
		if len(g.deferred) == 0 {
			g.deferMu.Unlock()
			return
		}
		den := g.deferred[0]
		g.deferMu.Unlock()
		if !g.writeDeferred(ctx, den) {
			return
		}
		g.deferMu.Lock()
		g.deferred = g.deferred[1:] // only the flusher removes, so the head is still den
		kept := len(g.deferred)
		g.deferMu.Unlock()
		g.cfg.Logger.Warn("denial recorded late: the audit log was unavailable", "entity_id", den.entry.Request.Resource.EntityID, "kept", kept)
	}
}

// writeDeferred writes one kept denial, in bounded time: with its journal row or intent
// ended in the same transaction; if only that part fails, without it, and the row or
// intent is ended on its own; an entry the log refuses as invalid is dropped and logged,
// so that it cannot block the ones behind it. It reports whether the next may follow.
func (g *Gateway) writeDeferred(ctx context.Context, den deferredDenial) bool {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalTimeout)
	defer cancel()
	_, err := g.cfg.Audit.Append(ctx, den.entry)
	switch {
	case err == nil:
		return true
	case errors.Is(err, audit.ErrInvalidEntry):
		g.cfg.Logger.Error("kept denial refused by the audit log, dropped", "error", err)
		if !den.sent {
			// A call that went out keeps its intent for the next start (recordOrKeep).
			_ = g.endNow(ctx, den.appr, den.result)
		}
		return true
	case den.entry.Also != nil && (errors.Is(err, approval.ErrJournal) || errors.Is(err, intent.ErrStore)):
		e := den.entry
		e.Also = nil
		if _, err := g.cfg.Audit.Append(ctx, e); err != nil {
			return false
		}
		if endErr := g.endNow(ctx, den.appr, den.result); endErr != nil {
			g.cfg.Logger.Error("kept denial written, its request not ended; the next start records it again", "error", endErr)
		}
		return true
	}
	return false
}

// executing marks a confirmed request as executing in the journal; nothing to do for an
// action without a journaled request.
func (g *Gateway) executing(ctx context.Context, appr approvalRef) error {
	if g.cfg.Journal == nil || appr.row == "" || appr.approval == nil {
		return nil
	}
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), journalTimeout)
	defer cancel()
	return g.cfg.Journal.Executing(ctx, appr.row, *appr.approval)
}

func (g *Gateway) append(ctx context.Context, e audit.Entry) error {
	g.flushDeferred(ctx)
	if _, err := g.cfg.Audit.Append(context.WithoutCancel(ctx), e); err != nil {
		g.cfg.Logger.Error("audit log write failed", "error", err)
		return err
	}
	return nil
}

func (g *Gateway) entry(a agent.Agent, d pdp.Decision, withEvaluation bool, result audit.Result) audit.Entry {
	e := audit.Entry{
		Event: audit.EventDecision,
		Agent: &audit.Agent{ClientID: a.ClientID, DisplayName: a.DisplayName},
		Request: &audit.Request{Time: d.Time, Timezone: d.TimeZone, Revoked: d.Status == evaluator.StatusRevoked,
			Resource: audit.Resource{EntityID: d.Resource.EntityID, Category: d.Resource.Category, Areas: d.Resource.Areas, Critical: d.Resource.Critical,
				CriticalStated: withEvaluation && d.Result.NotEnforced},
			Action: d.Action, Parameters: d.Parameters},
		Result: &result,
	}
	if withEvaluation {
		r := d.Result
		e.Evaluation = &audit.Evaluation{Decision: string(r.Decision), Reason: string(r.Reason), NotEnforced: r.NotEnforced}
		if r.RuleID != "" {
			e.Evaluation.RuleID = &r.RuleID
		}
		// confirm: true only with enforced: false (SPEC-v0 section 9.1).
		e.Evaluation.Confirm = r.NotEnforced && r.Confirm
		if (r.Decision == evaluator.Ask || e.Evaluation.Confirm) && r.Approval != nil {
			e.Evaluation.ApprovalTimeout = r.Approval.Timeout
		}
		switch {
		case r.MandateDigest != "":
			e.Mandate = &audit.Mandate{ID: d.MandateID, Digest: r.MandateDigest}
		case d.StoredDigest != "": // an invalid mandate: name the stored version that denied
			e.Mandate = &audit.Mandate{ID: d.MandateID, Digest: d.StoredDigest}
		}
	}
	return e
}

// stateOf is get_state's answer for the outcome of a read that needed a confirmation:
// the state read after it, or the pending (or retry) fields without a state.
func stateOf(out actionOut) stateOut {
	if out.Read != nil {
		return stateOut{EntityID: out.Read.EntityID, State: out.Read.State, Attributes: out.Read.Attributes, TemperatureUnit: out.Read.TemperatureUnit}
	}
	return stateOut{Status: out.Status, Phase: out.Phase, ApprovalID: out.ApprovalID, OpenUntil: out.OpenUntil, Next: out.Next,
		PollAgain: out.PollAgain, RetryAfter: out.RetryAfter, RetryAt: out.RetryAt}
}

// temperatureUnitOf is the unit of the temperatures of a device of the category: the
// household's unit for climate devices, the unit the gateway executes in, "" for every
// other category. The readings carry their unit in the contract too, but until #238
// step 4 agents are told only the household's.
func (g *Gateway) temperatureUnitOf(category string) string {
	if category != "climate" {
		return ""
	}
	return g.temperatureUnit()
}
