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
	"log/slog"
	"sync"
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

	mu        sync.Mutex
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
	return &Directory{cfg: cfg}
}

// all returns the accounts, asking the platform when the last answer is older than TTL.
// A failed answer is never replaced by an older list. Accounts the contract refuses are
// left out; a later one with the same subject replaces an earlier one.
func (d *Directory) all(ctx context.Context) (map[string]platform.Person, error) {
	d.mu.Lock()
	defer d.mu.Unlock()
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
	ctx, cancel := context.WithTimeout(ctx, Timeout)
	defer cancel()
	list, err := d.cfg.Identity.Persons(ctx)
	if err != nil {
		d.bySubject, d.failure, d.failedAt = nil, errors.Join(ErrUnavailable, err), d.cfg.Now()
		return nil, d.failure
	}
	d.failure = nil
	bySubject := make(map[string]platform.Person, len(list))
	for _, p := range list {
		if err := platform.CheckPerson(p); err != nil {
			d.cfg.Logger.Warn("person of the adapter left out", "error", err)
			continue
		}
		bySubject[p.Subject] = p
	}
	d.bySubject, d.at = bySubject, d.cfg.Now()
	return bySubject, nil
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
// adapter's household per call, the accounts from memory. People the contract refuses are
// left out. Errors wrap ErrUnavailable.
func (d *Directory) Household(ctx context.Context) ([]Member, error) {
	all, err := d.all(ctx)
	if err != nil {
		return nil, err
	}
	list, err := d.cfg.Identity.HouseholdPersons(ctx)
	if err != nil {
		return nil, errors.Join(ErrUnavailable, err)
	}
	service := d.cfg.Service()
	out := []Member{}
	for _, h := range list {
		if err := platform.CheckHouseholdPerson(h); err != nil {
			d.cfg.Logger.Warn("person of the household left out", "error", err)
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
