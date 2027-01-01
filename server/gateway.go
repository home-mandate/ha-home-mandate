// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"sync/atomic"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/api"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/ctwatch"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/mcp"
	"github.com/home-mandate/ha-home-mandate/internal/oauth"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/tlscert"
	"github.com/home-mandate/ha-home-mandate/internal/webui"
	"github.com/home-mandate/ha-home-mandate/platform"
)

type gateway struct {
	marks   *catalog.Marks
	renames *catalog.Renames
	moves   *catalog.AreaMoves
	state   *state
	people  *people.Directory
	logger  *slog.Logger
	catalog *catalog.Catalog
	// adapter connects the platform, parts are what it offers, its calls bounded (guard),
	// and host is the core as it sees it. notifier is parts.Notifier, never nil.
	adapter  platform.Adapter
	parts    platform.Parts
	host     *coreHost
	notifier platform.Notifier
	api      *api.Server
	// approvals asks humans; on shutdown its removals of notifications are waited for.
	approvals *approval.Service
	// mcp is the gateway for agents; on shutdown it settles what is under way first.
	mcp *mcp.Gateway
	// page is the link of a page of the UI inside the platform's own interface
	// (platform.Parts.Page); nil without.
	page func(path string) string

	bellClean sync.Once
	unsettled sync.Once // the log says once that a stop left something unsettled (settle)
	// background holds announcements started by the adapter's messages; they read the
	// database, so run waits for them before it returns.
	background sync.WaitGroup

	server   *http.Server
	listener net.Listener
	proxied  bool         // TLS ends at the reverse proxy in front (HM_PROXY)
	ingress  *http.Server // the UI behind Ingress; nil without HM_INGRESS_ADDR in container mode
	ingressL net.Listener
	uiProxy  netip.Addr       // the one address the UI behind Ingress serves; zero: nobody
	certs    *tlscert.Loader  // the MCP certificate; nil without TLS
	ct       *ctwatch.Watcher // Certificate Transparency monitoring; nil while it does not run
	// phones looks at the approvers after a change of the platform's channels.
	phones *phoneWatch
	// phonesSeen is what the last of these looks found.
	phonesSeen phoneLooks
	// notices tells the approvers what a restart ended.
	notices     *noticeSender
	noticeStore noticeStore
	// direct is the UI of direct mode on the MCP listener; nil while it is off. Set once in
	// newGateway, before the listener serves, so it needs no synchronization.
	direct http.Handler
}

// abandon gives up what a gateway that does not run holds: its addresses, which otherwise
// belong to the servers (stopServers), and what the API does outside its requests.
func (g *gateway) abandon() {
	if g.api != nil {
		g.api.Close()
	}
	for _, ln := range []net.Listener{g.listener, g.ingressL} {
		if ln != nil {
			_ = ln.Close()
		}
	}
}

// newGateway builds the gateway on adapter, which it does not start (run does), and its
// parts (platform.CheckAdapter). The core learns of the platform only through them and what
// the adapter tells the host.
func newGateway(ctx context.Context, s *state, adapter platform.Adapter, offers platform.Parts, logger *slog.Logger) (*gateway, error) {
	if source := s.persons.SignInSource(); adapter.Name() != source {
		return nil, fmt.Errorf("the adapter is %q, people sign in with %q", adapter.Name(), source)
	}
	g := &gateway{state: s, logger: logger, adapter: adapter, uiProxy: s.cfg.UIProxy, catalog: catalog.New(logger)}
	g.notices = newNoticeSender(g.announceRecovered)
	g.phones = newPhoneWatch(phoneLookEvery, func(ctx context.Context) bool {
		defer g.notices.try() // a phone may be there now that was not before
		// Without a connection no look is repeated: the next connection makes one.
		return g.lookAtPhones(ctx) || !g.host.connected()
	})
	g.host = newCoreHost(adapter.Name(), g.catalog, logger)
	g.parts = newGuard(g.host.gone, logger).parts(offers)
	if lacks := missingParts(offers); len(lacks) > 0 {
		logger.Info("the platform's adapter does not have every optional part", "adapter", adapter.Name(), "missing", lacks)
	}
	g.page, g.notifier = g.parts.Page, g.parts.Notifier
	if g.notifier == nil {
		g.notifier = noNotifier{}
	}
	if err := g.loadDirectory(ctx); err != nil {
		return nil, err
	}
	// The platform's people (#238 step 6): who is an administrator, names, the household.
	// One cache for the UI, the approvals, the monitoring and the authorization server.
	g.people = people.New(people.Config{Identity: g.parts.Identity, Service: g.serviceUser, Logger: logger})

	// The approval service and the API need each other: the API reads open requests and
	// takes answers, the service asks the API who is an administrator, whether the bell
	// is on, and tells it about new requests. Both exist before anything runs.
	// Until the API exists nobody is an administrator, the bell is off and nothing is
	// announced.
	var uiAPI atomic.Pointer[api.Server]
	g.approvals = g.newApprovals(&uiAPI)

	decider := pdp.New(pdp.Config{Principal: s.household, Mandates: s.mandates, Catalog: g.catalog, TimeZone: g.householdTimeZone,
		Ready: func() bool { return g.catalog.Ready() && g.householdTimeZone() != "" }})
	if s.cfg.PDPAddr != "" { // the AuthZEN endpoint for other gateways is opt-in
		addr, err := decider.ListenAndServe(ctx, s.cfg.PDPAddr)
		if err != nil {
			return nil, err
		}
		logger.Info("PDP listening on loopback", "addr", addr)
	}
	as, err := g.serveAgents(ctx, decider)
	if err != nil {
		return nil, err
	}
	if err := g.serveUI(ctx, as, &uiAPI); err != nil {
		g.abandon()
		return nil, err
	}
	g.connectHost()
	return g, nil
}

// missingParts names the optional parts p lacks: what the gateway does without.
func missingParts(p platform.Parts) []string {
	var missing []string
	for _, part := range []struct {
		name   string
		absent bool
	}{
		{"notifier", p.Notifier == nil}, {"board", p.Board == nil}, {"channels", p.Channels == nil}, {"frontend", p.Frontend == nil},
		{"sign-in", p.SignIn == nil}, {"page", p.Page == nil}, {"operations", len(p.Operations) == 0},
	} {
		if part.absent {
			missing = append(missing, part.name)
		}
	}
	return missing
}

// loadDirectory loads what the household decided about the resources of the directory.
func (g *gateway) loadDirectory(ctx context.Context) error {
	s := g.state
	// The entities the household marked as critical are part of the resource directory.
	marks, err := catalog.LoadMarks(ctx, s.store.DB())
	if err != nil {
		return err
	}
	// Every change of the directory is an audit entry (SPEC-v0 section 11.4).
	marks.SetRecorder(s.log)
	g.catalog.SetMarks(marks)
	g.marks = marks
	// Renames a human has not resolved keep the rules on the former IDs in force.
	renames, err := catalog.LoadRenames(ctx, s.store.DB())
	if err != nil {
		return err
	}
	renames.SetRecorder(s.log)
	renames.SetLogger(g.logger)
	renames.SetRelevance(s.mandates.Named)
	g.catalog.SetAliases(renames)
	g.renames = renames
	// Devices that change their areas are reported until a human looked (SPEC-v0 section 3.4).
	g.moves, err = catalog.LoadAreaMoves(ctx, s.store.DB())
	return err
}

// newApprovals returns the service that asks humans over the adapter's notifications.
func (g *gateway) newApprovals(uiAPI *atomic.Pointer[api.Server]) *approval.Service {
	s := g.state
	// The approvers see the platform's phones (#297): which device is behind a stored
	// service, bound at its first resolution if exactly one phone has it; a phone whose
	// service changes gets nothing until an administrator chooses it again.
	if g.parts.Channels != nil {
		s.approvers.SetResolver(g.adapter.Name(), g.parts.Channels.Resolve, g.logger)
	}
	return approval.New(approval.Config{Approvers: s.approvers, Notifier: g.notifier, Language: g.householdLanguage,
		MaxTimeout: s.cfg.ApprovalTimeout, ServiceUser: g.serviceUser, Logger: g.logger,
		IsAdmin: func(ctx context.Context, user string) (bool, error) {
			if a := uiAPI.Load(); a != nil {
				return a.IsAdmin(ctx, user)
			}
			return false, errors.New("starting")
		},
		Bell: g.parts.Board,
		BellEnabled: func() bool {
			a := uiAPI.Load()
			return a != nil && a.BellEnabled()
		},
		App: s.cfg.InPlatform, RequestAddress: g.requestAddress, TapTarget: g.requestAddress,
		OnOpened: func(o approval.Open) {
			if a := uiAPI.Load(); a != nil {
				a.ApprovalOpened(o)
			}
		},
		Journal: s.journal, Clearer: g.notifier})
}

// execution is the adapter's executor as the gateway for agents calls it.
type execution struct {
	platform.Executor
	connected func() bool
}

// Connected tells whether the platform is connected.
func (e execution) Connected() bool { return e.connected() }

// serveAgents makes the MCP endpoint and, with a public URL and a platform people can sign
// in with, the authorization server (nil without), and opens their listener.
func (g *gateway) serveAgents(ctx context.Context, decider *pdp.PDP) (*oauth.Server, error) {
	s, logger := g.state, g.logger
	resource, metadata := "", ""
	if s.cfg.PublicURL != "" {
		resource, metadata = s.cfg.PublicURL+mcp.Path, s.cfg.PublicURL+"/.well-known/oauth-protected-resource"+mcp.Path
	}
	// One verifier for the token endpoint and the MCP endpoint: one nonce key, one replay cache.
	proofs := dpop.NewVerifier(time.Now)
	// The core sends commands; the adapter narrows them against its directory and calls
	// the platform (#238 step 3).
	g.mcp = mcp.New(mcp.Config{Resource: resource, ResourceMetadataURL: metadata, Agents: s.agents, PDP: decider, Catalog: g.catalog,
		HA:              execution{g.parts.Executor, g.host.connected},
		TemperatureUnit: g.temperatureUnit, TimeZone: g.householdTimeZone, ServiceUser: g.host.confirmedOwn,
		Limiter: restoredLimiter(ctx, s.log, time.Now, logger), ApprovalLimit: s.cfg.ApprovalTimeout, ApprovalWait: s.cfg.ApprovalWait, Clock: s.log, Audit: s.log, Approvals: g.approvals, Journal: s.journal, Intents: s.intents, Keys: s.intents, Logger: logger, Version: s.program.Version,
		DPoPMode: dpop.Mode(s.cfg.DPoP), DPoP: proofs})
	as, handler, err := withOAuth(s, g.parts.SignIn, g.mcp.Handler(), http.HandlerFunc(g.serveDirect), resource, proofs, g.people, logger)
	if err != nil {
		return nil, err
	}
	if s.cfg.Proxy.IsValid() {
		handler, g.proxied = onlyProxy(s.cfg.Proxy, handler, time.Now, logger), true
	}
	g.server = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: writeTimeout(s.cfg.ApprovalWait), IdleTimeout: 120 * time.Second, MaxHeaderBytes: 16 << 10,
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
	g.listener, g.certs, err = listen(s.cfg, g.server, time.Now, logger)
	return as, err
}

// serveUI makes the API with everything the UI shows, stores it in uiAPI and opens the
// UI's listener.
func (g *gateway) serveUI(ctx context.Context, as *oauth.Server, uiAPI *atomic.Pointer[api.Server]) error {
	s := g.state
	cfg, err := g.uiConfig(as, uiAPI)
	if err != nil {
		return err
	}
	g.api = api.New(cfg)
	if as != nil {
		// The consent page shows who may approve, as the pairing in the UI does.
		as.SetApprovers(g.api)
	}
	if h := g.api.DirectHandler(); h != nil {
		g.direct = h
		g.logger.Info("UI in direct mode", "url", g.uiAddress())
	}
	g.followDirectory(ctx)
	if err := g.api.LoadSettings(ctx); err != nil {
		return err
	}
	uiAPI.Store(g.api)
	s.log.OnCommit(g.api.AuditCommitted)
	return g.listenIngress()
}

func (g *gateway) uiConfig(as *oauth.Server, uiAPI *atomic.Pointer[api.Server]) (api.Config, error) {
	s := g.state
	ct, err := g.newCTWatch(uiAPI, g.logger)
	if err != nil {
		return api.Config{}, err
	}
	g.ct = ct.watcher
	cfg := api.Config{Proxy: g.uiProxy, Store: s.store, Log: s.log, Agents: s.agents, Mandates: s.mandates, Admission: s.admission,
		Approvers: s.approvers, Persons: s.persons, Approvals: g.approvals, Closed: s.journal, People: g.people, Frontend: g.parts.Frontend, Channels: g.parts.Channels, Notifier: g.parts.Notifier, Catalog: g.catalog, Marks: g.marks, Renames: g.renames, AreaMoves: g.moves, Status: g.status, UI: webui.Handler(),
		Principal: s.household, Mode: s.cfg.Mode, Version: s.program.Version, Commit: s.program.Commit, Retention: retention, Operations: g.parts.Operations,
		ApprovalTimeout: s.cfg.ApprovalTimeout, TLS: g.tlsStatus, Logger: g.logger}
	if as != nil {
		cfg.Pairing = as
	}
	cfg.CTState, cfg.CTReason = ct.state, ct.reason
	if ct.watcher != nil {
		cfg.CT = ct.watcher
	}
	if directMode(s.cfg, g.certs) && g.parts.SignIn != nil {
		signIn, err := g.parts.SignIn(api.DirectCallbackPath)
		if err != nil {
			return api.Config{}, err
		}
		cfg.Direct, cfg.DirectUI, cfg.PublicURL = signIn, webui.DirectHandler(), s.cfg.PublicURL
	}
	// The MCP address is taken from the configuration only, never from a request header.
	if (g.server.TLSConfig != nil || s.cfg.Proxy.IsValid()) && s.cfg.PublicURL != "" {
		cfg.MCPURL = s.cfg.PublicURL + mcp.Path
	}
	return cfg, nil
}

// followDirectory acts on every snapshot the catalog took: renames, moves, the UI.
func (g *gateway) followDirectory(ctx context.Context) {
	// Many renames in an hour hint at a broken integration: the approvers are told.
	approvers := approverAnchor{approvers: g.state.approvers, notify: g.notifier.Send, language: g.householdLanguage}
	flood := &floodNotice{now: time.Now, tell: func(ctx context.Context, count int) error {
		return approvers.tell(ctx, i18n.RenameFloodTitle, i18n.RenameFloodMessage, i18n.Args{"count": fmt.Sprint(count)})
	}}
	g.catalog.OnRefresh(func(renames []catalog.Rename) {
		if ctx.Err() != nil {
			return // the gateway stops: the next start sees the change
		}
		if err := g.moves.Observe(ctx, g.catalog.All()); err != nil && ctx.Err() == nil {
			g.logger.Error("area moves not stored", "error", err)
		}
		directoryChanged(ctx, g.logger, g.marks, g.renames, flood, func() {
			g.api.DevicesChanged()
			// Whether storing renames fails is part of the system status.
			g.api.SystemChanged()
		}, renames)
	})
}

// connectHost tells the host whom the adapter's messages go to. One answer goes to
// everyone who asked people something; only approval requests are sent again after a
// dismissal.
func (g *gateway) connectHost() {
	h := g.host
	h.answers, h.dismissals = []func(platform.Answer){g.approvals.Answered}, []func(platform.Dismissal){g.approvals.Dismissed}
	if g.ct != nil {
		h.answers = append(h.answers, g.ct.Answered)
	}
	h.channelsChanged = g.phones.changed
	h.zoneRead = g.recordTimeZone
	h.ready, h.disconnected = g.connected, g.approvals.Disconnected
	h.changed = (&announcer{background: &g.background, tell: g.api.SystemChanged}).changed
}

func (g *gateway) householdTimeZone() string { return g.host.facts().home.TimeZone }

// temperatureUnit is the unit of temperatures on the platform; empty until the household
// was read.
func (g *gateway) temperatureUnit() string { return g.host.unit(platform.UnitTemperature) }

// householdLanguage is the language of approval requests for approvers without their
// own setting (decision 5: Home Assistant does not reveal a user's language).
func (g *gateway) householdLanguage() i18n.Lang { return i18n.Pick(g.host.facts().home.Language) }

// serviceUser is the gateway's own account on the platform, which never approves, also one
// told on an earlier connection. Requests are decided with coreHost.confirmedOwn.
func (g *gateway) serviceUser() string { return g.host.facts().own }

// status is the gateway's state for the UI.
func (g *gateway) status() api.Status {
	f := g.host.facts()
	return api.Status{HAConnected: f.connected, HASince: f.since, HAVersion: f.home.Version, ServiceUser: f.own,
		TimeZone: f.home.TimeZone, Language: f.home.Language, Country: f.home.Country, Units: f.home.Units}
}

// recordTimeZone: the household's time zone decides every time condition, so a change is
// recorded (SPEC-v0 section 9.2). It cannot stop the gateway; a failed write is logged,
// unless the connection is over: the next one tells the zone again.
func (g *gateway) recordTimeZone(ctx context.Context, zone string) {
	if g.state.log == nil {
		return
	}
	if err := g.state.log.RecordSetting(ctx, audit.SettingTimezone, zone); err != nil {
		failed(ctx, g.logger, slog.LevelWarn, "cannot record a change of the time zone in the audit log", "error", err)
	}
}
