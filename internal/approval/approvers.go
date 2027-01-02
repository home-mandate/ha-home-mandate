// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"cmp"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/platform"
)

var (
	// ErrInvalidApprover means an approver's user ID, devices, channels or language are
	// invalid.
	ErrInvalidApprover = errors.New("approval: invalid approver")
	// ErrInvalidUserID is the ErrInvalidApprover of the user ID: no valid subject, the
	// command line's actor, or the ID of no person of the sign-in source of its own.
	ErrInvalidUserID = fmt.Errorf("%w: user ID", ErrInvalidApprover)
	// ErrApproverNotFound means there is no such approver.
	ErrApproverNotFound = errors.New("approval: approver not found")
	// ErrApproversChanged means the approvers changed since the version a change was based
	// on: the first change wins, the later one is refused and nothing is stored.
	ErrApproversChanged = errors.New("approval: approvers changed meanwhile")
	// ErrUINeedsAdmin means the UI channel was chosen for someone who is no Home
	// Assistant administrator; only administrators can open the UI.
	ErrUINeedsAdmin = errors.New("approval: answering in the UI needs an administrator")
)

// maxDevices bounds the devices of one person.
const maxDevices = 5

// An approver's user ID is a subject of the contract (platform.ValidSubject), the form of
// the approver strings a mandate may contain (SPEC-v0 schema). Devices must be channels
// their adapter admits (ChannelCheck).

// Approver is a person who answers approval requests (decision F2), named by the person's
// ID (internal/people; for a person of Home Assistant their user ID): on
// any of their devices, and if UI is set also in the Home-Mandate UI, there for
// critical actions only with UICritical. At least one channel is required.
type Approver struct {
	UserID     string
	Devices    []Device
	UI         bool
	UICritical bool
	Language   string // "", "de" or "en"; "" means the household language
	CreatedAt  time.Time
}

// Device is a device of a person that an adapter delivers messages to, e.g. a phone with
// Home Assistant's Companion App (adapter hass, kind push, the notify service
// mobile_app_pixel_9 as address). Critical tells whether it also gets critical requests:
// a phone asks for unlocking before a button counts (iOS), the Mac app and Android do not,
// so the UI proposes on only for iOS (decision S11).
type Device struct {
	Channel  platform.Channel
	Critical bool
	// NeedsChoice marks a device without a binding whose first resolution found no single
	// device of its address: it is never bound by itself, only by an administrator's
	// choice (a binding stored with it). Stored; no part of the version.
	NeedsChoice bool
	// State, Name and BlockedBy are what the adapter found behind the channel when the
	// approvers were listed (Approvers.SetResolver; platform.ChannelStatus): empty when
	// it was not asked, e.g. on the command line. They are not stored.
	State     platform.ChannelState
	Name      string
	BlockedBy string
	// Kept, set by a caller of PutIf, leaves the device as the person has it stored: its
	// Channel names it, its binding and NeedsChoice are taken from the store within the
	// change. Only Critical changes.
	Kept bool
}

// LegacyAdapter is the adapter of every device stored before channels had adapters
// (migration 0026 sets it) and of the devices in journal rows of the old form: Home
// Assistant's (hass.AdapterName, which a test of the package server checks).
const LegacyAdapter = "hass"

// ChannelCheck is an adapter's check of a channel it is to deliver to
// (platform.ChannelDirectory.CheckChannel): nil if it can.
type ChannelCheck func(platform.Channel) error

// Resolver is an adapter's view of the channels stored (platform.ChannelDirectory.Resolve).
type Resolver func(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error)

// Channels is how one approver is reached for one request.
type Channels struct {
	Devices []platform.Channel
	UI      bool
}

// Reachable tells whether there is at least one channel.
func (c Channels) Reachable() bool {
	return len(c.Devices) > 0 || c.UI
}

// Channels returns the channels of ap for a request: every device, for a critical
// action only those with Critical; the UI only for an administrator and, for a critical
// action, only with UICritical (a browser asks for no unlocking).
func (ap Approver) Channels(critical, admin bool) Channels {
	var devices []platform.Channel
	for _, d := range ap.Devices {
		if !critical || d.Critical {
			devices = append(devices, d.Channel)
		}
	}
	return Channels{Devices: devices, UI: ap.UI && admin && (!critical || ap.UICritical)}
}

// Reach tells whether a person can be reached for ordinary and for critical requests.
type Reach struct {
	Normal   bool
	Critical bool
}

// Reach is shown in the settings, so that nobody believes a person is asked who is not:
// ReachBy, reachable by push or in the UI.
func (ap Approver) Reach(admin bool) Reach {
	normal, critical := ap.ReachBy(admin)
	reachable := func(by string) bool { return by == ReachPush || by == ReachUI }
	return Reach{Normal: reachable(normal), Critical: reachable(critical)}
}

// How a kind of request reaches a person (decision S9): by push to a device, only in the
// UI (seen only while it is open), or not at all.
const (
	ReachPush = "push"
	ReachUI   = "ui"
	ReachNone = "none"
)

// ReachBy returns the channel ordinary and critical requests reach ap by, with the
// administrator role now. A device counts as push unless its adapter found it not
// reaching its device (a State other than ok; none: not asked, as on the command line).
// Without such a device the UI counts, where it applies; only if nothing else reaches ap,
// a device the adapter could not check makes it ReachUnknown, never reachable. What
// critical requests reach, ordinary ones reach too. Channels stays as stored: the adapter
// decides each time it sends.
func (ap Approver) ReachBy(admin bool) (normal, critical string) {
	by := func(critical bool) string {
		unknown := false
		for _, d := range ap.Devices {
			if critical && !d.Critical {
				continue
			}
			switch d.State {
			case "", platform.ChannelOK:
				return ReachPush
			case platform.ChannelUnknown:
				unknown = true
			}
		}
		switch {
		case ap.Channels(critical, admin).UI:
			return ReachUI
		case unknown:
			return ReachUnknown
		}
		return ReachNone
	}
	return by(false), by(true)
}

// CheckUI refuses the UI channel for someone who is no administrator. The API calls it
// when saving; requests and answers check the administrator again each time.
func CheckUI(ap Approver, admin bool) error {
	if ap.UI && !admin {
		return ErrUINeedsAdmin
	}
	return nil
}

// validate checks ap; each device must pass platform.CheckChannel and the check of its
// adapter in checks, once. An adapter without a check delivers to nothing.
func (ap Approver) validate(checks map[string]ChannelCheck) error {
	// The command line's actor is never a person (people.CommandLine).
	if !platform.ValidSubject(ap.UserID) || ap.UserID == people.CommandLine {
		return ErrInvalidUserID
	}
	if len(ap.Devices) > maxDevices {
		return fmt.Errorf("%w: more than %d devices", ErrInvalidApprover, maxDevices)
	}
	for i, d := range ap.Devices {
		if slices.ContainsFunc(ap.Devices[:i], func(other Device) bool {
			return platform.SameDevice(other.Channel, d.Channel) || d.Channel.Binding != "" && other.Channel.Adapter == d.Channel.Adapter &&
				other.Channel.Binding == d.Channel.Binding
		}) {
			return fmt.Errorf("%w: device %q: %w", ErrInvalidApprover, d.Channel.Address, errDuplicateDevice)
		}
		if err := checkDevice(d.Channel, checks); err != nil {
			return fmt.Errorf("%w: device %q: %w", ErrInvalidApprover, d.Channel.Address, err)
		}
	}
	switch {
	case len(ap.Devices) == 0 && !ap.UI:
		return fmt.Errorf("%w: no channel", ErrInvalidApprover)
	case ap.UICritical && !ap.UI:
		return fmt.Errorf("%w: critical actions in the UI without the UI", ErrInvalidApprover)
	}
	if ap.Language != "" {
		if _, ok := i18n.Parse(ap.Language); !ok || len(ap.Language) != 2 {
			return fmt.Errorf("%w: language must be de or en", ErrInvalidApprover)
		}
	}
	return nil
}

// errDuplicateDevice means a person has the same channel twice, or one device (binding)
// at two addresses.
var errDuplicateDevice = errors.New("each device once")

// checkDevice applies the contract's and the adapter's check to ch; the error says why
// it was refused (platform.ErrInvalidChannel).
func checkDevice(ch platform.Channel, checks map[string]ChannelCheck) error {
	if err := platform.CheckChannel(ch); err != nil {
		return err
	}
	check := checks[ch.Adapter]
	if check == nil {
		return fmt.Errorf("%w: adapter: no such adapter", platform.ErrInvalidChannel)
	}
	return check(ch)
}

// Recorder writes audit entries within a transaction (audit.Log).
type Recorder interface {
	AppendTx(ctx context.Context, tx *sql.Tx, e audit.Entry) (int64, error)
}

// Approvers stores the approvers. Adding and removing someone is recorded in the audit
// log (approver.changed, SPEC-v0 section 11.1) in the transaction of the change; their
// channels are local settings. Every approver is a person (internal/people): one being
// added is a sighting of their login of the sign-in source.
type Approvers struct {
	db      *sql.DB
	rec     Recorder
	checks  map[string]ChannelCheck
	persons *people.Store
	now     func() time.Time

	// resolveTimeout bounds each adapter's answer in List.
	resolveTimeout time.Duration

	// mu guards the adapters' views of the stored channels by adapter (SetResolver),
	// the logger, and what List last saw: the state of each device (seen) and the
	// adapters that could not tell (failing), so that each turn for the worse is warned
	// of once.
	mu        sync.Mutex
	resolvers map[string]Resolver
	log       *slog.Logger
	seen      map[deviceKey]platform.ChannelState
	failing   map[string]bool
}

// deviceKey names a stored device.
type deviceKey struct {
	user, adapter, kind, address string
}

func keyOf(user string, ch platform.Channel) deviceKey {
	return deviceKey{user, ch.Adapter, string(ch.Kind), ch.Address}
}

// resolveTimeout is how long List waits for an adapter's view of the devices.
const resolveTimeout = 5 * time.Second

// ErrNoPersons means approvers are stored or answered without the persons
// (NewApprovers): nobody is added, and no answer counts.
var ErrNoPersons = errors.New("approval: no persons")

// NewApprovers returns the approvers in db; rec records who was added or removed. checks
// holds the check of each adapter by its name: a device is stored only if the check of
// its adapter admits its channel. persons are the gateway's persons in db; without them
// nobody can be added, and no answer counts.
func NewApprovers(db *sql.DB, rec Recorder, checks map[string]ChannelCheck, persons *people.Store) *Approvers {
	return &Approvers{db: db, rec: rec, checks: maps.Clone(checks), persons: persons, now: time.Now, resolveTimeout: resolveTimeout,
		seen: map[deviceKey]platform.ChannelState{}, failing: map[string]bool{}}
}

// Logins returns the logins of the sign-in source of the approvers ids (people.Store
// SignInLogins): an answer counts only from one of them. Without persons it is
// ErrNoPersons, and no request goes out.
func (a *Approvers) Logins(ctx context.Context, ids []string) (people.Logins, error) {
	if a.persons == nil {
		return nil, ErrNoPersons
	}
	return a.persons.SignInLogins(ctx, ids)
}

// HoldsLogin tells whether person signs in as the platform's account subject (people.Store
// HoldsSignIn): the one check whether someone is Home-Mandate's own account.
func (a *Approvers) HoldsLogin(ctx context.Context, person, subject string) (bool, error) {
	if a.persons == nil {
		return false, ErrNoPersons
	}
	return a.persons.HoldsSignIn(ctx, person, subject)
}

// ActorID is the name of the account subject of adapter in the audit log (people.Store
// ActorID): their person's ID, or one no person has.
func (a *Approvers) ActorID(ctx context.Context, adapter, subject string) (string, error) {
	if a.persons == nil {
		return unknownUser, ErrNoPersons
	}
	return a.persons.ActorID(ctx, people.Login{Source: adapter, Subject: subject})
}

// Put adds or replaces an approver with all their channels; by made the change.
func (a *Approvers) Put(ctx context.Context, ap Approver, by audit.Actor) error {
	return a.PutIf(ctx, ap, "", by)
}

// record writes the approver.changed entry of a change within its transaction: if the
// entry cannot be written, the change is rolled back with it.
func (a *Approvers) record(ctx context.Context, tx *sql.Tx, by audit.Actor, change, userID string) error {
	_, err := a.rec.AppendTx(ctx, tx, audit.Entry{Event: audit.EventApproverChanged, Actor: &by,
		Approver: &audit.Approver{Change: change, ID: userID}})
	return err
}

// PutIf is Put based on the version of the approvers the change started from; "" skips
// the check (the command line). Another version means ErrApproversChanged. Someone who
// was no approver before is an approver.changed audit entry with by as actor.
func (a *Approvers) PutIf(ctx context.Context, ap Approver, version string, by audit.Actor) error {
	if err := ap.validate(a.checks); err != nil {
		return err
	}
	if a.persons == nil {
		return ErrNoPersons
	}
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("approval: store approver: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkVersion(ctx, tx, version); err != nil {
		return err
	}
	if ap, err = a.withKept(ctx, tx, ap); err != nil {
		return err
	}
	remember, err := a.ensurePerson(ctx, tx, ap.UserID)
	if err != nil {
		return err
	}
	var known int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM approvers WHERE user_id = ?`, ap.UserID).Scan(&known); err != nil {
		return fmt.Errorf("approval: store approver: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `INSERT INTO approvers (user_id, language, ui, ui_critical, created_at) VALUES (?, ?, ?, ?, ?)
		ON CONFLICT (user_id) DO UPDATE SET language = excluded.language, ui = excluded.ui, ui_critical = excluded.ui_critical`,
		ap.UserID, ap.Language, ap.UI, ap.UICritical, a.now().UTC().Format(time.RFC3339Nano)); err != nil {
		return fmt.Errorf("approval: store approver: %w", err)
	}
	if _, err := tx.ExecContext(ctx, `DELETE FROM approver_devices WHERE user_id = ?`, ap.UserID); err != nil {
		return fmt.Errorf("approval: store devices: %w", err)
	}
	for _, d := range ap.Devices {
		if _, err := tx.ExecContext(ctx, `INSERT INTO approver_devices (user_id, adapter, kind, address, critical, binding, needs_choice) VALUES (?, ?, ?, ?, ?, ?, ?)`,
			ap.UserID, d.Channel.Adapter, d.Channel.Kind, d.Channel.Address, d.Critical, nullable(d.Channel.Binding),
			d.NeedsChoice && d.Channel.Binding == ""); err != nil {
			return fmt.Errorf("approval: store devices: %w", err)
		}
	}
	if known == 0 {
		if err := a.record(ctx, tx, by, audit.ApproverAdded, ap.UserID); err != nil {
			return err
		}
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("approval: store approver: %w", err)
	}
	remember()
	return nil
}

// withKept is ap with its Kept devices as they are stored now: one bound or marked since
// ap was read stays so, though that changes no version. If one is stored no longer, the
// approvers changed.
func (a *Approvers) withKept(ctx context.Context, tx *sql.Tx, ap Approver) (Approver, error) {
	if !slices.ContainsFunc(ap.Devices, func(d Device) bool { return d.Kept }) {
		return ap, nil
	}
	ap.Devices = slices.Clone(ap.Devices)
	for i, d := range ap.Devices {
		if !d.Kept {
			continue
		}
		binding, needsChoice, err := storedBinding(ctx, tx, ap.UserID, d.Channel)
		switch {
		case errors.Is(err, sql.ErrNoRows):
			return ap, ErrApproversChanged
		case err != nil:
			return ap, fmt.Errorf("approval: store devices: %w", err)
		}
		ap.Devices[i].Channel.Binding, ap.Devices[i].NeedsChoice = binding, needsChoice
	}
	return ap, ap.validate(a.checks) // one phone once, with the bindings as they are
}

// rowQuerier is a database or a transaction.
type rowQuerier interface {
	QueryRowContext(ctx context.Context, query string, args ...any) *sql.Row
}

// storedBinding is the binding ("" for none) and the mark of the stored device ch of
// user; sql.ErrNoRows if there is none.
func storedBinding(ctx context.Context, q rowQuerier, user string, ch platform.Channel) (binding string, needsChoice bool, err error) {
	var b sql.NullString
	err = q.QueryRowContext(ctx, `SELECT binding, needs_choice FROM approver_devices WHERE user_id = ? AND adapter = ? AND kind = ? AND address = ?`,
		user, ch.Adapter, ch.Kind, ch.Address).Scan(&b, &needsChoice)
	return b.String, needsChoice, err
}

// ensurePerson makes sure the approver userID is a person within tx, the transaction of
// the change: a change refused (another version, a device) leaves no person behind. A
// userID that is no person's is ErrInvalidUserID (people.Store.EnsureApproverTx).
// remember is to be called once tx is committed.
func (a *Approvers) ensurePerson(ctx context.Context, tx *sql.Tx, userID string) (remember func(), err error) {
	remember, err = a.persons.EnsureApproverTx(ctx, tx, userID)
	switch {
	case errors.Is(err, people.ErrLoginConflict), errors.Is(err, people.ErrUnknownPerson):
		return nil, fmt.Errorf("%w: %w", ErrInvalidUserID, err)
	case err != nil:
		return nil, fmt.Errorf("approval: store approver: %w", err)
	}
	return remember, nil
}

// querier is a database or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// List returns the approvers by user ID, each with their devices in the order of address,
// adapter and kind. With resolvers (SetResolver) it asks each adapter what is behind the
// devices now (resolve): every device of such an adapter carries its state, name and
// blocked_by, and a device without a binding gets one at its first resolution if exactly
// one device has its address (F5), else it waits for an administrator's choice for good.
// Nothing else is stored: a bound device whose device has another address now is changed,
// and nothing is sent to it until an administrator chooses it again (F3). An adapter that
// cannot tell in time leaves its devices as stored, in state unknown.
func (a *Approvers) List(ctx context.Context) ([]Approver, error) {
	l, err := list(ctx, a.db)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	resolvers, log := a.resolvers, a.log
	a.mu.Unlock()
	if len(resolvers) > 0 {
		a.resolve(ctx, l, resolvers, log)
	}
	return l, nil
}

// logger is where the approvers warn: nowhere before SetResolver.
func (a *Approvers) logger() *slog.Logger {
	a.mu.Lock()
	defer a.mu.Unlock()
	if a.log == nil {
		return slog.New(slog.DiscardHandler)
	}
	return a.log
}

// SetResolver lets List ask adapter about its stored channels with r, logging to logger
// (nil: nowhere).
func (a *Approvers) SetResolver(adapter string, r Resolver, logger *slog.Logger) {
	if logger == nil {
		logger = slog.New(slog.DiscardHandler)
	}
	a.mu.Lock()
	defer a.mu.Unlock()
	resolvers := maps.Clone(a.resolvers)
	if resolvers == nil {
		resolvers = map[string]Resolver{}
	}
	resolvers[adapter] = r
	a.resolvers, a.log = resolvers, logger
}

// resolve fills the states of the devices of l, binds the devices at their first
// resolution and warns of each device that turned bad since the last list.
func (a *Approvers) resolve(ctx context.Context, l []Approver, resolvers map[string]Resolver, log *slog.Logger) {
	seen := map[deviceKey]platform.ChannelState{}
	for adapter, r := range resolvers {
		var devices []*Device
		var users []string
		for i := range l {
			for j := range l[i].Devices {
				if d := &l[i].Devices[j]; d.Channel.Adapter == adapter {
					devices, users = append(devices, d), append(users, l[i].UserID)
				}
			}
		}
		if len(devices) == 0 {
			continue
		}
		statuses, err := a.ask(ctx, r, devices)
		gone := ctx.Err() != nil // the caller's own end says nothing about the adapter
		if gone {
			err = ctx.Err()
		}
		a.mu.Lock()
		turned := err != nil && !gone && !a.failing[adapter]
		if !gone {
			a.failing[adapter] = err != nil
		}
		a.mu.Unlock()
		if err != nil {
			if turned {
				log.Warn("approvers' devices not resolved: they count as unknown until the adapter answers", "adapter", adapter, "error", err)
			}
			for i, d := range devices {
				d.State = platform.ChannelUnknown
				seen[keyOf(users[i], d.Channel)] = a.lastSeen(keyOf(users[i], d.Channel))
			}
			continue
		}
		for i, d := range devices {
			key := keyOf(users[i], d.Channel)
			warned := a.apply(ctx, users[i], d, statuses[i], log)
			if !warned && d.State != platform.ChannelOK && d.State != platform.ChannelUnknown && d.State != a.lastSeen(key) {
				warnDevice(log, users[i], d, statuses[i].Channel)
			}
			seen[key] = d.State
			if d.State == platform.ChannelUnknown {
				seen[key] = a.lastSeen(key)
			}
		}
	}
	a.mu.Lock()
	a.seen = seen
	a.mu.Unlock()
}

// ask is r's answer for devices, within resolveTimeout; an answer of another count is an
// error.
func (a *Approvers) ask(ctx context.Context, r Resolver, devices []*Device) ([]platform.ChannelStatus, error) {
	chs := make([]platform.Channel, len(devices))
	for i, d := range devices {
		chs[i] = d.Channel
	}
	ctx, cancel := context.WithTimeout(ctx, a.resolveTimeout)
	defer cancel()
	statuses, err := r(ctx, chs)
	if err == nil && len(statuses) != len(chs) {
		err = fmt.Errorf("%d statuses for %d channels", len(statuses), len(chs))
	}
	return statuses, err
}

// lastSeen is the state the last list saw for key ("" if none).
func (a *Approvers) lastSeen(key deviceKey) platform.ChannelState {
	a.mu.Lock()
	defer a.mu.Unlock()
	return a.seen[key]
}

// apply takes the adapter's status st of d of user: its state, name and blocked_by, and at
// a device's first resolution its binding or the need of a choice. It reports whether it
// warned already.
func (a *Approvers) apply(ctx context.Context, user string, d *Device, st platform.ChannelStatus, log *slog.Logger) (warned bool) {
	d.State, d.Name, d.BlockedBy = st.State, st.Name, untrusted.Clean(st.BlockedBy, platform.MaxAddressLength)
	if !st.State.Valid() {
		d.State = platform.ChannelUnknown
	}
	switch {
	case d.Channel.Binding != "":
		return false
	case d.NeedsChoice:
		d.State = platform.ChannelNeedsChoice
		return false
	case d.State == platform.ChannelUnknown:
		return false // no resolution
	}
	return a.firstResolution(ctx, user, d, st, log)
}

// firstResolution binds d of user, which has no binding yet and needs no choice, to the
// device the adapter found if it found exactly one; otherwise d waits for an
// administrator's choice from now on. Both are stored only if nobody changed d meanwhile.
func (a *Approvers) firstResolution(ctx context.Context, user string, d *Device, st platform.ChannelStatus, log *slog.Logger) (warned bool) {
	old, now := d.Channel, st.Channel
	if d.State == platform.ChannelOK {
		sameChannel := now.Adapter == old.Adapter && now.Kind == old.Kind && now.Address == old.Address && now.Binding != ""
		if !sameChannel || checkDevice(now, a.checks) != nil {
			log.Warn("approver's device not bound: the adapter gave a binding it does not admit", "approver", user, "adapter", old.Adapter, "address", old.Address)
			warned = true
		} else if bound, err := a.bind(ctx, user, old, now.Binding); err != nil {
			storeFailed(ctx, log, "approver's device not bound", user, old, err)
			a.takeStored(ctx, user, d, now, err, log)
			return true
		} else if bound {
			d.Channel = now
			log.Info("approver's device bound", "approver", user, "adapter", old.Adapter, "address", old.Address, "binding", now.Binding)
			return false
		}
	}
	if err := a.needChoice(ctx, user, old); err != nil {
		storeFailed(ctx, log, "approver's device not marked as waiting for a choice", user, old, err)
		a.takeStored(ctx, user, d, now, err, log)
		return true
	}
	if !warned {
		args := []any{"approver", user, "adapter", old.Adapter, "address", old.Address, "state", string(d.State)}
		if d.BlockedBy != "" {
			args = append(args, "blocked_by", d.BlockedBy)
		}
		log.Warn("approver's device not bound: an administrator must choose it", args...)
	}
	d.NeedsChoice, d.State = true, platform.ChannelNeedsChoice
	return true
}

// takeStored gives d of user, whose first resolution was not stored because of err, what
// another list stored meanwhile (errChangedMeanwhile): its binding, ok if it is the one
// the adapter found here too (now), or the need of a choice. Otherwise d is unknown.
func (a *Approvers) takeStored(ctx context.Context, user string, d *Device, now platform.Channel, err error, log *slog.Logger) {
	found := d.State
	d.State = platform.ChannelUnknown
	if !errors.Is(err, errChangedMeanwhile) {
		return
	}
	binding, needsChoice, err := storedBinding(ctx, a.db, user, d.Channel)
	if err != nil {
		if !errors.Is(err, sql.ErrNoRows) {
			storeFailed(ctx, log, "approver's device not read again", user, d.Channel, err)
		}
		return
	}
	d.Channel.Binding, d.NeedsChoice = binding, needsChoice
	switch {
	case needsChoice:
		d.State = platform.ChannelNeedsChoice
	case binding != "" && binding == now.Binding:
		d.State = found
	}
}

// storeFailed logs that what a list found for the device ch of user was not stored: a
// warning, but only a debug line if another list stored it first (errChangedMeanwhile) or
// the caller of the list went away, which ended ctx.
func storeFailed(ctx context.Context, log *slog.Logger, msg, user string, ch platform.Channel, err error) {
	level := slog.LevelWarn
	if errors.Is(err, errChangedMeanwhile) || errors.Is(ctx.Err(), context.Canceled) {
		level = slog.LevelDebug
	}
	log.Log(context.Background(), level, msg, "approver", user, "adapter", ch.Adapter, "address", ch.Address, "error", err)
}

// bind stores binding for the device ch of user, which has none, unless another device
// of the person has it already (bound reports false then: the device needs a choice; one
// phone is stored once per person) or the device changed meanwhile.
func (a *Approvers) bind(ctx context.Context, user string, ch platform.Channel, binding string) (bound bool, err error) {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return false, err
	}
	defer func() { _ = tx.Rollback() }()
	var taken int
	if err := tx.QueryRowContext(ctx, `SELECT count(*) FROM approver_devices WHERE user_id = ? AND adapter = ? AND binding = ?
		AND NOT (kind = ? AND address = ?)`, user, ch.Adapter, binding, ch.Kind, ch.Address).Scan(&taken); err != nil {
		return false, err
	}
	if taken > 0 {
		return false, nil
	}
	res, err := tx.ExecContext(ctx, `UPDATE approver_devices SET binding = ?
		WHERE user_id = ? AND adapter = ? AND kind = ? AND address = ? AND binding IS NULL AND needs_choice = 0`,
		binding, user, ch.Adapter, ch.Kind, ch.Address)
	if err != nil {
		return false, err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false, cmp.Or(err, errChangedMeanwhile)
	}
	return true, tx.Commit()
}

// errChangedMeanwhile means a stored device changed while List looked at it: the next
// list sees it.
var errChangedMeanwhile = errors.New("changed meanwhile")

// needChoice marks the device ch of user, which has no binding, as waiting for an
// administrator's choice.
func (a *Approvers) needChoice(ctx context.Context, user string, ch platform.Channel) error {
	res, err := a.db.ExecContext(ctx, `UPDATE approver_devices SET needs_choice = 1
		WHERE user_id = ? AND adapter = ? AND kind = ? AND address = ? AND binding IS NULL AND needs_choice = 0`,
		user, ch.Adapter, ch.Kind, ch.Address)
	if err != nil {
		return err
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return cmp.Or(err, errChangedMeanwhile)
	}
	return nil
}

// warnDevice warns that d of user does not reach its device now, now being the channel
// the adapter found: by its binding and addresses and the ID of a device in the way,
// never by a name.
func warnDevice(log *slog.Logger, user string, d *Device, now platform.Channel) {
	ch := d.Channel
	switch d.State {
	case platform.ChannelChanged:
		args := []any{"approver", user, "adapter", ch.Adapter, "binding", ch.Binding, "address", ch.Address}
		if now.Address != ch.Address { // else the adapter delivers to none it has now
			args = append(args, "new_address", untrusted.Clean(now.Address, platform.MaxAddressLength))
		}
		log.Warn("approver's device has another address now: nothing is sent to it until an administrator chooses it again", args...)
	case platform.ChannelNeedsChoice:
		log.Warn("approver's device waits for an administrator's choice", "approver", user, "adapter", ch.Adapter, "address", ch.Address)
	default:
		args := []any{"approver", user, "adapter", ch.Adapter, "address", ch.Address, "binding", ch.Binding, "state", string(d.State)}
		if d.BlockedBy != "" {
			args = append(args, "blocked_by", d.BlockedBy)
		}
		log.Warn("approver's device not reachable", args...)
	}
}

// BindNotified gives each device of notified without a binding the binding its
// approver's stored device has now, after the adapters were asked (List): the journal's
// rows of 0.1.x have none, and the adapters send only to bound devices. A device its
// approver no longer has, or has without a binding, stays as it is, and so do all with an
// error, if the approvers cannot be read.
func (a *Approvers) BindNotified(ctx context.Context, notified []Notified) ([]Notified, error) {
	l, err := a.List(ctx)
	if err != nil {
		return notified, err
	}
	out := slices.Clone(notified)
	for i, n := range out {
		if n.Channel.Binding != "" {
			continue
		}
		j := slices.IndexFunc(l, func(ap Approver) bool { return ap.UserID == n.UserID })
		if j < 0 {
			continue
		}
		for _, d := range l[j].Devices {
			if platform.SameDevice(d.Channel, n.Channel) && d.Channel.Binding != "" {
				out[i].Channel.Binding = d.Channel.Binding
			}
		}
	}
	return out, nil
}

// nullable is s, NULL if empty.
func nullable(s string) sql.NullString {
	return sql.NullString{String: s, Valid: s != ""}
}

// Version identifies the current approvers (decision: the first change wins): it changes
// with every stored change, also of the order-free details, and is the same for the same
// approvers.
func (a *Approvers) Version(ctx context.Context) (string, error) {
	l, err := list(ctx, a.db)
	if err != nil {
		return "", err
	}
	return versionOf(l), nil
}

// versionOf hashes list; bindings are no part of it. A push channel of the legacy adapter is written as its address
// alone, as before channels had adapters, so that the version of approvers stored before
// stays the same; any other channel with adapter, kind and address. The forms cannot be
// mistaken for each other: after a quoted address comes the switch, never a quote.
func versionOf(list []Approver) string {
	h := sha256.New()
	for _, ap := range list {
		fmt.Fprintf(h, "%q %q %t %t", ap.UserID, ap.Language, ap.UI, ap.UICritical)
		for _, d := range ap.Devices {
			if ch := d.Channel; ch.Adapter != LegacyAdapter || ch.Kind != platform.ChannelPush {
				fmt.Fprintf(h, " %q %q", ch.Adapter, ch.Kind)
			}
			fmt.Fprintf(h, " %q %t", d.Channel.Address, d.Critical)
		}
		h.Write([]byte{'\n'})
	}
	return hex.EncodeToString(h.Sum(nil))[:32]
}

// checkVersion refuses a change based on another version; "" means no check.
func checkVersion(ctx context.Context, tx *sql.Tx, version string) error {
	if version == "" {
		return nil
	}
	current, err := list(ctx, tx)
	if err != nil {
		return err
	}
	if subtle.ConstantTimeCompare([]byte(versionOf(current)), []byte(version)) != 1 {
		return ErrApproversChanged
	}
	return nil
}

func list(ctx context.Context, q querier) ([]Approver, error) {
	rows, err := q.QueryContext(ctx, `SELECT a.user_id, a.language, a.ui, a.ui_critical, a.created_at, d.adapter, d.kind, d.address, d.critical, d.binding, d.needs_choice
		FROM approvers a LEFT JOIN approver_devices d USING (user_id) ORDER BY a.user_id, d.address, d.adapter, d.kind`)
	if err != nil {
		return nil, fmt.Errorf("approval: list approvers: %w", err)
	}
	defer rows.Close()
	var list []Approver
	for rows.Next() {
		var ap Approver
		var created string
		var adapter, kind, address, binding sql.NullString
		var critical, needsChoice sql.NullBool
		if err := rows.Scan(&ap.UserID, &ap.Language, &ap.UI, &ap.UICritical, &created, &adapter, &kind, &address, &critical, &binding, &needsChoice); err != nil {
			return nil, fmt.Errorf("approval: list approvers: %w", err)
		}
		device := Device{Channel: platform.Channel{Adapter: adapter.String, Kind: platform.ChannelKind(kind.String), Address: address.String,
			Binding: binding.String}, Critical: critical.Bool, NeedsChoice: needsChoice.Bool}
		if n := len(list); n > 0 && list[n-1].UserID == ap.UserID {
			list[n-1].Devices = append(list[n-1].Devices, device)
			continue
		}
		ap.CreatedAt, _ = time.Parse(time.RFC3339Nano, created)
		if address.Valid {
			ap.Devices = []Device{device}
		}
		list = append(list, ap)
	}
	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("approval: list approvers: %w", err)
	}
	return list, nil
}

// Remove deletes an approver with their devices; open requests to them stay open until
// their timeout, but the UI no longer accepts their answer. The removal is an
// approver.changed audit entry with by as actor.
func (a *Approvers) Remove(ctx context.Context, userID string, by audit.Actor) error {
	return a.RemoveIf(ctx, userID, "", by)
}

// RemoveIf is Remove based on a version of the approvers, as PutIf.
func (a *Approvers) RemoveIf(ctx context.Context, userID, version string, by audit.Actor) error {
	tx, err := a.db.BeginTx(ctx, nil)
	if err != nil {
		return fmt.Errorf("approval: remove approver: %w", err)
	}
	defer func() { _ = tx.Rollback() }()
	if err := checkVersion(ctx, tx, version); err != nil {
		return err
	}
	res, err := tx.ExecContext(ctx, `DELETE FROM approvers WHERE user_id = ?`, userID)
	if err != nil {
		return fmt.Errorf("approval: remove approver: %w", err)
	}
	if n, err := res.RowsAffected(); err != nil || n == 0 {
		return ErrApproverNotFound
	}
	if err := a.record(ctx, tx, by, audit.ApproverRemoved, userID); err != nil {
		return err
	}
	if err := tx.Commit(); err != nil {
		return fmt.Errorf("approval: remove approver: %w", err)
	}
	return nil
}
