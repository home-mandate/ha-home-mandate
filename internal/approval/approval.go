// SPDX-License-Identifier: AGPL-3.0-or-later

// Package approval asks humans to confirm actions with the decision ask (ARCHITECTURE
// section 7). An actionable notification goes to every device of the approvers of the
// mandate (platform.Notifier); the answer arrives at the service as a platform.Answer
// whose user must be one of them, from an adapter the request was sent over. Each request has a 128-bit nonce that is
// valid exactly once; no answer within the timeout means deny. An answer from anyone
// else ends the request as invalid_response and warns the approvers (decision W8).
//
// Approvers who are Home Assistant administrators may also answer in the Home-Mandate
// UI (decision F2), with a separate random request ID, never the nonce; critical
// actions only if they chose so. The first answer on any channel counts. Revoking an
// agent or the emergency stop ends open requests at once (decision F1), as cancelled
// with the cause.
//
// Every request enters the approval journal before anyone is notified (journal.go), and
// its notifications carry a random tag (not the nonce) with which they are cleared
// however the request ends, or replaced after a restart.
package approval

import (
	"cmp"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"regexp"
	"slices"
	"strings"
	"sync"
	"time"
	"unicode"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Outcomes of an approval request (SPEC-v0 section 9.1).
const (
	OutcomeApproved        = "approved"
	OutcomeRejected        = "rejected"
	OutcomeTimeout         = "timeout"
	OutcomeInvalidResponse = "invalid_response"
	// OutcomeCancelled: the request ended before anyone answered; Result.Cause says why
	// (SPEC-v0 section 11.1 item 8).
	OutcomeCancelled = audit.OutcomeCancelled
)

// Channels an answer came through (audit approval.via).
const (
	ViaPush = "push"
	ViaUI   = "ui"
)

// ErrNoApprover means no approver of the mandate is configured or none could be
// notified; the request must be denied.
var ErrNoApprover = errors.New("approval: no approver can be reached")

// Errors of an answer in the UI; the request stays open with all of them.
var (
	// ErrNotPending means there is no open request with this ID (any more).
	ErrNotPending = errors.New("approval: no such open request")
	// ErrNotApprover means the user is no approver of this request.
	ErrNotApprover = errors.New("approval: not an approver of this request")
	// ErrChannel means the user may not answer this request in the UI: no UI channel,
	// no administrator (or the check failed), or a critical action without UICritical.
	ErrChannel = errors.New("approval: answering this request in the UI is not allowed")
)

const (
	approvePrefix = "HM_APPROVE_"
	denyPrefix    = "HM_DENY_"
	nonceBytes    = 16
	bellPrefix    = "hm_approval_"
	tagPrefix     = "hm_request_"

	maxReason = 200 // runes of the agent's reason shown to the human
	maxName   = 80  // runes of agent and device names
	maxID     = 120 // characters of the agent's client_id and the entity ID

	warnTimeout = 10 * time.Second
	unknownUser = "unknown"

	// DefaultTimeout is the upper limit of a wait unless Config.MaxTimeout sets one.
	DefaultTimeout = 2 * time.Minute
	// deliverTimeout bounds the delivery of a request to all devices.
	deliverTimeout = 30 * time.Second
	// nameTimeout bounds finding out who answered without the right (refuse); the
	// request's end waits for it.
	nameTimeout = 5 * time.Second
)

var noncePattern = regexp.MustCompile(`^[0-9a-f]{32}$`)

// Interfaces to the rest of Home-Mandate.
type (
	// Notifier sends messages to people's devices (platform.Notifier).
	Notifier interface {
		Send(ctx context.Context, ch platform.Channel, m platform.Message) error
	}
	// ApproverList returns the configured approvers and their logins of the gateway's
	// sign-in source (Approvers).
	ApproverList interface {
		List(ctx context.Context) ([]Approver, error)
		Logins(ctx context.Context, ids []string) (people.Logins, error)
		// HoldsLogin tells whether person signs in as the platform's account subject.
		HoldsLogin(ctx context.Context, person, subject string) (bool, error)
		// ActorID names whoever answers over adapter as subject in the audit log; the name
		// is fit for it also with an error.
		ActorID(ctx context.Context, adapter, subject string) (string, error)
	}
	// Bell shows a hint in the platform's own interface (B2, platform.Board), keyed by
	// the request's bell ID, and removes it again.
	Bell interface {
		Ring(ctx context.Context, key string, m platform.Message) error
		Clear(ctx context.Context, key string) error
	}
	// Clearer removes a message by its key from a device (platform.Notifier).
	Clearer interface {
		Clear(ctx context.Context, ch platform.Channel, key string) error
	}
	// JournalWriter enters a request in the approval journal (Journal) and then records
	// the devices it reached.
	JournalWriter interface {
		Open(ctx context.Context, o Opened) error
		Delivered(ctx context.Context, id string, notified []Notified) error
	}
)

// Config wires the service.
type Config struct {
	Approvers ApproverList
	Notifier  Notifier
	// Language is the household language for approvers without their own setting.
	Language func() i18n.Lang
	// MaxTimeout is the upper limit of a wait (HM_APPROVAL_TIMEOUT); a mandate may only
	// shorten it.
	MaxTimeout time.Duration
	// ServiceUser returns Home-Mandate's own account as the platform calls it, e.g. its
	// Home Assistant user, which never approves: whoever holds its token must not be able
	// to answer. Which person holds it the ApproverList tells.
	ServiceUser func() string
	// IsAdmin tells whether a user is a Home Assistant administrator now. Without it,
	// or when it fails, nobody answers in the UI.
	IsAdmin func(ctx context.Context, userID string) (bool, error)
	// Bell and BellEnabled show a neutral hint in Home Assistant while a request can be
	// answered in the UI (B2, off by default).
	Bell        Bell
	BellEnabled func() bool
	// App tells that Home-Mandate runs as an app of Home Assistant: its UI opens in the
	// sidebar, and the bell says so.
	App bool
	// TapTarget returns what a tap on the notification of the request id opens: its page
	// in the UI (issue #53) or the app's panel (issue #49); "" when there is none. It may
	// carry the request's ID, which is no secret (the page checks who opens it), never its
	// nonce.
	TapTarget func(id string) string
	// ResendDelay is how long a request's notification that was cleared waits before it
	// is sent again (default resendDelay): answering clears it too, and the answer must
	// win.
	ResendDelay time.Duration
	// ReconnectRetry is the first wait before what failed after a reconnect is tried again
	// (default reconnectRetry); it doubles up to reconnectRetryMax.
	ReconnectRetry time.Duration
	// RequestAddress returns where the page of the request id opens in a browser outside
	// Home Assistant, or "" when the UI has no address of its own (the app, or a container
	// without direct mode). The bell links to it (issue #53): it carries the request's ID,
	// which is no secret, and nothing else about the request.
	RequestAddress func(id string) string
	// OnOpened is called when a request was delivered and is open (shown by Open); the UI
	// announces it. It must not block.
	OnOpened func(Open)
	// Journal, if set, enters every request before anyone is notified; a request it
	// cannot enter is denied (ErrJournal).
	Journal JournalWriter
	// Clearer, if set, removes a request's notifications from the devices once it ended,
	// however it ended.
	Clearer Clearer
	Logger  *slog.Logger
	Now     func() time.Time
}

// Request is one action waiting for a human.
type Request struct {
	ClientID  string         // the agent, for revocation
	Agent     string         // display name of the agent
	EntityID  string         // the device
	Area      string         // its area, empty if none
	Device    string         // friendly name or entity ID
	Action    string         // vocabulary action
	Reason    string         // the agent's claim, untrusted
	Params    map[string]any // service data shown to the human; arming the alarm: its mode
	Approvers []string
	Timeout   time.Duration // from the mandate's approval settings
	Critical  bool          // a critical action (SPEC-v0 section 5)
	// State is the device's state when the request was made, shown to the approvers
	// (SPEC-v0 section 11.1 item 10); empty when unknown.
	State string
	// WouldDenyRule is set only for a deny that a mandate in audit mode does not enforce
	// but that requires a confirmation (confirm: true): the rule that would deny the
	// request. The approvers see it (SPEC-v0 section 11.1 item 2); the agent never does.
	WouldDenyRule string
	// Record is what the approval journal keeps for an audit entry after a restart.
	Record *Record
}

// Result is the outcome of a request; By and Via are empty for a timeout and a
// cancellation, Cause is set only for a cancellation (audit.Cause…). ID is the request's
// ID in the UI and in the journal, so that the audit entry written for the outcome can
// be matched to the request it closes (never the nonce). Ask also returns it with an
// error when the request was entered in the journal but reached nobody.
type Result struct {
	ID      string
	Outcome string
	By      string
	Via     string
	At      time.Time
	Cause   string
}

// Open is an open request as the UI shows it.
type Open struct {
	ID         string
	Request    Request
	Recipients []string // user IDs reached on at least one channel
	UIUsers    []string // user IDs who may answer in the UI
	// Approvers are the user IDs whose answer counts now: those asked, less those
	// withdrawn since (Withdraw); sorted.
	Approvers []string
	CreatedAt time.Time
	ExpiresAt time.Time
}

// recipient is an approver with their channels for one request.
type recipient struct {
	Approver
	channels Channels
}

type pending struct {
	id        string
	bellID    string     // separate from id: every Home Assistant user sees the bell
	tag       string     // of the notifications; separate from id and nonce
	delivered []Notified // devices the request reached
	// notices is the message each person got, for sending it again once after it was
	// dismissed (resent); in memory only, it carries the nonce.
	notices map[string]platform.Message
	// adapters are those the request was attempted over (recorded before sending, whether
	// the sending succeeded or not), not those known to have reached anyone; an answer
	// from another counts as one from anyone else (S5-F4).
	adapters map[string]bool
	// logins are the approvers' logins of the gateway's sign-in source when the request
	// went out (S6-F4): an answer or a dismissal counts only from one of them, matched in
	// memory on the adapter's read loop.
	logins     people.Logins
	resent     map[string]bool
	reasked    bool // asked again after a reconnect (Reconnected)
	seq        uint64
	approvers  map[string]bool
	recipients []recipient
	req        Request
	result     chan Result // buffered, receives exactly one result
	done       bool
	listed     bool // delivered; shown by Open
	reached    []string
	uiUsers    []string
	created    time.Time
	expires    time.Time
}

// Service sends approval requests and takes the answers.
type Service struct {
	cfg Config

	mu      sync.Mutex
	pending map[string]*pending // by SHA-256 of the nonce
	byID    map[string]*pending // by request ID (UI)
	seq     uint64

	// stopped: no answer is taken any more (StopAnswers).
	stopped bool

	// missed holds removals that failed, for the next connection (Reconnected).
	missed []removal
	// unasked holds devices that did not get a request again after a reconnect.
	unasked []missedAsk
	// retryRun identifies the latest reconnect; retries of an earlier one stop.
	retryRun uint64
	// deaf: there is no connection that reports answers (Disconnected, Reconnected);
	// unasked waits.
	deaf bool
	// catching lets one catchUp run at a time: what one started before the connection was
	// lost still fails is seen by the one of the next connection. It holds a value while one
	// runs, so that waiting for it can end with the connection. Taken before mu.
	catching chan struct{}

	// background holds the removal of notifications of ended requests.
	background sync.WaitGroup
}

// New returns the service for cfg.
func New(cfg Config) *Service {
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.MaxTimeout <= 0 {
		cfg.MaxTimeout = DefaultTimeout
	}
	if cfg.ResendDelay <= 0 {
		cfg.ResendDelay = resendDelay
	}
	if cfg.ReconnectRetry <= 0 {
		cfg.ReconnectRetry = reconnectRetry
	}
	return &Service{cfg: cfg, pending: map[string]*pending{}, byID: map[string]*pending{}, catching: make(chan struct{}, 1)}
}

// Pending is a request that waits for an answer. Done receives its result exactly once,
// when the request ends: answered, timed out or cancelled. The context of the call that
// started it does not end it (issue #27): an agent's tool call may give up long before.
type Pending struct {
	ID      string
	Expires time.Time
	Done    <-chan Result
}

// Ask is Start followed by waiting for the result.
func (s *Service) Ask(ctx context.Context, req Request) (Result, error) {
	p, err := s.Start(ctx, req)
	if err != nil {
		return Result{ID: p.ID}, err
	}
	return <-p.Done, nil
}

// Start enters req in the journal, notifies its approvers on their channels and returns
// while the request waits for the first valid answer, its timeout or a cancellation. Only
// ErrNoApprover, ErrJournal and errors reading the approvers are returned as errors;
// everything else is a Result on Done. With ErrNoApprover after the request was entered
// in the journal, the Pending names it (ID) so that its denial can end it there.
func (s *Service) Start(ctx context.Context, req Request) (Pending, error) {
	recipients, err := s.recipients(ctx, req)
	if err != nil {
		return Pending{}, err
	}
	if len(recipients) == 0 {
		return Pending{}, ErrNoApprover
	}
	logins, err := s.cfg.Approvers.Logins(ctx, userIDs(recipients))
	if err != nil {
		return Pending{}, err
	}
	s.warnWithoutLogin(recipients, logins)
	p := &pending{logins: logins, id: newNonce(), bellID: bellPrefix + newNonce(), tag: tagPrefix + newNonce(), approvers: map[string]bool{},
		recipients: recipients, req: req, result: make(chan Result, 1), created: s.cfg.Now(),
		notices: map[string]platform.Message{}, resent: map[string]bool{}, adapters: map[string]bool{}}
	p.expires = p.created.Add(s.timeout(req))
	for _, r := range recipients {
		p.approvers[r.UserID] = true
		for _, ch := range r.channels.Devices {
			p.adapters[ch.Adapter] = true
		}
	}
	if err := s.enter(ctx, p); err != nil {
		return Pending{}, err
	}
	nonce := newNonce()
	key := hashKey(nonce)
	s.mu.Lock()
	s.seq++
	p.seq = s.seq
	s.pending[key], s.byID[p.id] = p, p
	s.mu.Unlock()
	end := func() {
		s.mu.Lock()
		p.done = true
		p.notices = nil // with the nonce; nothing is sent again
		delete(s.pending, key)
		delete(s.byID, p.id)
		s.mu.Unlock()
		s.clearPush(p)
	}
	// The delivery belongs to the request, not to the call: it goes on if the call ends,
	// bounded by deliverTimeout.
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), deliverTimeout)
	defer cancel()
	out := make(chan Result, 1)
	pend := Pending{ID: p.id, Expires: p.expires, Done: out}
	reached, uiUsers := s.deliver(ctx, p, nonce)
	s.recordDelivered(ctx, p)
	s.mu.Lock()
	if p.done { // answered on a phone or cancelled during the delivery
		s.mu.Unlock()
		res := withID(<-p.result, p.id)
		end()
		out <- res
		return pend, nil
	}
	if len(reached) == 0 {
		s.mu.Unlock()
		end()
		return Pending{ID: p.id}, fmt.Errorf("%w: no notification delivered", ErrNoApprover)
	}
	p.reached, p.uiUsers, p.listed = reached, uiUsers, true
	opened := s.openOf(p)
	s.mu.Unlock()
	if s.cfg.OnOpened != nil {
		s.cfg.OnOpened(opened)
	}
	rung := s.ring(ctx, p)
	go func() {
		res := withID(s.wait(key, p), p.id)
		if rung {
			s.clear(p.bellID)
		}
		end()
		out <- res
	}()
	return pend, nil
}

func withID(r Result, id string) Result {
	r.ID = id
	return r
}

// enter writes p into the journal before anyone is notified; without a journal there is
// nothing to do.
func (s *Service) enter(ctx context.Context, p *pending) error {
	if s.cfg.Journal == nil {
		return nil
	}
	var notified []Notified
	for _, r := range p.recipients {
		lang := string(s.language(r.Approver))
		for _, device := range r.channels.Devices {
			notified = append(notified, Notified{UserID: r.UserID, Channel: device, Lang: lang})
		}
	}
	err := s.cfg.Journal.Open(context.WithoutCancel(ctx), Opened{ID: p.id, Tag: p.tag, Request: p.req, Created: p.created,
		Expires: p.expires, Notified: notified})
	if err != nil {
		s.cfg.Logger.Error("approval request not entered in the journal, denied", "error", err)
		if errors.Is(err, ErrJournal) {
			return err
		}
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return nil
}

// Drain waits at most timeout for the removals of notifications of ended requests that
// are still being sent, and tells whether they all finished. The gateway calls it on
// shutdown, before Home Assistant's client stops.
func (s *Service) Drain(timeout time.Duration) bool {
	done := make(chan struct{})
	go func() {
		s.background.Wait()
		close(done)
	}()
	timer := time.NewTimer(timeout)
	defer timer.Stop()
	select {
	case <-done:
		return true
	case <-timer.C:
		return false
	}
}

// recordDelivered narrows the devices in the journal to those the request reached; the
// devices planned stay if that fails (a notice after a restart may then also go to a
// device that never had the request).
func (s *Service) recordDelivered(ctx context.Context, p *pending) {
	if s.cfg.Journal == nil {
		return
	}
	s.mu.Lock()
	delivered := slices.Clone(p.delivered)
	s.mu.Unlock()
	if err := s.cfg.Journal.Delivered(context.WithoutCancel(ctx), p.id, delivered); err != nil {
		s.cfg.Logger.Warn("devices reached not recorded in the journal", "error", err)
	}
}

// clearPush removes the notifications of an ended request from the devices it reached,
// in the background so that an execution after a confirmation does not wait for it.
func (s *Service) clearPush(p *pending) {
	s.mu.Lock()
	delivered := slices.Clone(p.delivered)
	s.mu.Unlock()
	if s.cfg.Clearer == nil || len(delivered) == 0 {
		return
	}
	s.background.Go(func() {
		ctx, cancel := context.WithTimeout(context.Background(), warnTimeout)
		defer cancel()
		for _, device := range delivered {
			s.remove(ctx, removal{channel: device.Channel, tag: p.tag})
		}
	})
}

// warnWithoutLogin logs every recipient with devices but no login of the sign-in source:
// their answers by push cannot count (S6-F4).
func (s *Service) warnWithoutLogin(recipients []recipient, logins people.Logins) {
	for _, r := range recipients {
		if len(r.channels.Devices) > 0 && !logins.Has(r.UserID) {
			s.cfg.Logger.Warn("approver has no login of the sign-in source; their answers by push do not count", "user_id", r.UserID)
		}
	}
}

// userIDs are the approvers of recipients.
func userIDs(recipients []recipient) []string {
	ids := make([]string, len(recipients))
	for i, r := range recipients {
		ids[i] = r.UserID
	}
	return ids
}

// recipients are the configured approvers of req who can be reached for it, each once;
// Home-Mandate's own Home Assistant user is never asked.
func (s *Service) recipients(ctx context.Context, req Request) ([]recipient, error) {
	all, err := s.cfg.Approvers.List(ctx)
	if err != nil {
		return nil, err
	}
	var out []recipient
	for _, a := range all {
		if !slices.Contains(req.Approvers, a.UserID) {
			continue
		}
		if s.isOwnAccount(ctx, a.UserID) {
			s.cfg.Logger.Warn("Home-Mandate's own account on the platform is set up as approver; it is never asked")
			continue
		}
		ch := a.Channels(req.Critical, a.UI && s.isAdmin(ctx, a.UserID))
		if ch.Reachable() {
			out = append(out, recipient{Approver: a, channels: ch})
		}
	}
	return out, nil
}

// deliver sends the request to every device of every recipient and returns who was
// reached on at least one channel and who may answer in the UI.
func (s *Service) deliver(ctx context.Context, p *pending, nonce string) (reached, uiUsers []string) {
	for _, r := range p.recipients {
		ok := r.channels.UI
		if ok {
			uiUsers = append(uiUsers, r.UserID)
		}
		lang := s.language(r.Approver)
		n := buildRequest(lang, p.req, nonce)
		n.Key, n.Sticky, n.Link = p.tag, true, s.tapTarget(p.id)
		s.mu.Lock()
		p.notices[r.UserID] = n
		s.mu.Unlock()
		for _, device := range r.channels.Devices {
			if s.ended(p) {
				return reached, uiUsers
			}
			if err := s.cfg.Notifier.Send(ctx, device, n); err != nil {
				s.cfg.Logger.Warn("approval request not delivered", "approver", r.UserID, "notify_service", device.Address, "error", err)
				continue
			}
			s.mu.Lock()
			p.delivered = append(p.delivered, Notified{UserID: r.UserID, Channel: device, Lang: string(lang)})
			s.mu.Unlock()
			ok = true
		}
		if ok {
			reached = append(reached, r.UserID)
		}
	}
	return reached, uiUsers
}

// tapTarget is what a tap on a notification opens, or "" when there is none or it is not
// valid: the tap target is a convenience and must never stop a request from reaching
// anyone (an invalid one would make the platform refuse the whole message).
func (s *Service) tapTarget(id string) string {
	if s.cfg.TapTarget == nil {
		return ""
	}
	target := s.cfg.TapTarget(id)
	if target != "" && !platform.ValidLink(target) {
		s.cfg.Logger.Warn("approval notifications get no tap target: it must be an https address or a path of the platform's own interface")
		return ""
	}
	return target
}

// ended tells whether p was answered or cancelled already.
func (s *Service) ended(p *pending) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return p.done
}

// ring shows the neutral bell when it is switched on and someone can answer in the UI.
func (s *Service) ring(ctx context.Context, p *pending) bool {
	if s.cfg.Bell == nil || s.cfg.BellEnabled == nil || !s.cfg.BellEnabled() || len(p.uiUsers) == 0 {
		return false
	}
	lang := s.householdLanguage()
	n := platform.Message{Title: i18n.T(lang, i18n.ApprovalBellTitle, nil), Body: bellText(lang, s.cfg.App, s.requestAddress(p.id))}
	if err := s.cfg.Bell.Ring(ctx, p.bellID, n); err != nil {
		s.cfg.Logger.Warn("approval hint on the platform not shown", "error", err)
	}
	return true // clear even after an error: the hint may have arrived
}

// clear removes the bell, also when the caller's context has ended.
func (s *Service) clear(id string) {
	ctx, cancel := context.WithTimeout(context.Background(), warnTimeout)
	defer cancel()
	if err := s.cfg.Bell.Clear(ctx, id); err != nil {
		s.cfg.Logger.Warn("approval hint on the platform not removed", "error", err)
	}
}

// timeout is the shorter of the mandate's timeout and the upper limit.
func (s *Service) timeout(req Request) time.Duration {
	if req.Timeout > 0 && req.Timeout < s.cfg.MaxTimeout {
		return req.Timeout
	}
	return s.cfg.MaxTimeout
}

// wait waits until p.expires, so that the end is the one the UI shows; nothing else but
// an answer or a cancellation ends it earlier.
func (s *Service) wait(key string, p *pending) Result {
	timer := time.NewTimer(max(p.expires.Sub(s.cfg.Now()), 0))
	defer timer.Stop()
	select {
	case res := <-p.result:
		return res
	case <-timer.C:
	}
	s.mu.Lock()
	if p.done { // an answer arrived at the same moment; it counts
		s.mu.Unlock()
		return <-p.result // who gave it may still be looked up (refuse)
	}
	defer s.mu.Unlock()
	p.done = true
	delete(s.pending, key)
	delete(s.byID, p.id)
	return Result{Outcome: OutcomeTimeout, At: s.cfg.Now()}
}

// Answer takes an answer given in the UI by user, who comes from the Ingress header
// (only from the Supervisor). The user must be an approver of the request and may
// answer there now (see ErrChannel); otherwise the request stays open.
func (s *Service) Answer(ctx context.Context, id, user string, approve bool) (Result, error) {
	s.mu.Lock()
	p, ok := s.byID[id]
	if !ok || p.done || !p.listed || s.stopped {
		s.mu.Unlock()
		return Result{}, ErrNotPending
	}
	member, critical := p.approvers[user], p.req.Critical
	s.mu.Unlock()
	if !member || s.isOwnAccount(ctx, user) {
		return Result{}, ErrNotApprover
	}
	if !s.uiAllowed(ctx, user, critical) {
		return Result{}, ErrChannel
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if p.done || s.stopped {
		return Result{}, ErrNotPending
	}
	p.done = true
	res := Result{ID: p.id, Outcome: OutcomeRejected, By: user, Via: ViaUI, At: s.cfg.Now()}
	if approve {
		res.Outcome = OutcomeApproved
	}
	p.result <- res
	return res, nil
}

// uiAllowed checks with the current settings and administrator rights whether user may
// answer a request in the UI. Every failure means no.
func (s *Service) uiAllowed(ctx context.Context, user string, critical bool) bool {
	all, err := s.cfg.Approvers.List(ctx)
	if err != nil {
		s.cfg.Logger.Error("approvers unreadable, answer in the UI refused", "error", err)
		return false
	}
	i := slices.IndexFunc(all, func(a Approver) bool { return a.UserID == user })
	return i >= 0 && all[i].Channels(critical, all[i].UI && s.isAdmin(ctx, user)).UI
}

func (s *Service) isAdmin(ctx context.Context, user string) bool {
	if s.cfg.IsAdmin == nil {
		return false
	}
	admin, err := s.cfg.IsAdmin(ctx, user)
	if err != nil {
		s.cfg.Logger.Warn("administrator check failed, no answer in the UI", "user_id", user, "error", err)
		return false
	}
	return admin
}

// isOwnAccount tells whether person is Home-Mandate's own account on the platform, which
// never approves. Someone of whom that cannot be told is taken for it (fail closed).
func (s *Service) isOwnAccount(ctx context.Context, person string) bool {
	if s.cfg.ServiceUser == nil {
		return false
	}
	own, err := s.cfg.Approvers.HoldsLogin(ctx, person, s.cfg.ServiceUser())
	if err != nil {
		s.cfg.Logger.Error("not known whether an approver is Home-Mandate's own account, taken as it", "user_id", person, "error", err)
		return true
	}
	return own
}

// Open returns the open requests in the order they were asked, as copies.
func (s *Service) Open() []Open {
	s.mu.Lock()
	defer s.mu.Unlock()
	var list []*pending
	for _, p := range s.byID {
		if p.listed && !p.done {
			list = append(list, p)
		}
	}
	slices.SortFunc(list, func(a, b *pending) int { return cmp.Compare(a.seq, b.seq) })
	out := make([]Open, len(list))
	for i, p := range list {
		out[i] = s.openOf(p)
	}
	return out
}

// openOf copies p; s.mu must be held.
func (s *Service) openOf(p *pending) Open {
	req := p.req
	req.Approvers, req.Params = slices.Clone(req.Approvers), maps.Clone(req.Params)
	return Open{ID: p.id, Request: req, Recipients: slices.Clone(p.reached), UIUsers: slices.Clone(p.uiUsers),
		Approvers: slices.Sorted(maps.Keys(p.approvers)), CreatedAt: p.created, ExpiresAt: p.expires}
}

// CancelAgent ends the open requests of an agent that was revoked, or whose mandate was,
// and returns how many (cause revoked).
func (s *Service) CancelAgent(clientID string) int {
	if clientID == "" {
		return 0
	}
	return s.cancel(func(p *pending) bool { return p.req.ClientID == clientID }, audit.CauseRevoked)
}

// Withdraw takes a person out of every open request, e.g. after they were removed from
// the approvers: their answer then counts as one from anyone else (on a phone it ends
// the request as invalid_response). It returns how many requests were affected.
func (s *Service) Withdraw(userID string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.byID {
		if !p.done && p.approvers[userID] {
			delete(p.approvers, userID)
			n++
		}
	}
	return n
}

// StopAnswers closes the door on shutdown: from now on every answer, on a phone or in
// the UI, is discarded and logged like one to a request that is no longer open. It holds
// the lock answers are taken under, so an answer is either taken before (and settled by
// the gateway) or discarded; requests still open end at the next start as interrupted,
// which then is true: nobody's answer was accepted (SPEC-v0 section 11.1 items 8 and 9).
func (s *Service) StopAnswers() {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.stopped = true
}

// IsOpen tells whether the request with the ID still waits for an answer.
func (s *Service) IsOpen(id string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	p, ok := s.byID[id]
	return ok && !p.done
}

// CancelRequest withdraws the open request with the ID for its agent (cause withdrawn,
// SPEC-v0 section 11.1 item 8). It is no answer: a request that was answered or ended
// already stays as it is, and false is returned. The caller checks that the agent owns it.
func (s *Service) CancelRequest(id string) bool {
	if id == "" {
		return false
	}
	return s.cancel(func(p *pending) bool { return p.id == id }, audit.CauseWithdrawn) == 1
}

// CancelAll ends every open request (emergency stop) and returns how many.
func (s *Service) CancelAll() int {
	return s.cancel(func(*pending) bool { return true }, audit.CauseEmergencyStop)
}

func (s *Service) cancel(match func(*pending) bool, cause string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := 0
	for _, p := range s.byID {
		if !p.done && match(p) {
			p.done = true
			p.result <- Result{Outcome: OutcomeCancelled, Cause: cause, At: s.cfg.Now()}
			n++
		}
	}
	return n
}

var _ platform.Inbox = (*Service)(nil)

// Answered takes a choice made on a request's message (platform.Inbox), e.g. a button of
// the Companion App. It may run on the read loop of an adapter: it never calls one
// synchronously. An answer counts only from a login of the gateway's sign-in source of
// an approver of the request (S6-F4), over an adapter the request was sent over (S5-F4);
// any other, also from no user, ends it as invalid_response.
func (s *Service) Answered(a platform.Answer) {
	var nonce string
	approve := false
	switch {
	case strings.HasPrefix(a.Choice, approvePrefix):
		nonce, approve = strings.TrimPrefix(a.Choice, approvePrefix), true
	case strings.HasPrefix(a.Choice, denyPrefix):
		nonce = strings.TrimPrefix(a.Choice, denyPrefix)
	default:
		return // not ours
	}
	user := a.User
	if !noncePattern.MatchString(nonce) {
		s.cfg.Logger.Warn("approval answer discarded: malformed", "user_id", Loggable(user))
		return
	}
	own := s.cfg.ServiceUser != nil && user != "" && user == s.cfg.ServiceUser()
	s.mu.Lock()
	p, ok := s.pending[hashKey(nonce)]
	if !ok || p.done || s.stopped {
		s.mu.Unlock()
		s.cfg.Logger.Warn("approval answer discarded: unknown, expired or already answered", "user_id", Loggable(user))
		return
	}
	p.done = true
	person, reason := p.answerer(a.Adapter, user)
	if reason == "" && own { // the account may have changed since the request went out
		reason = ReasonNoApprover
	}
	res := Result{Outcome: OutcomeRejected, By: person, Via: ViaPush, At: s.cfg.Now()}
	if reason == "" {
		if approve {
			res.Outcome = OutcomeApproved
		}
		p.result <- res
		s.mu.Unlock()
		return
	}
	s.mu.Unlock()
	user = Loggable(user)
	switch reason {
	case ReasonAdapterNotUsed:
		s.cfg.Logger.Warn("approval answer over an adapter the request was not sent over, request denied",
			"user_id", user, "adapter", Loggable(a.Adapter), "reason", reason)
	case ReasonUnknownLogin:
		s.cfg.Logger.Warn("approval answer from no login of an approver, request denied",
			"user_id", user, "adapter", Loggable(a.Adapter), "reason", reason)
	case ReasonNoApprover:
		s.cfg.Logger.Warn("approval answer from someone who may not approve, request denied", "user_id", user)
	}
	res.Outcome = OutcomeInvalidResponse
	go s.refuse(p, res, a)
}

// refuse ends p with res, the answer a of someone who may not give it, and warns the
// approvers. Who that is may need the database: never on the read loop of an adapter.
func (s *Service) refuse(p *pending, res Result, a platform.Answer) {
	res.By = unknownUser
	if platform.ValidSubject(a.User) {
		ctx, cancel := context.WithTimeout(context.Background(), nameTimeout)
		defer cancel()
		var err error
		if res.By, err = s.cfg.Approvers.ActorID(ctx, a.Adapter, a.User); err != nil {
			s.cfg.Logger.Warn("not known whose account answered without the right", "user_id", a.User, "error", err)
		}
	}
	p.result <- res
	s.warn(p, res.By)
}

// warn tells the approvers of a request that someone else answered it.
func (s *Service) warn(p *pending, user string) {
	ctx, cancel := context.WithTimeout(context.Background(), warnTimeout)
	defer cancel()
	for _, r := range p.recipients {
		lang := s.language(r.Approver)
		n := platform.Message{Title: i18n.T(lang, i18n.ApprovalInvalidTitle, nil), Body: i18n.T(lang, i18n.ApprovalInvalidMessage,
			i18n.Args{"user": user, "agent": sanitize(p.req.Agent, maxName), "device": sanitize(p.req.Device, maxName),
				"action": i18n.ActionName(lang, p.req.Action)})}
		for _, device := range r.channels.Devices {
			if err := s.cfg.Notifier.Send(ctx, device, n); err != nil {
				s.cfg.Logger.Error("warning about an invalid approval answer not delivered", "approver", r.UserID, "error", err)
			}
		}
	}
}

func (s *Service) language(a Approver) i18n.Lang {
	if lang, ok := i18n.Parse(a.Language); ok {
		return lang
	}
	return s.householdLanguage()
}

func (s *Service) householdLanguage() i18n.Lang {
	if s.cfg.Language != nil {
		return s.cfg.Language()
	}
	return i18n.Default
}

// buildRequest is the message of a request in lang. The agent's reason is shown
// sanitized and marked as its claim.
func buildRequest(lang i18n.Lang, req Request, nonce string) platform.Message {
	agentName, device := sanitize(req.Agent, maxName), sanitize(req.Device, maxName)
	args := i18n.Args{"agent": agentName, "device": device, "action": i18n.ActionName(lang, req.Action)}
	message := i18n.ApprovalMessage
	if req.Action == "read" {
		message = i18n.ApprovalMessageRead
	} else if state := sanitize(req.State, maxName); state != "" {
		// The state the request starts from (SPEC-v0 section 11.1 item 10); executed only
		// while it holds.
		message, args["state"] = i18n.ApprovalMessageState, state
	}
	lines := []string{i18n.T(lang, message, args), i18n.T(lang, i18n.ApprovalExpand, nil)}
	// What is confirmed (SPEC-v0 section 11.1 item 2): the agent by its identifier next
	// to the name it claims, and the device by its ID; names can look alike, IDs cannot.
	lines = append(lines, i18n.T(lang, i18n.ApprovalIdentity, i18n.Args{"client_id": shownID(req.ClientID), "entity_id": shownID(req.EntityID)}))
	// The answer also says whether the household wants the deny (SPEC-v0 section 11.1
	// item 2).
	if rule := sanitize(req.WouldDenyRule, maxName); rule != "" {
		lines = append(lines, i18n.T(lang, i18n.ApprovalWouldDeny, i18n.Args{"rule": rule}))
	}
	if params := formatParams(req.Params); params != "" {
		lines = append(lines, i18n.T(lang, i18n.ApprovalParams, i18n.Args{"params": params}))
	}
	if reason := sanitize(req.Reason, maxReason); reason != "" {
		lines = append(lines, i18n.T(lang, i18n.ApprovalReason, i18n.Args{"reason": reason}))
	}
	lines = append(lines, i18n.T(lang, i18n.ApprovalNoAnswer, nil))
	return platform.Message{
		Title: i18n.T(lang, i18n.ApprovalTitle, i18n.Args{"agent": agentName}),
		Body:  strings.Join(lines, "\n"),
		Choices: []platform.Choice{
			{ID: approvePrefix + nonce, Label: i18n.T(lang, i18n.ApprovalApprove, nil)},
			{ID: denyPrefix + nonce, Label: i18n.T(lang, i18n.ApprovalDeny, nil), Destructive: true},
		},
	}
}

// maxSchemeLength is the longest URI scheme shownID removes (SPEC-v0 section 3.3: 32).
const maxSchemeLength = 32

// shownID shows an identifier: the characters identifiers have (SPEC-v0 sections 3.3 and
// 3.4) and nothing else, without a scheme so that it reads as a name, not a link, and
// at most maxID characters.
func shownID(id string) string {
	// Any scheme, in any case and repeated ("HTTPS://https://…"), goes.
	for {
		i := strings.Index(id, "://")
		if i < 0 || i > maxSchemeLength {
			break
		}
		id = id[i+3:]
	}
	var b strings.Builder
	for _, r := range id {
		if b.Len() >= maxID {
			break
		}
		if r < 0x80 && (unicode.IsLetter(r) || unicode.IsDigit(r) || strings.ContainsRune("._~:/-", r)) {
			b.WriteRune(r)
		}
	}
	return b.String()
}

// Shown limits of untrusted text, as in the push: the agent's reason and names.
const (
	ShownReasonMax = maxReason
	ShownNameMax   = maxName
)

// Param is one field of the service data as the push shows it.
type Param struct {
	Name  string
	Value string
}

// ShownParams returns the service data as the push shows it (security review S1): sorted
// by name, each name and value sanitized and cut to ShownNameMax.
func ShownParams(params map[string]any) []Param {
	out := make([]Param, 0, len(params))
	for _, k := range slices.Sorted(maps.Keys(params)) {
		out = append(out, Param{Name: sanitize(k, maxName), Value: sanitize(fmt.Sprint(params[k]), maxName)})
	}
	return out
}

// ShownText sanitizes untrusted text as the push does and cuts it to limit runes.
func ShownText(text string, limit int) string {
	return sanitize(text, limit)
}

// formatParams shows the service data as sorted name=value pairs, sanitized.
func formatParams(params map[string]any) string {
	parts := make([]string, 0, len(params))
	for _, k := range slices.Sorted(maps.Keys(params)) {
		parts = append(parts, sanitize(k, maxName)+"="+sanitize(fmt.Sprint(params[k]), maxName))
	}
	return sanitize(strings.Join(parts, ", "), maxReason)
}

// sanitize makes untrusted text safe to show to a human (untrusted.ForNotification).
func sanitize(s string, limit int) string {
	return untrusted.ForNotification(s, limit)
}

// Loggable is a user ID or an adapter name from an answer as it may appear in the log:
// the value if it is a plain term, else "unknown". Answers are untrusted.
func Loggable(term string) string {
	if platform.ValidSubject(term) {
		return term
	}
	return unknownUser
}

// ReasonAdapterNotUsed is logged when an answer comes from an adapter the request was
// not sent over (S5-F4).
const ReasonAdapterNotUsed = "adapter_not_used"

// ReasonUnknownLogin is logged when an answer names an approver but comes from no login
// of theirs of the gateway's sign-in source (S6-F4): another adapter, or a user ID that is
// no login of the person it names.
const ReasonUnknownLogin = "unknown_login"

// ReasonNoApprover: the answer is from no approver of the request at all.
const ReasonNoApprover = "no_approver"

// answerer returns the approver of p who answered over adapter as user, or why the answer
// does not count (Answerer).
func (p *pending) answerer(adapter, user string) (string, string) {
	return Answerer(p.logins, p.approvers, p.adapters, adapter, user)
}

// Answerer returns the person who answered a request by push over adapter as user, or
// why the answer does not count: the login (adapter, user) must be a login of the
// sign-in source among logins (S6-F4), its person one of approvers, and adapter one the
// request went over (S5-F4). The reason is ReasonAdapterNotUsed or ReasonUnknownLogin
// for an approver's ID, else ReasonNoApprover. approval and ctwatch share it.
func Answerer(logins people.Logins, approvers, adapters map[string]bool, adapter, user string) (person, reason string) {
	person, known := logins.Person(adapter, user)
	switch {
	case user == "":
		return "", ReasonNoApprover
	case !adapters[adapter] && approvers[user]:
		return "", ReasonAdapterNotUsed
	case !adapters[adapter]:
		return "", ReasonNoApprover
	case !known && approvers[user]:
		return "", ReasonUnknownLogin
	case !known || !approvers[person]:
		return "", ReasonNoApprover
	}
	return person, ""
}

func newNonce() string {
	var b [nonceBytes]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read never fails (Go ≥ 1.24)
	return hex.EncodeToString(b[:])
}

func hashKey(nonce string) string {
	sum := sha256.Sum256([]byte(nonce))
	return hex.EncodeToString(sum[:])
}
