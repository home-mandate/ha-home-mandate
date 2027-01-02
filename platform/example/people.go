// SPDX-License-Identifier: AGPL-3.0-or-later

package example

import (
	"context"
	"errors"

	"github.com/home-mandate/ha-home-mandate/platform"
)

var errAway = errors.New("no connection to the bus")

// users asks the bus for its accounts. It never answers from memory: who was an
// administrator a while ago may be none now.
func (a *Adapter) users(ctx context.Context) ([]user, error) {
	a.mu.Lock()
	l := a.line
	a.mu.Unlock()
	if l == nil {
		return nil, errAway
	}
	return l.Users(ctx)
}

// Persons lists every account of the bus.
func (a *Adapter) Persons(ctx context.Context) ([]platform.Person, error) {
	users, err := a.users(ctx)
	if err != nil {
		return nil, err
	}
	out := make([]platform.Person, 0, len(users))
	for _, u := range users {
		out = append(out, platform.Person{Subject: u.id, Name: u.name, Admin: u.admin && u.active, Active: u.active, System: u.service})
	}
	return out, nil
}

// HouseholdPersons lists the people who live in the house.
func (a *Adapter) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	users, err := a.users(ctx)
	if err != nil {
		return nil, err
	}
	var out []platform.HouseholdPerson
	for _, u := range users {
		if u.resident {
			out = append(out, platform.HouseholdPerson{Subject: u.id, Name: u.name})
		}
	}
	return out, nil
}
