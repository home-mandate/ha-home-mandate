// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"crypto/tls"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"maps"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/api"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/ctwatch"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/mcp"
	"github.com/home-mandate/ha-home-mandate/internal/oauth"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/tlscert"
	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/internal/webui"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/spec/ratelimit"
)

const (
	catalogDebounce = 500 * time.Millisecond
	retention       = 30 * 24 * time.Hour
	retentionEvery  = 24 * time.Hour
	shutdownTimeout = 5 * time.Second
	minWriteTimeout = 60 * time.Second
	approvalSlack   = 30 * time.Second
	bellCleanup     = 10 * time.Second
	// clearDrain bounds the wait on shutdown for removals of notifications of ended
	// approval requests, while Home Assistant's client still runs.
	clearDrain = 2 * time.Second
	// configRetryMin and configRetryMax bound the wait between attempts to read Home
	// Assistant's configuration and Home-Mandate's own user; nothing is decided without.
	configRetryMin = time.Second
	configRetryMax = time.Minute
	// catalogPoll is how often a reconnect looks whether the catalog is back.
	catalogPoll = 500 * time.Millisecond
)

// maxActionsPerHour is the highest rate limit a mandate can set (limits.max_actions_per_hour,
// SPEC-v0 section 3.1). A restore keeps that many requests for each key: enough for any
// limit, and still bounded.
const maxActionsPerHour = 1000

// registryEvents keep the catalog current (ARCHITECTURE section 11.2).
var registryEvents = []string{"entity_registry_updated", "device_registry_updated", "area_registry_updated", "floor_registry_updated"}

// restoredLimiter returns the rate limiter filled with the requests of the last hour
// from the audit log, so that a restart does not hand every agent a fresh limit
// (SPEC-v0 section 11.2). If the log cannot be read, the limiter starts empty.
func restoredLimiter(ctx context.Context, log *audit.Log, now func() time.Time, logger *slog.Logger) *ratelimit.Limiter {
	limiter := ratelimit.New(now)
	requests, err := log.RequestsSince(ctx, now().Add(-ratelimit.Window), pdp.RateKey)
	if err != nil {
		logger.Warn("cannot restore the rate limits from the audit log", "error", err)
		return limiter
	}
	for key, times := range requests {
		limiter.Restore(key, times, maxActionsPerHour)
	}
	return limiter
}

// serve runs the gateway until ctx ends. It refuses to start with a broken audit log
// and ends with exitFailure when Home Assistant rejects the access token.
func serve(ctx context.Context, e env) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // also stops what a failed start-up already started
	uid, gid := os.Getuid(), os.Getgid()
	// Until the configuration names the log level, errors that stop the start are logged
	// by a bootstrap logger in the same JSON format as everything after (issue #32).
	boot := slog.New(slog.NewJSONHandler(e.stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(config.Env{Getenv: e.getenv, ReadFile: e.readFile, Stat: e.stat, Unsetenv: e.unsetenv})
	if err != nil {
		boot.Error("invalid configuration", "error", config.Reason(permissionHint(err, uid, gid)))
		return exitFailure
	}
	if cfg, err = appHomeAssistant(ctx, cfg, coreInfo); err != nil {
		if errors.Is(err, config.ErrInvalid) {
			boot.Error("invalid configuration", "error", config.Reason(err))
		} else {
			boot.Error("cannot ask the Supervisor how Home Assistant is reached", "error", err)
		}
		return exitFailure
	}
	s, err := openStore(ctx, cfg.DataDir)
	if ctx.Err() != nil {
		return exitOK // stopped during start-up
	}
	if err != nil {
		boot.Error("cannot open the data store", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	defer s.store.Close()
	s.cfg = cfg
	if err := attachSigner(ctx, s, cfg.DataDir, e.getenv, true); err != nil {
		boot.Error("cannot open the audit checkpoint key", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	logger := slog.New(slog.NewJSONHandler(e.stderr, &slog.HandlerOptions{Level: s.cfg.LogLevel}))
	s.admission.SetLogger(logger)
	if warning := rootWarning(cfg.Mode, uid); warning != "" {
		logger.Warn(warning)
	}

	// A log an earlier version wrote no longer verifies once the audit schema changed
	// (sets of areas): it is archived unchanged next to the database and truncated.
	var archive string
	archived, err := s.log.ArchiveLegacy(ctx, func() (io.WriteCloser, error) {
		w, name, err := newArchive(cfg.DataDir, time.Now())
		archive = name
		return w, err
	}, audit.Actor{Kind: audit.ActorSystem, ID: "upgrade"})
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot archive the audit log of an earlier version", "error", err)
	} else if archived > 0 {
		logger.Warn("audit log of an earlier version archived and truncated", "entries", archived, "archive", archive)
	}
	// A stop signal during start-up cancels ctx and makes the step in progress fail; that
	// is a clean stop, not a failed start.
	r, err := s.log.Verify(ctx)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil || !r.Valid && r.Truncation != audit.TruncationUnanchored {
		logger.Error("audit log is broken, not starting", "broken_at", r.BrokenAt, "truncation", r.Truncation, "error", err)
		return exitFailure
	}
	recordSettings(ctx, s.log, cfg, s.signer, logger)
	if r.Truncation == audit.TruncationUnanchored {
		// Without any checkpoint it cannot be told from a truncation of an old version; the
		// UI shows it as a broken chain.
		logger.Error("audit log beginning deleted without a verified checkpoint", "first_seq", r.FirstSeq)
	}
	n, err := s.log.IndexSearch(ctx)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot index the audit log for the search", "error", err)
		return exitFailure
	}
	if n > 0 {
		logger.Info("audit log indexed for the search", "entries", n)
	}
	// Approval requests a previous process left end before any agent can call.
	s.journal = approval.NewJournal(s.store.DB(), logger)
	err = recoverApprovals(ctx, s.journal, s.log, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot end the approval requests of the previous run, not starting", "error", err)
		return exitFailure
	}
	// Executions a previous process started without recording their end (SPEC-v0
	// section 9): recorded as outcome_unknown before any agent can call.
	s.intents = intent.New(s.store.DB(), logger)
	err = recoverIntents(ctx, s.intents, s.log, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot record the executions of the previous run, not starting", "error", err)
		return exitFailure
	}
	g, err := newGateway(ctx, s, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot start", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	return g.run(ctx)
}

// recoverApprovals ends what the approval journal holds of a previous process (SPEC-v0
// section 11.1 item 9): waiting requests as cancelled/interrupted, executions under way
// as failed/outcome_unknown, each with its audit entry; nothing is executed or reopened.
// The approvers are told once Home Assistant is connected (announceRecovered).
func recoverApprovals(ctx context.Context, journal *approval.Journal, log *audit.Log, logger *slog.Logger) error {
	r, err := journal.Recover(ctx, log)
	if err != nil {
		return err
	}
	if r.Interrupted > 0 || r.Unknown > 0 {
		logger.Warn("approval requests ended by the restart", "waiting", r.Interrupted, "executing", r.Unknown)
	}
	if _, err := journal.Expire(ctx); err != nil {
		logger.Error("deleting ended approval requests failed", "error", err)
	}
	return nil
}

// recoverIntents records every direct execution a previous process started and did not
// record as failed/outcome_unknown (SPEC-v0 sections 9 and 11.1 item 9); the command may
// have reached Home Assistant, and nothing is repeated.
func recoverIntents(ctx context.Context, intents *intent.Store, log *audit.Log, logger *slog.Logger) error {
	n, err := intents.Recover(ctx, log)
	if err != nil {
		return err
	}
	if n > 0 {
		logger.Warn("executions ended by the restart, outcome unknown", "executions", n)
	}
	return nil
}

type gateway struct {
	marks   *catalog.Marks
	renames *catalog.Renames
	moves   *catalog.AreaMoves
	state   *state
	people  *people.Directory
	logger  *slog.Logger
	client  *hass.Client
	catalog *catalog.Catalog
	// directory is the Home Assistant adapter that fills the catalog's directory.
	directory *hass.Directory
	api       *api.Server
	// approvals asks humans; on shutdown its removals of notifications are waited for.
	approvals *approval.Service
	// mcp is the gateway for agents; on shutdown it settles what is under way first.
	mcp      *mcp.Gateway
	timeZone atomic.Value  // string; empty until Home Assistant answered get_config
	language atomic.Value  // string; household language from get_config
	self     atomic.Value  // string; Home-Mandate's own Home Assistant user
	retryMin time.Duration // first wait before the configuration is read again
	// slug is the app's slug from the Supervisor, "" in container mode or when it could
	// not be read; it names the panel a notification's tap opens.
	slug string

	mu        sync.Mutex
	haSince   time.Time // when the connection was made or lost
	haVersion string
	country   string // household country from get_config; decides the UI's first weekday
	units     map[string]string
	bellClean sync.Once
	announce  sync.Once
	// background holds announcements started by Home Assistant's callbacks; they read the
	// database, so run waits for them before it returns.
	background sync.WaitGroup

	server   *http.Server
	listener net.Listener
	proxied  bool         // TLS ends at the reverse proxy in front (HM_PROXY)
	ingress  *http.Server // the UI behind Ingress; nil without HM_INGRESS_ADDR in container mode
	ingressL net.Listener
	certs    *tlscert.Loader  // the MCP certificate; nil without TLS
	ct       *ctwatch.Watcher // Certificate Transparency monitoring; nil while it does not run
	// phones looks at the approvers after a change of Home Assistant's phones.
	phones *phoneWatch
	// phonesSeen is what the last of these looks found.
	phonesSeen phoneLooks
	// direct is the UI of direct mode on the MCP listener; nil while it is off. Set once in
	// newGateway, before the listener serves, so it needs no synchronization.
	direct http.Handler
}

func newGateway(ctx context.Context, s *state, logger *slog.Logger) (*gateway, error) {
	g := &gateway{state: s, logger: logger, haSince: time.Now(), retryMin: configRetryMin}
	g.timeZone.Store("")
	g.language.Store("")
	g.self.Store("")
	g.phones = newPhoneWatch(phoneLookEvery, g.lookAtPhones)
	if s.cfg.Mode == config.ModeApp {
		g.slug = lookUpSlug(ctx, s.cfg, logger)
	}
	client, err := hass.New(hass.Config{URL: s.cfg.HAURL, Token: s.cfg.HAToken, RootCAs: s.cfg.HARootCAs, Plaintext: s.cfg.HAPlaintext, Logger: logger,
		OnConnect: g.onConnect, OnDisconnect: g.onDisconnect, OnPhonesChanged: g.phones.changed})
	if err != nil {
		return nil, err
	}
	g.client = client
	g.catalog = catalog.New(logger)
	// The adapter reads the directory and the states and sends both to the catalog
	// through the platform contract (#238).
	g.directory = hass.NewDirectory(hass.DirectoryConfig{Source: client, TemperatureUnit: g.temperatureUnit,
		Debounce: catalogDebounce, Running: haStarted(client, logger), Logger: logger})
	// The entities the household marked as critical are part of the resource directory.
	marks, err := catalog.LoadMarks(ctx, s.store.DB())
	if err != nil {
		return nil, err
	}
	// Every change of the directory is an audit entry (SPEC-v0 section 11.4).
	marks.SetRecorder(s.log)
	g.catalog.SetMarks(marks)
	g.marks = marks
	// Renames a human has not resolved keep the rules on the former IDs in force.
	renames, err := catalog.LoadRenames(ctx, s.store.DB())
	if err != nil {
		return nil, err
	}
	renames.SetRecorder(s.log)
	renames.SetLogger(logger)
	renames.SetRelevance(s.mandates.Named)
	g.catalog.SetAliases(renames)
	g.renames = renames
	// Devices that change their areas are reported until a human looked (SPEC-v0 section 3.4).
	if g.moves, err = catalog.LoadAreaMoves(ctx, s.store.DB()); err != nil {
		return nil, err
	}
	for _, event := range append([]string{hass.EventStateChanged}, registryEvents...) {
		if _, err := client.SubscribeEvents(ctx, event, hass.Required, g.directoryEvent); err != nil {
			return nil, fmt.Errorf("subscribe %s: %w", event, err)
		}
	}

	// The approval service and the API need each other: the API reads open requests and
	// takes answers, the service asks the API who is an administrator, whether the bell
	// is on, and tells it about new requests. Both exist before anything runs.
	// Until the API exists nobody is an administrator, the bell is off and nothing is
	// announced; Home Assistant events may arrive before newGateway returns.
	var uiAPI atomic.Pointer[api.Server]
	// The approvers see Home Assistant's phones (#297): which device is behind a stored
	// service, bound at its first resolution if exactly one phone has it; a phone whose
	// service changes gets nothing until an administrator chooses it again.
	s.approvers.SetResolver(hass.AdapterName, client.Phones().Resolve, logger)
	// The platform's people (#238 step 6): who is an administrator, names, the household.
	// One cache for the UI, the approvals, the monitoring and the authorization server.
	g.people = people.New(people.Config{Identity: client.Identity(), Service: g.serviceUser, Logger: logger})
	approvals := approval.New(approval.Config{Approvers: s.approvers, Notifier: client.Push(), Language: g.householdLanguage,
		MaxTimeout: s.cfg.ApprovalTimeout, ServiceUser: g.serviceUser, Logger: logger,
		IsAdmin: func(ctx context.Context, user string) (bool, error) {
			if a := uiAPI.Load(); a != nil {
				return a.IsAdmin(ctx, user)
			}
			return false, errors.New("starting")
		},
		Bell: client.Bell(),
		BellEnabled: func() bool {
			a := uiAPI.Load()
			return a != nil && a.BellEnabled()
		},
		App: s.cfg.Mode == config.ModeApp, RequestAddress: g.requestAddress, TapTarget: g.requestAddress,
		OnOpened: func(o approval.Open) {
			if a := uiAPI.Load(); a != nil {
				a.ApprovalOpened(o)
			}
		},
		Journal: s.journal, Clearer: client.Push()})
	g.approvals = approvals
	if _, err := client.SubscribeEvents(ctx, hass.EventMobileAppNotificationAction, hass.Optional, hass.Answers(approvals)); err != nil {
		return nil, fmt.Errorf("subscribe %s: %w", hass.EventMobileAppNotificationAction, err)
	}
	if _, err := client.SubscribeEvents(ctx, hass.EventMobileAppNotificationCleared, hass.Optional, hass.Dismissals(approvals)); err != nil {
		return nil, fmt.Errorf("subscribe %s: %w", hass.EventMobileAppNotificationCleared, err)
	}

	decider := pdp.New(pdp.Config{Principal: s.household, Mandates: s.mandates, Catalog: g.catalog, TimeZone: g.householdTimeZone,
		Ready: func() bool { return g.catalog.Ready() && g.householdTimeZone() != "" }})
	if s.cfg.PDPAddr != "" { // the AuthZEN endpoint for other gateways is opt-in
		addr, err := decider.ListenAndServe(ctx, s.cfg.PDPAddr)
		if err != nil {
			return nil, err
		}
		logger.Info("PDP listening on loopback", "addr", addr)
	}

	resource, metadata := "", ""
	if s.cfg.PublicURL != "" {
		resource, metadata = s.cfg.PublicURL+mcp.Path, s.cfg.PublicURL+"/.well-known/oauth-protected-resource"+mcp.Path
	}
	// One verifier for the token endpoint and the MCP endpoint: one nonce key, one replay cache.
	proofs := dpop.NewVerifier(time.Now)
	// The core sends commands; the adapter narrows them against its directory and calls
	// Home Assistant (#238 step 3).
	executor := hass.NewExecutor(hass.ExecutorConfig{Calls: client, Resources: g.directory, TemperatureUnit: g.temperatureUnit})
	gw := mcp.New(mcp.Config{Resource: resource, ResourceMetadataURL: metadata, Agents: s.agents, PDP: decider, Catalog: g.catalog, HA: executor,
		TemperatureUnit: g.temperatureUnit, TimeZone: g.householdTimeZone, ServiceUser: g.serviceUser,
		Limiter: restoredLimiter(ctx, s.log, time.Now, logger), ApprovalLimit: s.cfg.ApprovalTimeout, ApprovalWait: s.cfg.ApprovalWait, Clock: s.log, Audit: s.log, Approvals: approvals, Journal: s.journal, Intents: s.intents, Keys: s.intents, Logger: logger, Version: version,
		DPoPMode: s.cfg.DPoP, DPoP: proofs})
	g.mcp = gw
	as, handler, err := withOAuth(s, gw.Handler(), http.HandlerFunc(g.serveDirect), resource, proofs, g.people, logger)
	if err != nil {
		return nil, err
	}
	if s.cfg.Proxy.IsValid() {
		handler, g.proxied = onlyProxy(s.cfg.Proxy, handler, time.Now, logger), true
	}
	g.server = &http.Server{Handler: handler, ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		WriteTimeout: writeTimeout(s.cfg.ApprovalWait), IdleTimeout: 120 * time.Second, MaxHeaderBytes: 16 << 10,
		ErrorLog: slog.NewLogLogger(logger.Handler(), slog.LevelWarn)}
	if g.listener, g.certs, err = listen(s.cfg, g.server, time.Now, logger); err != nil {
		return nil, err
	}

	ct, err := g.newCTWatch(ctx, client, &uiAPI, logger)
	if err != nil {
		g.listener.Close()
		return nil, err
	}
	g.ct = ct.watcher
	apiCfg := api.Config{Proxy: trustedProxy(ctx, s.cfg, lookupHost, logger), Store: s.store, Log: s.log, Agents: s.agents, Mandates: s.mandates, Admission: s.admission,
		Approvers: s.approvers, Persons: s.persons, Approvals: approvals, Closed: s.journal, People: g.people, Frontend: hass.Ingress{}, Channels: client.Phones(), Notifier: client.Push(), Catalog: g.catalog, Marks: g.marks, Renames: g.renames, AreaMoves: g.moves, Status: g.status, UI: webui.Handler(),
		Principal: s.household, Mode: string(s.cfg.Mode), Version: version, Commit: commit, Retention: retention,
		ApprovalTimeout: s.cfg.ApprovalTimeout, TLS: g.tlsStatus, Logger: logger}
	if as != nil {
		apiCfg.Pairing = as
	}
	apiCfg.CTState, apiCfg.CTReason = ct.state, ct.reason
	if ct.watcher != nil {
		apiCfg.CT = ct.watcher
	}
	if directMode(s.cfg, g.certs) {
		signIn, err := hass.NewSignIn(hass.SignInConfig{PublicURL: s.cfg.PublicURL, BrowserURL: s.cfg.HABrowserURL,
			HTTPURL: s.cfg.HAHTTPURL, WebSocketURL: userURL(s.cfg), Roots: s.cfg.HARootCAs, Plaintext: s.cfg.HAPlaintext, ServerName: s.cfg.HAServerName, Callback: api.DirectCallbackPath})
		if err != nil {
			return nil, err
		}
		apiCfg.Direct, apiCfg.DirectUI, apiCfg.PublicURL = signIn, webui.DirectHandler(), s.cfg.PublicURL
	}
	// The MCP address is taken from the configuration only, never from a request header.
	if (g.server.TLSConfig != nil || s.cfg.Proxy.IsValid()) && s.cfg.PublicURL != "" {
		apiCfg.MCPURL = s.cfg.PublicURL + mcp.Path
	}
	g.api = api.New(apiCfg)
	if as != nil {
		// The consent page shows who may approve, as the pairing in the UI does.
		as.SetApprovers(g.api)
	}
	if h := g.api.DirectHandler(); h != nil {
		g.direct = h
		logger.Info("UI in direct mode", "url", g.uiAddress())
	}
	// Many renames in an hour hint at a broken integration: the approvers are told.
	approvers := approverAnchor{approvers: s.approvers, notify: client.Push().Send, language: g.householdLanguage}
	flood := &floodNotice{now: time.Now, tell: func(ctx context.Context, count int) error {
		return approvers.tell(ctx, i18n.RenameFloodTitle, i18n.RenameFloodMessage, i18n.Args{"count": fmt.Sprint(count)})
	}}
	g.catalog.OnRefresh(func(renames []catalog.Rename) {
		if err := g.moves.Observe(ctx, g.catalog.All()); err != nil && ctx.Err() == nil {
			logger.Error("area moves not stored", "error", err)
		}
		directoryChanged(ctx, logger, g.marks, g.renames, flood, func() {
			g.api.DevicesChanged()
			// Whether storing renames fails is part of the system status.
			g.api.SystemChanged()
		}, renames)
	})
	if err := g.api.LoadSettings(ctx); err != nil {
		g.listener.Close()
		return nil, err
	}
	uiAPI.Store(g.api)
	s.log.OnCommit(g.api.AuditCommitted)
	if err := g.listenIngress(); err != nil {
		g.listener.Close()
		return nil, err
	}
	return g, nil
}

// listenIngress opens the listener of the UI: always in app mode (:8099), in container
// mode only with HM_INGRESS_ADDR (decision U3). Whatever the address, the API serves only
// the Supervisor (172.30.32.2). It has no write timeout: the event stream stays open;
// every API request has its own time limit.
func (g *gateway) listenIngress() error {
	addr := g.state.cfg.IngressAddr
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("ingress listener: %w", err)
	}
	g.ingressL = ln
	g.ingress = &http.Server{Handler: g.api.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: slog.NewLogLogger(g.logger.Handler(), slog.LevelWarn)}
	g.logger.Info("UI listening for Ingress", "addr", ln.Addr().String())
	return nil
}

// lookupHost resolves a host name; replaced in tests.
var lookupHost = func(ctx context.Context, host string) ([]netip.Addr, error) {
	return net.DefaultResolver.LookupNetIP(ctx, "ip", host)
}

// supervisorLookup bounds the start-up check of the Supervisor's address.
const supervisorLookup = 5 * time.Second

// trustedProxy is the one address the UI listener serves (decision U2). In app mode that
// is the Supervisor's fixed address; the Supervisor also names itself "supervisor" in
// every app's hosts file, and if that name does not lead to the same address the UI stays
// locked: a change in Home Assistant OS is noticed, never followed blindly.
func trustedProxy(ctx context.Context, cfg config.Config, lookup func(context.Context, string) ([]netip.Addr, error), logger *slog.Logger) netip.Addr {
	if cfg.Mode != config.ModeApp {
		return cfg.IngressProxy
	}
	ctx, cancel := context.WithTimeout(ctx, supervisorLookup)
	defer cancel()
	addrs, err := lookup(ctx, "supervisor")
	for _, a := range addrs {
		if err == nil && a.Unmap() == cfg.IngressProxy {
			return cfg.IngressProxy
		}
	}
	logger.Error("the Supervisor is not at the address the UI trusts, the UI stays locked",
		"expected", cfg.IngressProxy.String(), "found", fmt.Sprint(addrs), "error", err)
	return netip.Addr{}
}

// tlsStatus reports the MCP endpoint's certificate for the UI, and whether TLS ends at
// the reverse proxy in front.
func (g *gateway) tlsStatus() api.TLSStatus {
	if g.certs == nil {
		return api.TLSStatus{Proxy: g.proxied}
	}
	until, err := g.certs.Status()
	return api.TLSStatus{Present: true, ValidUntil: until, RenewalFailed: err != nil, Proxy: g.proxied}
}

// directMode tells whether the UI is served on the MCP listener with Home-Mandate's own
// sign-in (ARCHITECTURE section 12): in container mode with TLS, of its own or ended by
// the reverse proxy (HM_PROXY), and an https public URL, which secure cookies and
// Sec-Fetch-Site need.
func directMode(cfg config.Config, certs *tlscert.Loader) bool {
	return cfg.Mode == config.ModeContainer && (certs != nil || cfg.Proxy.IsValid()) && strings.HasPrefix(cfg.PublicURL, "https://")
}

// uiAddress is where the UI can be opened in a browser outside Home Assistant: the public
// URL with the UI's path in direct mode, "" otherwise. The app's UI opens in Home
// Assistant's sidebar, and without direct mode /ui/ does not exist, whatever the public
// URL. Read only after newGateway set direct, like serveDirect.
func (g *gateway) uiAddress() string {
	if g.direct == nil {
		return ""
	}
	return g.state.cfg.PublicURL + api.DirectPrefix + "/"
}

// ingressPanelPath is where Home Assistant's frontend opens an app's panel by its slug,
// whether or not it is shown in the sidebar (measured with 2026.9.4 and 2026.10.1;
// /hassio/ingress/<slug> is a 404 there).
const ingressPanelPath = "/app/"

// requestAddress is the link of the request id's page (issue #53), for the tap on its
// notification and the bell: in direct mode the
// link that keeps the request through the sign-in; in the app the panel with the route
// tail requests/<id>, which Home Assistant's frontend hands the UI (web/src/lib/app/
// panel.ts); "" otherwise.
func (g *gateway) requestAddress(id string) string {
	switch {
	case g.direct != nil:
		return g.state.cfg.PublicURL + api.DirectRequestPath + id
	case g.slug != "":
		return ingressPanelPath + g.slug + panelRequestPath + id
	default:
		return ""
	}
}

// panelRequestPath is the route tail of a request's page in the app's panel.
const panelRequestPath = "/requests/"

// serveDirect serves direct mode once the API exists; 404 while it is off.
func (g *gateway) serveDirect(w http.ResponseWriter, r *http.Request) {
	if g.direct != nil {
		g.direct.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// withOAuth adds the authorization server next to the MCP endpoint when a public URL is
// configured; without one, OAuth is off, every token is refused and nobody can pair. The
// UI of direct mode is served under /ui/ next to them.
func withOAuth(s *state, mcpHandler, ui http.Handler, resource string, proofs *dpop.Verifier, admins oauth.Admins, logger *slog.Logger) (*oauth.Server, http.Handler, error) {
	if s.cfg.PublicURL == "" {
		logger.Warn("no public URL configured: OAuth is off, agents cannot be admitted")
		return nil, mcpHandler, nil
	}
	signIn, err := hass.NewSignIn(hass.SignInConfig{PublicURL: s.cfg.PublicURL, BrowserURL: s.cfg.HABrowserURL,
		HTTPURL: s.cfg.HAHTTPURL, WebSocketURL: userURL(s.cfg), Roots: s.cfg.HARootCAs, Plaintext: s.cfg.HAPlaintext, ServerName: s.cfg.HAServerName,
		Callback: oauth.CallbackPath})
	if err != nil {
		return nil, nil, err
	}
	as := oauth.New(oauth.Config{PublicURL: s.cfg.PublicURL, Resource: resource, SignIn: signIn, Admins: admins, Persons: s.persons,
		Clients: oauth.NewCIMDResolver(nil), Admission: s.admission, Tokens: s.agents, Audit: s.log, Logger: logger,
		DPoPMode: s.cfg.DPoP, DPoP: proofs})
	mux := http.NewServeMux()
	mux.Handle(mcp.Path, mcpHandler)
	mux.Handle(api.DirectPrefix, ui)
	mux.Handle(api.DirectPrefix+"/", ui)
	mux.Handle("/", as.Handler())
	return as, mux, nil
}

// listen opens the MCP listener: TLS 1.3 when a certificate is configured, plaintext to
// the reverse proxy alone with HM_PROXY, otherwise loopback only (decision 1). In app
// mode a missing certificate falls back to loopback. The certificate must cover the host
// of the public URL; renewed files are taken over without a restart.
func listen(cfg config.Config, srv *http.Server, now func() time.Time, logger *slog.Logger) (net.Listener, *tlscert.Loader, error) {
	addr := cfg.MCPAddr
	var certs *tlscert.Loader
	if cfg.TLSCert != "" {
		host, err := publicHost(cfg.PublicURL)
		if err != nil {
			return nil, nil, err
		}
		loader, err := tlscert.New(tlscert.Config{CertFile: cfg.TLSCert, KeyFile: cfg.TLSKey, Host: host, Now: now, Logger: logger})
		switch {
		case err == nil:
			certs = loader
			srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: loader.GetCertificate}
		case cfg.Mode == config.ModeApp && errors.Is(err, fs.ErrNotExist):
			logger.Warn("no TLS certificate in /ssl, MCP endpoint only on localhost")
			addr = net.JoinHostPort("127.0.0.1", "8765")
		default:
			return nil, nil, fmt.Errorf("load TLS certificate: %w", err)
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	if srv.TLSConfig != nil {
		ln = tls.NewListener(ln, srv.TLSConfig)
	}
	attrs := []any{"addr", ln.Addr().String(), "tls", srv.TLSConfig != nil, "path", mcp.Path}
	if cfg.Proxy.IsValid() {
		attrs = append(attrs, "proxy", cfg.Proxy)
	}
	logger.Info("MCP endpoint listening", attrs...)
	return ln, certs, nil
}

// publicHost is the host of the public URL, empty without one; the certificate must
// cover it. A URL that cannot be read never turns the check off.
func publicHost(publicURL string) (string, error) {
	if publicURL == "" {
		return "", nil
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("public URL %q has no host", publicURL)
	}
	return u.Hostname(), nil
}

func (g *gateway) householdTimeZone() string {
	return g.timeZone.Load().(string)
}

// temperatureUnit is the unit of temperatures in Home Assistant's service calls; empty
// until the configuration was read.
func (g *gateway) temperatureUnit() string {
	g.mu.Lock()
	defer g.mu.Unlock()
	return g.units["temperature"]
}

// householdLanguage is the language of approval requests for approvers without their
// own setting (decision 5: Home Assistant does not reveal a user's language).
func (g *gateway) householdLanguage() i18n.Lang {
	return i18n.Pick(g.language.Load().(string))
}

// serviceUser is Home-Mandate's own Home Assistant user, which never approves.
func (g *gateway) serviceUser() string {
	return g.self.Load().(string)
}

// status is the gateway's state for the UI.
func (g *gateway) status() api.Status {
	g.mu.Lock()
	defer g.mu.Unlock()
	return api.Status{HAConnected: g.client.Connected(), HASince: g.haSince, HAVersion: g.haVersion, ServiceUser: g.serviceUser(),
		TimeZone: g.householdTimeZone(), Language: g.language.Load().(string), Country: g.country, Units: maps.Clone(g.units)}
}

// tokenKeepMargin is how long beyond the approval timeout an expired access token is kept.
const tokenKeepMargin = 15 * time.Minute

// tokenPurgeCutoff is before when expired tokens are deleted: an access token that made
// an approval request is checked again when the answer comes (agent.Store.StillAuthorized),
// up to the approval timeout later, so it is kept that long and a margin.
func tokenPurgeCutoff(now time.Time, approvalTimeout time.Duration) time.Time {
	return now.Add(-approvalTimeout - tokenKeepMargin)
}

// writeTimeout lets a perform_action wait for an approval: the agent's wait, the grace
// for the execution after an answer within it (mcp.AnswerGrace) and a margin; longer
// approvals continue through approval_status.
func writeTimeout(wait time.Duration) time.Duration {
	return max(minWriteTimeout, wait+mcp.AnswerGrace+approvalSlack)
}

// maxStateShown bounds what the log shows of a core state Home Assistant gave.
const maxStateShown = 32

// haStarted asks Home Assistant whether it has finished starting, for the directory
// adapter: before, a fetch would take only the entities loaded so far. A state it does not
// know counts as started, with a warning: the gateway does not wait for what it cannot
// read, and the log says so.
func haStarted(client *hass.Client, log *slog.Logger) func(context.Context) (bool, error) {
	return func(ctx context.Context) (bool, error) {
		cfg, err := client.GetConfig(ctx)
		if err != nil {
			return false, err
		}
		if !cfg.KnownState() {
			log.Warn("home assistant did not say whether it has started; not waiting for it", "state", untrusted.Clean(cfg.State, maxStateShown))
		}
		return !cfg.Starting(), nil
	}
}

// directoryEvent passes a state or registry event to the directory adapter, which sends
// what it means to the catalog.
func (g *gateway) directoryEvent(e hass.Event) {
	g.directory.HandleEvent(e)
}

// onDisconnect stops decisions until the catalog and the time zone are reloaded.
func (g *gateway) onDisconnect() {
	g.directory.Disconnected()
	g.timeZone.Store("")
	g.mu.Lock()
	g.haSince = time.Now()
	g.mu.Unlock()
	if g.api != nil {
		g.background.Go(g.api.SystemChanged)
	}
}

// onConnect reloads what may have changed while disconnected. The configuration and
// Home-Mandate's own user are read until Home Assistant answers or the connection ends
// (ctx): nothing is decided without them. The client waits for onConnect before it
// reconnects or Run returns, so no attempt outlives the connection.
func (g *gateway) onConnect(ctx context.Context) {
	connected := time.Now() // answers arrive from here on, unless Home Assistant refused their optional subscription
	g.mu.Lock()
	g.haSince = connected
	g.mu.Unlock()
	g.directory.Reconnected()
	defer func() {
		if g.api != nil {
			g.background.Go(g.api.SystemChanged)
		}
	}()
	if !g.retry(ctx, "cannot read the Home Assistant configuration", g.readConfig) ||
		!g.retry(ctx, "cannot read Home-Mandate's own Home Assistant user", g.readSelf) {
		return
	}
	g.bellClean.Do(func() { go g.clearBells() })
	g.announce.Do(func() { g.background.Go(g.announceRecovered) })
	if g.approvals != nil {
		g.background.Go(func() { g.askAgain(ctx, connected) })
	}
}

// askAgain lets open requests ask again (approval.Service.Reconnected) once an answer can
// be acted on: until the catalog is back, a confirmed request would fail as unavailable.
// If the connection ends first, the next one asks. connected is when this one came up:
// requests made since then, while this waits, do not ask again.
func (g *gateway) askAgain(ctx context.Context, connected time.Time) {
	for !g.catalog.Ready() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogPoll):
		}
	}
	g.approvals.Reconnected(connected)
}

// lookAtPhones lists the approvers after the phones changed (phoneWatch): the devices
// are resolved, bound at their first resolution, and each that turned bad is warned of.
// The UI is told if that differs from the look before. Only a look tells it, never a list:
// the UI reads the list when it is told. It reports false if it could not look: what the
// last look saw stays, and phoneWatch looks again.
func (g *gateway) lookAtPhones(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, phoneLookTimeout)
	defer cancel()
	list, err := g.state.approvers.List(ctx)
	if err != nil {
		g.logger.Warn("approvers not looked at after a change of the phones", "error", err)
		return false
	}
	var offered map[string]string
	if anyWaiting(list) {
		if offered, err = offeredPhones(ctx, g.client.Phones()); err != nil {
			g.logger.Warn("phones that can be chosen not looked at", "error", err)
			return false
		}
	}
	if g.phonesSeen.differs(list, offered) {
		g.api.ApproversChanged()
	}
	return true
}

// announceRecovered replaces, on the approvers' devices, the notifications of requests
// the restart ended (approval.Journal.Announce).
func (g *gateway) announceRecovered() {
	ctx, cancel := context.WithTimeout(context.Background(), bellCleanup)
	defer cancel()
	n, err := g.state.journal.Announce(ctx, g.client.Push(), g.state.approvers)
	if err != nil {
		g.logger.Error("approvers not told about requests the restart ended", "error", err)
		return
	}
	if n > 0 {
		g.logger.Info("approvers told about requests the restart ended", "requests", n)
	}
}

// readConfig takes over the household's time zone, language, country, units and Home
// Assistant's version.
func (g *gateway) readConfig(ctx context.Context) error {
	cfg, err := g.client.GetConfig(ctx)
	if err != nil {
		return err
	}
	// The units first: requests are decided once the time zone is known, and by then the
	// unit of temperatures must be known too (#42).
	g.mu.Lock()
	g.haVersion, g.country, g.units = cfg.Version, cfg.Country, maps.Clone(cfg.UnitSystem)
	g.mu.Unlock()
	g.timeZone.Store(cfg.TimeZone)
	g.language.Store(cfg.Language)
	// The household time zone decides every time condition: a change is recorded (SPEC-v0
	// section 9.2). It cannot stop the gateway; a failed write is logged.
	if cfg.TimeZone != "" && g.state.log != nil {
		if err := g.state.log.RecordSetting(ctx, audit.SettingTimezone, cfg.TimeZone); err != nil {
			g.logger.Warn("cannot record a change of the time zone in the audit log", "error", err)
		}
	}
	return nil
}

// readSelf takes over Home-Mandate's own Home Assistant user.
func (g *gateway) readSelf(ctx context.Context) error {
	u, err := g.client.CurrentUser(ctx)
	if err != nil {
		return err
	}
	g.self.Store(u.ID)
	return nil
}

// retry runs read until it succeeds, waiting twice as long after every failure from
// retryMin up to configRetryMax; false once ctx ends.
func (g *gateway) retry(ctx context.Context, failure string, read func(context.Context) error) bool {
	delay := g.retryMin
	for {
		err := read(ctx)
		if err == nil {
			return true
		}
		if ctx.Err() != nil {
			return false
		}
		g.logger.Warn(failure+", retrying", "error", err, "retry_in", delay)
		select {
		case <-ctx.Done():
			return false
		case <-time.After(delay):
		}
		delay = min(2*delay, configRetryMax)
	}
}

// clearBells removes hints of approval requests a crash left in Home Assistant's
// notification bell; requests do not survive a restart.
func (g *gateway) clearBells() {
	ctx, cancel := context.WithTimeout(context.Background(), bellCleanup)
	defer cancel()
	bell := g.client.Bell()
	ids, err := bell.Leftovers(ctx)
	if err != nil {
		g.logger.Warn("cannot list approval hints left in Home Assistant", "error", err)
		return
	}
	for _, id := range ids {
		if err := bell.Clear(ctx, id); err != nil {
			g.logger.Warn("approval hint left in Home Assistant not removed", "error", err)
		}
	}
}

func (g *gateway) run(ctx context.Context) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var serveFailed atomic.Bool
	wg.Go(func() { _ = g.directory.Run(ctx, g.catalog) })
	wg.Go(func() { g.retention(ctx) })
	wg.Go(func() { g.expireProposals(ctx) })
	// Checkpoints anchor the audit log; once a day their position goes to the approvers.
	wg.Go(func() {
		checkpointer{log: g.state.log, settings: g.state.store, now: time.Now, logger: g.logger,
			anchor: approverAnchor{approvers: g.state.approvers, notify: g.client.Push().Send, language: g.householdLanguage}}.run(ctx)
	})
	wg.Go(func() { g.phones.run(ctx) })
	wg.Go(func() { g.api.RunTail(ctx) })
	wg.Go(func() { g.api.RunVerifier(ctx) })
	if g.ct != nil {
		wg.Go(func() { g.ct.Run(ctx) })
	}
	serveOn := func(name string, srv *http.Server, ln net.Listener) {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.logger.Error(name+" stopped", "error", err)
			serveFailed.Store(true)
			cancel()
		}
	}
	wg.Go(func() { serveOn("MCP endpoint", g.server, g.listener) })
	if g.ingress != nil {
		wg.Go(func() { serveOn("UI listener", g.ingress, g.ingressL) })
	}
	g.logger.Info("home-mandate started", "version", version, "mode", g.state.cfg.Mode, "household", g.state.household)

	// Home Assistant's client runs a little longer than the rest on a stop: notifications
	// of approval requests that ended are still removed (bounded by clearDrain).
	clientCtx, stopClient := context.WithCancel(context.WithoutCancel(ctx))
	defer stopClient()
	clientDone := make(chan error, 1)
	go func() { clientDone <- g.client.Run(clientCtx) }()
	var err error
	select {
	case err = <-clientDone:
	case <-ctx.Done():
		// Executions of confirmed actions under way finish while Home Assistant is there;
		// requests that end from now on are left to the next start (recovery).
		if !g.mcp.Close(shutdownTimeout) {
			g.logger.Warn("approval requests still being settled at the stop; the next start records them")
		}
		if !g.approvals.Drain(clearDrain) {
			g.logger.Warn("notifications of ended approval requests not all removed before the stop")
		}
		stopClient()
		err = <-clientDone
	}
	cancel()
	g.mcp.Close(0) // nothing is settled once the client is gone (no-op after the stop above)
	shutdownCtx, stop := context.WithTimeout(context.WithoutCancel(ctx), shutdownTimeout)
	defer stop()
	_ = g.server.Shutdown(shutdownCtx)
	if g.ingress != nil {
		_ = g.ingress.Shutdown(shutdownCtx)
		_ = g.ingress.Close() // event streams are hijacked connections; Shutdown does not wait for them
	}
	wg.Wait()           // nothing may use the database after this returns
	g.background.Wait() // Home Assistant's client has stopped, no callback starts more
	switch {
	case errors.Is(err, hass.ErrAuthInvalid):
		g.logger.Error("Home Assistant rejected the access token")
		return exitFailure
	case serveFailed.Load():
		return exitFailure
	}
	return exitOK
}

// expireLog truncates the audit log to 30 days, counted so that a wrong clock cannot
// wipe it (audit.Log.Expire).
func expireLog(ctx context.Context, log *audit.Log, logger *slog.Logger) {
	n, err := log.Expire(ctx, retention, audit.Actor{Kind: audit.ActorSystem, ID: "retention"})
	switch {
	case errors.Is(err, audit.ErrClockBehind):
		logger.Warn("audit log retention postponed: the clock lies behind the newest entry")
	case err != nil:
		logger.Error("audit log retention failed", "error", err)
	case n > 0:
		logger.Info("audit log truncated", "entries", n)
	}
}

// expireRemovals runs after the log retention: it deletes the data of removed agents and
// mandates no audit entry refers to any more and removes, as the system, revoked ones no
// entry refers to (removal.Service.Expire).
func expireRemovals(ctx context.Context, s *state, logger *slog.Logger) {
	res, err := s.removal().Expire(ctx)
	if n := len(res.Removed.Agents) + len(res.Removed.Mandates); n > 0 {
		logger.Info("revoked agents and mandates removed", "agents", len(res.Removed.Agents), "mandates", len(res.Removed.Mandates))
	}
	if n := len(res.Purged.Agents) + len(res.Purged.Mandates); n > 0 {
		logger.Info("data of removed agents and mandates deleted", "agents", len(res.Purged.Agents), "mandates", len(res.Purged.Mandates))
	}
	if err != nil {
		logger.Error("removing revoked agents and mandates failed", "error", err)
	}
}

// expireKeys deletes the idempotency keys of direct actions that are a day old at now
// (intent.Store.ExpireKeys); a lookup ignores them already.
func expireKeys(ctx context.Context, intents *intent.Store, now time.Time, logger *slog.Logger) {
	if _, err := intents.ExpireKeys(ctx, now); err != nil {
		logger.Error("deleting expired idempotency keys failed", "error", err)
	}
}

// retention truncates the audit log, removes what no entry refers to any more and
// deletes expired tokens, approval requests that ended a day ago and idempotency keys of
// direct actions a day old, at start and then daily.
func (g *gateway) retention(ctx context.Context) {
	for {
		expireLog(ctx, g.state.log, g.logger)
		expireRemovals(ctx, g.state, g.logger)
		if _, err := g.state.journal.Expire(ctx); err != nil {
			g.logger.Error("deleting ended approval requests failed", "error", err)
		}
		expireKeys(ctx, g.state.intents, time.Now(), g.logger)
		if n, err := g.state.agents.PurgeExpiredTokens(ctx, tokenPurgeCutoff(time.Now(), g.state.cfg.ApprovalTimeout)); err != nil {
			g.logger.Error("deleting expired tokens failed", "error", err)
		} else if n > 0 {
			g.logger.Info("expired tokens deleted", "tokens", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retentionEvery):
		}
	}
}

// proposalsEvery is how often proposals of audit mode are checked for their end, so that
// one that expired is recorded close to its end even when nobody opens the UI.
const proposalsEvery = 5 * time.Minute

// expireProposals ends proposals of audit mode that waited 24 hours (mandate.ProposalLifetime),
// at start and then every proposalsEvery.
func (g *gateway) expireProposals(ctx context.Context) {
	for {
		if n, err := g.state.mandates.ExpireProposals(ctx, time.Now()); err != nil {
			g.logger.Error("ending expired audit mode proposals failed", "error", err)
		} else if n > 0 {
			g.logger.Info("audit mode proposals expired", "proposals", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(proposalsEvery):
		}
	}
}

// coreInfo asks the Supervisor how Home Assistant serves its HTTP API; replaced in tests.
var coreInfo = hass.CoreInfo

// appSlug asks the Supervisor for the app's slug; replaced in tests.
var appSlug = hass.AppSlug

// slugTimeout bounds asking the Supervisor for the app's slug at start.
const slugTimeout = 5 * time.Second

// lookUpSlug returns the app's slug, or "" when the Supervisor does not tell: a tap on a
// notification then opens the Companion App, as before issue #49; the start goes on.
func lookUpSlug(ctx context.Context, cfg config.Config, logger *slog.Logger) string {
	ctx, cancel := context.WithTimeout(ctx, slugTimeout)
	defer cancel()
	slug, err := appSlug(ctx, "http://supervisor", cfg.HAToken, cfg.HAPlaintext)
	if err != nil {
		logger.Warn("the app's slug is unknown; a tap on an approval notification opens the Companion App", "error", err)
		return ""
	}
	return slug
}

// appHomeAssistant sets, in app mode with a public URL, where Home-Mandate reaches Home
// Assistant to sign humans in: on the Supervisor's network as homeassistant, at the port
// and with the TLS the household configured, which the Supervisor knows. With TLS the
// certificate is checked against the name the browser uses. Without a public URL OAuth is
// off and nothing is asked; container mode takes the configuration as it is.
// An error of the Supervisor is returned as it is; an unusable ha_browser_url wraps
// config.ErrInvalid.
func appHomeAssistant(ctx context.Context, cfg config.Config,
	info func(context.Context, string, platform.Secret, hass.Plaintext) (int, bool, error)) (config.Config, error) {
	if cfg.Mode != config.ModeApp || cfg.PublicURL == "" {
		return cfg, nil
	}
	port, tls, err := info(ctx, "http://supervisor", cfg.HAToken, cfg.HAPlaintext)
	if err != nil {
		return cfg, err
	}
	host := net.JoinHostPort("homeassistant", strconv.Itoa(port))
	cfg.HAHTTPURL, cfg.HAUserURL, cfg.HAServerName = "http://"+host, "ws://"+host+"/api/websocket", ""
	if tls {
		browser, err := url.Parse(cfg.HABrowserURL)
		if err != nil || browser.Hostname() == "" {
			return cfg, fmt.Errorf("%w: home assistant speaks TLS: ha_browser_url must name the host its certificate is for", config.ErrInvalid)
		}
		cfg.HAHTTPURL, cfg.HAUserURL, cfg.HAServerName = "https://"+host, "wss://"+host+"/api/websocket", browser.Hostname()
	}
	return cfg, nil
}

// userURL is Home Assistant's WebSocket API for checking a human's token.
func userURL(cfg config.Config) string {
	if cfg.HAUserURL != "" {
		return cfg.HAUserURL
	}
	return cfg.HAURL
}

// archivePrefix names the archives of audit logs that an earlier version wrote.
const archivePrefix = "audit-archive-"

// syncedFile is a file that is flushed to disk when it is closed.
type syncedFile struct{ *os.File }

func (f syncedFile) Close() error { return errors.Join(f.Sync(), f.File.Close()) }

// newArchive creates the archive file for the audit log in dir, readable only by the
// gateway, and returns it with its name; it never overwrites one.
func newArchive(dir string, now time.Time) (io.WriteCloser, string, error) {
	name := filepath.Join(dir, archivePrefix+now.UTC().Format("20060102T150405Z")+".jsonl")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, name, fmt.Errorf("create the archive %s: %w", name, err)
	}
	return syncedFile{f}, name, nil
}
