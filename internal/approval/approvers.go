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
	// State and Name are what the adapter found behind the channel when the approvers
	// were listed (Approvers.SetResolver): empty when it was not asked, e.g. on the
	// command line. They are not stored.
	State platform.ChannelState
	Name  string
}

// LegacyAdapter is the adapter of every device stored before channels had adapters
// (migration 0026 sets it) and of the devices in journal rows of the old form: Home
// Assistant's (hass.AdapterName, which cmd/home-mandate checks).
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

// Reach is shown in the settings, so that nobody believes a person is asked who is not.
func (ap Approver) Reach(admin bool) Reach {
	return Reach{Normal: ap.Channels(false, admin).Reachable(), Critical: ap.Channels(true, admin).Reachable()}
}

// How a kind of request reaches a person (decision S9): by push to a device, only in the
// UI (seen only while it is open), or not at all.
const (
	ReachPush = "push"
	ReachUI   = "ui"
	ReachNone = "none"
)

// ReachBy returns the channel ordinary and critical requests reach ap by, with the
// administrator role now.
func (ap Approver) ReachBy(admin bool) (normal, critical string) {
	by := func(c Channels) string {
		switch {
		case len(c.Devices) > 0:
			return ReachPush
		case c.UI:
			return ReachUI
		}
		return ReachNone
	}
	return by(ap.Channels(false, admin)), by(ap.Channels(true, admin))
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
		if slices.ContainsFunc(ap.Devices[:i], func(other Device) bool { return platform.SameDevice(other.Channel, d.Channel) }) {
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

// errDuplicateDevice means a person has the same channel twice.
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

	// resolvers are the adapters' views of the stored channels by adapter, set before
	// the approvers are used concurrently (SetResolver).
	mu        sync.Mutex
	resolvers map[string]Resolver
	log       *slog.Logger
}

// ErrNoPersons means approvers are stored or answered without the persons
// (NewApprovers): nobody is added, and no answer counts.
var ErrNoPersons = errors.New("approval: no persons")

// NewApprovers returns the approvers in db; rec records who was added or removed. checks
// holds the check of each adapter by its name: a device is stored only if the check of
// its adapter admits its channel. persons are the gateway's persons in db; without them
// nobody can be added, and no answer counts.
func NewApprovers(db *sql.DB, rec Recorder, checks map[string]ChannelCheck, persons *people.Store) *Approvers {
	return &Approvers{db: db, rec: rec, checks: maps.Clone(checks), persons: persons, now: time.Now}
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
		if _, err := tx.ExecContext(ctx, `INSERT INTO approver_devices (user_id, adapter, kind, address, critical, binding) VALUES (?, ?, ?, ?, ?, ?)`,
			ap.UserID, d.Channel.Adapter, d.Channel.Kind, d.Channel.Address, d.Critical, nullable(d.Channel.Binding)); err != nil {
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

// ensurePerson makes sure the approver userID is a person within tx, the transaction of
// the change: a change refused (another version, a device) leaves no person behind. Their
// user ID is a subject of the sign-in source, whose person has the same ID
// (people.LegacySource). If the sign-in source gave another ID, the approver is refused:
// the approvers name persons by the subjects of Home Assistant until the API names
// persons otherwise. remember is to be called once tx is committed.
func (a *Approvers) ensurePerson(ctx context.Context, tx *sql.Tx, userID string) (remember func(), err error) {
	id, remember, err := a.persons.EnsureSignInTx(ctx, tx, userID, people.SightingApprover)
	switch {
	case errors.Is(err, people.ErrLoginConflict):
		return nil, fmt.Errorf("%w: %w", ErrInvalidUserID, err)
	case err != nil:
		return nil, fmt.Errorf("approval: store approver: %w", err)
	case id != userID:
		return nil, fmt.Errorf("%w: the person of the sign-in has another ID", ErrInvalidUserID)
	}
	return remember, nil
}

// querier is a database or a transaction.
type querier interface {
	QueryContext(ctx context.Context, query string, args ...any) (*sql.Rows, error)
}

// List returns the approvers by user ID, each with their devices in the order of address,
// adapter and kind. With resolvers (SetResolver) it asks each adapter what is behind the
// devices now and stores what the adapter found: a device bound now (an address of exactly
// one device, F5) and one that followed its device to a new address (renamed on the
// platform, F3), each logged at info; every device of such an adapter carries its state
// and name. An adapter that cannot tell leaves its devices as stored, in state unknown.
func (a *Approvers) List(ctx context.Context) ([]Approver, error) {
	l, err := list(ctx, a.db)
	if err != nil {
		return nil, err
	}
	a.mu.Lock()
	resolvers, log := a.resolvers, a.log
	a.mu.Unlock()
	if len(resolvers) == 0 {
		return l, nil
	}
	if a.resolve(ctx, l, resolvers, log) {
		for i := range l {
			slices.SortFunc(l[i].Devices, func(x, y Device) int {
				return cmp.Or(cmp.Compare(x.Channel.Address, y.Channel.Address), cmp.Compare(x.Channel.Adapter, y.Channel.Adapter),
					cmp.Compare(x.Channel.Kind, y.Channel.Kind))
			})
		}
	}
	return l, nil
}

// SetResolver lets List ask adapter about its stored channels with r, logging to logger
// (nil: nowhere). To be called before the approvers are used.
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

// resolve fills the states of the devices of l and stores what the adapters found;
// it reports whether an address changed.
func (a *Approvers) resolve(ctx context.Context, l []Approver, resolvers map[string]Resolver, log *slog.Logger) (moved bool) {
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
		chs := make([]platform.Channel, len(devices))
		for i, d := range devices {
			chs[i] = d.Channel
		}
		statuses, err := r(ctx, chs)
		if err == nil && len(statuses) != len(chs) {
			err = fmt.Errorf("%d statuses for %d channels", len(statuses), len(chs))
		}
		if err != nil {
			log.Debug("approvers' devices not resolved", "adapter", adapter, "error", err)
			for _, d := range devices {
				d.State = platform.ChannelUnknown
			}
			continue
		}
		for i, d := range devices {
			st := statuses[i]
			d.State, d.Name = st.State, st.Name
			if !st.State.Valid() {
				d.State = platform.ChannelUnknown
			}
			if d.State == platform.ChannelOK && a.follow(ctx, users[i], d, st.Channel, log) && st.Channel.Address != chs[i].Address {
				moved = true
			}
		}
	}
	return moved
}

// follow stores now, the channel the adapter found for d of user, if the adapter may make
// that change: a binding for a device without one at the same address (F5), or the new
// address of a bound device (F3). It reports whether d changed.
func (a *Approvers) follow(ctx context.Context, user string, d *Device, now platform.Channel, log *slog.Logger) bool {
	old := d.Channel
	bind := old.Binding == "" && now.Binding != "" && now.Address == old.Address
	move := old.Binding != "" && now.Binding == old.Binding && now.Address != old.Address
	if !bind && !move || now.Adapter != old.Adapter || now.Kind != old.Kind || checkDevice(now, a.checks) != nil {
		return false
	}
	res, err := a.db.ExecContext(ctx, `UPDATE approver_devices SET address = ?, binding = ?
		WHERE user_id = ? AND adapter = ? AND kind = ? AND address = ? AND binding IS ?`,
		now.Address, now.Binding, user, old.Adapter, old.Kind, old.Address, nullable(old.Binding))
	if err != nil {
		log.Warn("approver's device not updated", "approver", user, "adapter", old.Adapter, "address", old.Address, "error", err)
		return false
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		return false // changed meanwhile: the next list sees it
	}
	d.Channel = now
	if move {
		log.Info("approver's device renamed: following it", "approver", user, "adapter", old.Adapter, "old_address", old.Address, "new_address", now.Address)
	} else {
		log.Info("approver's device bound", "approver", user, "adapter", old.Adapter, "address", old.Address)
	}
	return true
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
	rows, err := q.QueryContext(ctx, `SELECT a.user_id, a.language, a.ui, a.ui_critical, a.created_at, d.adapter, d.kind, d.address, d.critical, d.binding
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
		var critical sql.NullBool
		if err := rows.Scan(&ap.UserID, &ap.Language, &ap.UI, &ap.UICritical, &created, &adapter, &kind, &address, &critical, &binding); err != nil {
			return nil, fmt.Errorf("approval: list approvers: %w", err)
		}
		device := Device{Channel: platform.Channel{Adapter: adapter.String, Kind: platform.ChannelKind(kind.String), Address: address.String,
			Binding: binding.String}, Critical: critical.Bool}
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
