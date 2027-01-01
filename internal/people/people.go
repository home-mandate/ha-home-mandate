// SPDX-License-Identifier: AGPL-3.0-or-later

// Package people is the core's view of the platform's people (#238 step 6): who is an
// administrator now, how a user is named, and the people of the household that can be
// approvers. It asks an adapter's platform.Identity and keeps its accounts for a short
// time; without a current answer nobody is an administrator (fail closed). Home-Mandate's
// own account and the platform's system accounts are never people.
package people

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// TTL bounds how long administrator rights and names are taken from memory (decision U2):
// withdrawn rights take effect within it.
const (
	TTL     = 30 * time.Second
	Timeout = 5 * time.Second
	// Retry: after a failed answer the platform is asked again only after this time;
	// meanwhile everyone is refused (still fail closed), and requests do not queue up
	// behind one slow call each.
	Retry = 3 * time.Second
)

// ErrUnavailable means the platform could not be asked who its people are.
var ErrUnavailable = errors.New("people: unavailable")

// Config wires a Directory.
type Config struct {
	// Identity is the adapter's; nil: nobody is anybody (every call fails closed).
	Identity platform.Identity
	// Service is Home-Mandate's own account on the platform, never a person; nil or empty
	// while unknown.
	Service func() string
	Now     func() time.Time
	Logger  *slog.Logger
}

// Directory are the platform's people as the core uses them. It is safe for concurrent
// use.
type Directory struct {
	cfg Config

	// turn holds a value while one caller uses the fields below, also during its call of the
	// platform, so that waiting for it can end with the caller's context.
	turn      chan struct{}
	at        time.Time
	bySubject map[string]platform.Person
	failedAt  time.Time
	failure   error
}

// New returns the directory of cfg.
func New(cfg Config) *Directory {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	if cfg.Logger == nil {
		cfg.Logger = slog.New(slog.DiscardHandler)
	}
	if cfg.Service == nil {
		cfg.Service = func() string { return "" }
	}
	return &Directory{cfg: cfg, turn: make(chan struct{}, 1)}
}

// take waits for the caller's turn at the accounts, at most as long as ctx lasts; an
// error means it was not given. The turn ends with leave.
func (d *Directory) take(ctx context.Context) error {
	select {
	case d.turn <- struct{}{}:
		return nil
	default:
	}
	select {
	case d.turn <- struct{}{}:
		return nil
	case <-ctx.Done():
		return fmt.Errorf("%w: %w", ErrUnavailable, ctx.Err())
	}
}

func (d *Directory) leave() { <-d.turn }

// all returns the accounts, asking the platform when the last answer is older than TTL.
// A failed answer is never replaced by an older list.
func (d *Directory) all(ctx context.Context) (map[string]platform.Person, error) {
	if err := d.take(ctx); err != nil {
		return nil, err
	}
	defer d.leave()
	now := d.cfg.Now()
	if d.bySubject != nil && now.Sub(d.at) < TTL && !now.Before(d.at) {
		return d.bySubject, nil
	}
	if d.cfg.Identity == nil {
		return nil, ErrUnavailable
	}
	if d.failure != nil && now.Sub(d.failedAt) < Retry && !now.Before(d.failedAt) {
		return nil, d.failure
	}
	return d.refresh(ctx)
}

// refresh asks the platform for the accounts and keeps the answer, also a failure; the
// caller has its turn. The call is shared by everyone waiting for it, so it does not end with the
// caller's context, only after Timeout. Accounts whose subject the contract refuses, and
// administrators that are not active, are left out; a name the contract refuses is
// dropped, the account stays. A later account with the same subject replaces an earlier
// one.
func (d *Directory) refresh(ctx context.Context) (map[string]platform.Person, error) {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), Timeout)
	defer cancel()
	list, err := d.cfg.Identity.Persons(ctx)
	if err != nil {
		d.bySubject, d.failure, d.failedAt = nil, fmt.Errorf("%w: %w", ErrUnavailable, err), d.cfg.Now()
		return nil, d.failure
	}
	d.failure = nil
	bySubject := make(map[string]platform.Person, len(list))
	for _, p := range list {
		p, ok := d.accept(p)
		if ok {
			bySubject[p.Subject] = p
		}
	}
	d.bySubject, d.at = bySubject, d.cfg.Now()
	return bySubject, nil
}

// accept is p as the core keeps it, false if it is left out; both logged.
func (d *Directory) accept(p platform.Person) (platform.Person, bool) {
	if !platform.ValidPersonName(p.Name) {
		d.warn("name of a person of the adapter left out", "name", p.Subject, "admin", p.Admin)
		p.Name = ""
	}
	if err := platform.CheckPerson(p); err != nil {
		d.warn("person of the adapter left out", fieldOf(err), p.Subject, "admin", p.Admin)
		return platform.Person{}, false
	}
	return p, true
}

// warn logs msg with the field and the subject if it has the contract's form: never an
// untrusted value of another form.
func (d *Directory) warn(msg, field, subject string, more ...any) {
	args := []any{"field", field}
	if platform.ValidSubject(subject) {
		args = append(args, "subject", subject)
	}
	d.cfg.Logger.Warn(msg, append(args, more...)...)
}

// fieldOf is the field an error of the contract names.
func fieldOf(err error) string {
	msg := err.Error()
	return msg[strings.LastIndex(msg, " ")+1:]
}

// SignedIn is who a sign-in named (platform.SignIn.Complete) as the core takes them: an
// error wrapping platform.ErrInvalidPerson if the subject is not of the contract's form,
// a name the contract refuses left out. Rights are never taken from a sign-in.
func SignedIn(p platform.Person) (platform.Person, error) {
	if !platform.ValidSubject(p.Subject) {
		return platform.Person{}, fmt.Errorf("%w: subject", platform.ErrInvalidPerson)
	}
	if !platform.ValidPersonName(p.Name) {
		p.Name = ""
	}
	return p, nil
}

// admin is the one rule of administrator rights: what the adapter reports, for an active
// account only.
func admin(p platform.Person) bool { return p.Admin && p.Active }

// IsAdmin tells whether subject is an administrator now; an error means it could not be
// checked, which callers treat as no.
func (d *Directory) IsAdmin(ctx context.Context, subject string) (bool, error) {
	all, err := d.all(ctx)
	if err != nil {
		return false, err
	}
	p, ok := all[subject]
	return ok && admin(p), nil
}

// IsAdminNow is IsAdmin with the platform asked now, whatever the cache holds, for the
// moments that admit agents; the answer, also a failure, is kept for everyone.
func (d *Directory) IsAdminNow(ctx context.Context, subject string) (bool, error) {
	if d.cfg.Identity == nil {
		return false, ErrUnavailable
	}
	all, err := d.askNow(ctx)
	if err != nil {
		return false, err
	}
	p, ok := all[subject]
	return ok && admin(p), nil
}

// askNow is refresh in the caller's turn.
func (d *Directory) askNow(ctx context.Context) (map[string]platform.Person, error) {
	if err := d.take(ctx); err != nil {
		return nil, err
	}
	defer d.leave()
	return d.refresh(ctx)
}

// OtherAdmin tells whether an administrator other than subject exists: an active person,
// neither a system account nor Home-Mandate's own.
func (d *Directory) OtherAdmin(ctx context.Context, subject string) (bool, error) {
	all, err := d.all(ctx)
	if err != nil {
		return false, err
	}
	service := d.cfg.Service()
	for id, p := range all {
		if id != subject && id != service && !p.System && admin(p) {
			return true, nil
		}
	}
	return false, nil
}

// Name returns the name of the account subject, false if it has none, is unknown or the
// platform cannot be asked.
func (d *Directory) Name(ctx context.Context, subject string) (string, bool) {
	if subject == "" {
		return "", false
	}
	all, err := d.all(ctx)
	if err != nil {
		return "", false
	}
	p, ok := all[subject]
	return p.Name, ok && p.Name != ""
}

// Member is a person of the household that can be an approver.
type Member struct {
	Subject string
	// Name is the person's name, else the account's; it may be empty.
	Name  string
	Admin bool
	// Person is what the adapter reported, for its channel directory (Reported).
	Person platform.HouseholdPerson
}

// Household returns the people of the household with an active account that is neither a
// system account nor Home-Mandate's own, in the adapter's order: one read of the
// adapter's household per call within Timeout, the accounts from memory. People whose
// subject or devices the contract refuses are left out, a name it refuses is dropped (the
// account's is shown). Errors wrap ErrUnavailable.
func (d *Directory) Household(ctx context.Context) ([]Member, error) {
	all, err := d.all(ctx)
	if err != nil {
		return nil, err
	}
	hctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	list, err := d.cfg.Identity.HouseholdPersons(hctx)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrUnavailable, err)
	}
	service := d.cfg.Service()
	out := []Member{}
	for _, h := range list {
		if !platform.ValidPersonName(h.Name) {
			d.warn("name of a person of the household left out", "name", h.Subject)
			h.Name = ""
		}
		if err := platform.CheckHouseholdPerson(h); err != nil {
			d.warn("person of the household left out", fieldOf(err), h.Subject)
			continue
		}
		p, ok := all[h.Subject]
		if !ok || h.Subject == service || p.System || !p.Active {
			continue
		}
		name := h.Name
		if name == "" {
			name = p.Name
		}
		out = append(out, Member{Subject: h.Subject, Name: name, Admin: admin(p), Person: h})
	}
	return out, nil
}

// Reported returns the people of members as the adapter reported them, in their order:
// what platform.ChannelDirectory.Channels takes.
func Reported(members []Member) []platform.HouseholdPerson {
	out := make([]platform.HouseholdPerson, 0, len(members))
	for _, m := range members {
		out = append(out, m.Person)
	}
	return out
}
