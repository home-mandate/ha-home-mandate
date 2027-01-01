// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"context"
	"slices"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// The people of the house by their subjects, which are also their user names on the sign-in
// page, and the gateway's own account.
const (
	Approver = "admin-approver" // an administrator
	Other    = "admin-other"    // another administrator
	Plain    = "user-plain"     // no administrator
	Service  = "home-mandate"
)

// persons are the accounts of the house.
func persons() []platform.Person {
	return []platform.Person{
		{Subject: Approver, Name: "Admin Approver", Admin: true, Active: true},
		{Subject: Other, Name: "Admin Other", Admin: true, Active: true},
		{Subject: Plain, Name: "User Plain", Active: true},
		{Subject: Service, Name: "Home-Mandate", Admin: true, Active: true},
	}
}

// person is the account subject, false if there is none that a human uses.
func person(subject string) (platform.Person, bool) {
	i := slices.IndexFunc(persons(), func(p platform.Person) bool { return p.Subject == subject && subject != Service })
	if i < 0 {
		return platform.Person{}, false
	}
	return persons()[i], true
}

// identity are the people of the house (platform.Identity).
type identity struct{ h *House }

// Persons returns the accounts, ErrAway while the house is not connected.
func (i identity) Persons(ctx context.Context) ([]platform.Person, error) {
	if err := i.h.reachable(ctx); err != nil {
		return nil, err
	}
	return persons(), nil
}

// HouseholdPersons returns the three people with their phones.
func (i identity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	if err := i.h.reachable(ctx); err != nil {
		return nil, err
	}
	var out []platform.HouseholdPerson
	for _, p := range persons() {
		if p.Subject == Service {
			continue
		}
		member := platform.HouseholdPerson{Subject: p.Subject, Name: p.Name}
		for _, ph := range phones() {
			if ph.owner == p.Subject {
				member.Devices = append(member.Devices, ph.binding)
			}
		}
		out = append(out, member)
	}
	return out, nil
}

// reachable is nil while the house answers questions.
func (h *House) reachable(ctx context.Context) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.reached(ctx)
}

// reached is reachable with h.mu held.
func (h *House) reached(ctx context.Context) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	if h.away() {
		return ErrAway
	}
	return nil
}

// away tells whether nobody reaches the house: its connection is lost, or it does not run.
// h.mu is held.
func (h *House) away() bool { return !h.connected || h.host == nil }
