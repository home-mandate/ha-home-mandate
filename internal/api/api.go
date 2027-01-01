// SPDX-License-Identifier: AGPL-3.0-or-later

// Package api is the JSON API of the local UI (contract: web/src/lib/api/types.ts) and
// serves the UI itself. It is reachable only through Home Assistant Ingress: every
// request must come from the Supervisor (172.30.32.2; in container mode the configured
// proxy), carry the Home Assistant user the
// Supervisor set (X-Remote-User-Id), and that user must be an administrator now. Writes
// also need the CSRF token of the session, Sec-Fetch-Site: same-origin and a JSON body
// of at most 64 KiB without unknown fields. Answers carry an error code and never
// internal details. Administration is never reachable over MCP: this package is served
// on the Ingress listener only.
package api

import (
	"context"
	"crypto/rand"
	"database/sql"
	"log/slog"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/admission"
	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
	"github.com/home-mandate/ha-home-mandate/internal/oauth"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Interfaces to the rest of Home-Mandate, as far as the API uses them.
type (
	// Notifier sends messages to the devices of approvers (platform.Notifier).
	Notifier interface {
		Send(ctx context.Context, ch platform.Channel, m platform.Message) error
	}
	// Catalog is the device catalog.
	Catalog interface {
		Ready() bool
		All() []catalog.Device
		Areas() []catalog.Area
		Lookup(entityID string) (catalog.Device, bool)
		// Room is the area of areas that is no floor; empty if none is.
		Room(areas []string) string
	}
	// Approvals are the open approval requests.
	Approvals interface {
		Open() []approval.Open
		Answer(ctx context.Context, id, user string, approve bool) (approval.Result, error)
		CancelAgent(clientID string) int
		CancelAll() int
		Withdraw(userID string) int
	}
	// Pairing admits agents by pairing code (decision D5).
	Pairing interface {
		Check(ctx context.Context, session, code string) (oauth.PairingCandidate, error)
		Approve(ctx context.Context, session string, a oauth.PairingApproval) (agent.Agent, error)
		Deny(ctx context.Context, session, code, pairingID string) error
		Reconnect(ctx context.Context, session string, r oauth.PairingReconnect) (agent.Agent, error)
	}
)

// Status is the state of the gateway that the API reports.
type Status struct {
	HAConnected bool
	HASince     time.Time // when the connection was made or lost
	HAVersion   string
	ServiceUser string // Home-Mandate's own Home Assistant user ID
	TimeZone    string // household time zone; empty until Home Assistant answered
	Language    string // household language
	Country     string // household country (ISO 3166-1 alpha-2); empty when Home Assistant has none
	Units       map[string]string
}

// Config wires the API.
type Config struct {
	Store     *store.Store
	Log       *audit.Log
	Agents    *agent.Store
	Mandates  *mandate.Store
	Admission *admission.Store
	Approvers *approval.Approvers
	Approvals Approvals
	// Closed tells the outcome of a request that was answered or ended (approval.Journal);
	// nil: a request's page shows nothing once it is no longer open.
	Closed interface {
		Closed(ctx context.Context, id string) (approval.Closed, bool, error)
	}
	// Pairing is nil when OAuth is off (no public URL): agents cannot be admitted then.
	Pairing Pairing
	// People are the platform's people: administrators, names and the household
	// (internal/people over the adapter's platform.Identity); nil counts nobody.
	People *people.Directory
	// Persons are the gateway's persons (people.Store): whoever the sign-in source names
	// for a request, and the household's candidates for approvers, become persons on
	// first sighting. Nil: nobody is let in.
	Persons *people.Store
	// Frontend names the user of a request through the platform's own interface (platform.Frontend,
	// e.g. Ingress); nil names nobody. Only requests from Proxy are asked.
	Frontend platform.Frontend
	// Channels are the devices the adapter can deliver to, the candidates for approvers'
	// devices; nil offers none.
	Channels platform.ChannelDirectory
	// Notifier sends the test notification and the notices of audit mode; nil sends
	// nothing.
	Notifier Notifier
	// Operations are the platform's operations the adapter may ever use
	// (platform.Parts.Operations), shown to explain Home-Mandate's administrator rights.
	Operations []string
	Catalog    Catalog
	// Marks stores which devices the household marked as critical.
	Marks interface {
		Set(ctx context.Context, entityID string, critical bool, by string) error
	}
	// AreaMoves are the entities that changed their areas since a human last looked
	// (catalog.AreaMoves); nil: none are tracked.
	AreaMoves interface {
		Open() []catalog.AreaMove
		Dismiss(ctx context.Context, entityID string, current []string) error
	}
	// Renames are the renamed entities a human has not resolved (catalog.Renames).
	Renames interface {
		Open() map[string][]string
		Resolve(ctx context.Context, entityID string, expected []string, resolution, by string) error
		ResolveTx(ctx context.Context, tx *sql.Tx, entityID string, expected []string, resolution, by string) (func(), error)
		Store(ctx context.Context) error
		FailingSince() time.Time
		Overflowing() bool
		RenamesLastHour() int
	}
	Status func() Status
	// UI serves everything outside /api/; nil answers 404.
	UI http.Handler
	// Proxy is the one address requests may come from: the Supervisor in app mode, the
	// configured proxy in container mode (decision U2). The zero value serves nobody.
	Proxy netip.Addr

	Principal string
	Mode      string // "app" or "container"
	Version   string
	Commit    string
	// Direct switches direct mode on (ARCHITECTURE section 12): the UI under /ui/ of the
	// MCP listener with Home-Mandate's own sign-in. Nil: only Ingress.
	Direct platform.SignIn
	// DirectUI serves the UI's files in direct mode (no framing).
	DirectUI http.Handler
	// PublicURL is the origin of direct mode, the only one its event stream accepts.
	PublicURL string

	// MCPURL is the URL agents connect to, from the configuration only; empty without TLS.
	MCPURL string
	// TLS reports the certificate of the MCP endpoint.
	TLS func() TLSStatus
	// CT is the Certificate Transparency monitoring (issue #66); nil when it does not
	// run, and then CTState says why ("off" or "not_applicable" with CTReason).
	CT        CT
	CTState   string
	CTReason  string
	Retention time.Duration
	// ApprovalTimeout is the installation's upper limit for an approval wait
	// (approval_timeout_seconds, HM_APPROVAL_TIMEOUT); a mandate may only shorten it.
	// Zero means the default.
	ApprovalTimeout time.Duration

	Logger *slog.Logger
	Now    func() time.Time
}

// TLSStatus is the certificate of the MCP endpoint, for the UI.
type TLSStatus struct {
	Present    bool
	ValidUntil time.Time
	// RenewalFailed: renewed files could not be taken over; the previous pair is in use.
	RenewalFailed bool
	// Proxy: TLS ends at the reverse proxy in front (HM_PROXY), which holds the certificate.
	Proxy bool
}

// Server is the API.
type Server struct {
	cfg     Config
	people  *people.Directory
	csrfKey []byte
	limits  *limits
	hub     *hub
	chain   *chainStatus
	answers *waiters
	ui      *uiSessions
	signing chan struct{} // sign-ins waiting for Home Assistant (direct mode)
	bell    bellSetting
	mux     *http.ServeMux

	mu       sync.Mutex
	lastSeen int64 // newest audit seq announced by the tail

	// hooks run what other packages report (new requests, written entries) one after the
	// other, outside their callers: an agent's request never waits for the UI. closing ends
	// them, and closed says that the last one is over (Close).
	hooks   chan func()
	closing context.CancelFunc
	closed  chan struct{}
}

// hookQueue bounds the work waiting for the UI; beyond it an announcement is dropped (the
// UI reloads on every reconnect and its lists are always read from the server).
const hookQueue = 256

func (s *Server) runHooks(ctx context.Context) {
	defer close(s.closed)
	for ctx.Err() == nil {
		select {
		case fn := <-s.hooks:
			fn()
		case <-ctx.Done():
		}
	}
}

// Close ends what the API does outside its requests, and waits for an announcement under
// way: afterwards none uses the database any more. Those still in the queue are left out.
func (s *Server) Close() {
	s.closing()
	<-s.closed
}

// later queues fn for the hook worker without blocking.
func (s *Server) later(fn func()) {
	select {
	case s.hooks <- fn:
	default:
		s.cfg.Logger.Warn("UI announcement dropped, queue full")
	}
}

// New returns the API for cfg.
func New(cfg Config) *Server {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Status == nil {
		cfg.Status = func() Status { return Status{} }
	}
	if cfg.TLS == nil {
		cfg.TLS = func() TLSStatus { return TLSStatus{} }
	}
	if cfg.People == nil {
		cfg.People = people.New(people.Config{Now: cfg.Now, Service: func() string { return cfg.Status().ServiceUser }})
	}
	key := make([]byte, 32)
	_, _ = rand.Read(key) // crypto/rand.Read never fails (Go ≥ 1.24)
	ctx, closing := context.WithCancel(context.Background())
	s := &Server{cfg: cfg, people: cfg.People, csrfKey: key, limits: newLimits(cfg.Now), hub: newHub(),
		chain: &chainStatus{}, answers: newWaiters(), ui: newUISessions(cfg.Now), signing: make(chan struct{}, signInAtOnce),
		hooks: make(chan func(), hookQueue), closing: closing, closed: make(chan struct{})}
	s.mux = s.routes()
	go s.runHooks(ctx) // until Close
	return s
}

// Handler serves the API under /api/ and the UI elsewhere, both only to the Supervisor.
func (s *Server) Handler() http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if !fromProxy(r, s.cfg.Proxy) {
			// Not the Supervisor: nothing, not even the UI (TESTING.md section 4, UI). Logged
			// at most once a minute, so that nobody can fill the log with it.
			if ok, _ := s.limits.allow("log:foreign", 1, time.Minute); ok {
				s.cfg.Logger.Warn("request from outside the Supervisor refused", "remote", r.RemoteAddr)
			}
			w.Header().Set("Content-Type", "text/plain; charset=utf-8")
			w.Header().Set("X-Content-Type-Options", "nosniff")
			w.WriteHeader(http.StatusForbidden)
			return
		}
		if r.URL.Path == "/api" || len(r.URL.Path) >= 5 && r.URL.Path[:5] == "/api/" {
			s.mux.ServeHTTP(w, r)
			return
		}
		if s.cfg.UI == nil {
			http.NotFound(w, r)
			return
		}
		s.cfg.UI.ServeHTTP(w, r)
	})
}

func (s *Server) now() time.Time { return s.cfg.Now().UTC() }
