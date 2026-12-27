// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

import (
	"context"
	"errors"
	"net/http"
	"net/url"
	"slices"
	"sync"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Identity reports people for tests: the persons and household it was given, as copies,
// administrator rights switched with SetAdmin, and the failure set with Fail. It checks
// nothing, so that a test can hand the core what the contract refuses. It counts the
// calls and is safe for concurrent use.
type Identity struct {
	mu        sync.Mutex
	persons   []platform.Person
	household []platform.HouseholdPerson
	err       error
	calls     [2]int // Persons, HouseholdPersons
}

var _ platform.Identity = (*Identity)(nil)

// NewIdentity returns an identity of persons and household.
func NewIdentity(persons []platform.Person, household []platform.HouseholdPerson) *Identity {
	return &Identity{persons: slices.Clone(persons), household: cloneHousehold(household)}
}

// Persons returns a copy of the persons, or the failure.
func (i *Identity) Persons(context.Context) ([]platform.Person, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.calls[0]++
	if i.err != nil {
		return nil, i.err
	}
	return slices.Clone(i.persons), nil
}

// HouseholdPersons returns a copy of the household, or the failure.
func (i *Identity) HouseholdPersons(context.Context) ([]platform.HouseholdPerson, error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.calls[1]++
	if i.err != nil {
		return nil, i.err
	}
	return cloneHousehold(i.household), nil
}

// SetAdmin gives or takes the administrator rights of subject; an active account stays
// so. An unknown subject changes nothing.
func (i *Identity) SetAdmin(subject string, admin bool) {
	i.mu.Lock()
	defer i.mu.Unlock()
	for n := range i.persons {
		if i.persons[n].Subject == subject {
			i.persons[n].Admin = admin
		}
	}
}

// SetPersons replaces the persons.
func (i *Identity) SetPersons(persons []platform.Person) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.persons = slices.Clone(persons)
}

// SetHousehold replaces the household.
func (i *Identity) SetHousehold(household []platform.HouseholdPerson) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.household = cloneHousehold(household)
}

// Fail makes every call fail with err; nil answers again.
func (i *Identity) Fail(err error) {
	i.mu.Lock()
	defer i.mu.Unlock()
	i.err = err
}

// Calls returns how often Persons and HouseholdPersons were called.
func (i *Identity) Calls() (persons, household int) {
	i.mu.Lock()
	defer i.mu.Unlock()
	return i.calls[0], i.calls[1]
}

func cloneHousehold(h []platform.HouseholdPerson) []platform.HouseholdPerson {
	out := slices.Clone(h)
	for n := range out {
		out[n].Devices = slices.Clone(out[n].Devices)
	}
	return out
}

// IdentityJSON returns an identity that passes every answer of id through encoding/json,
// as the wire to an adapter in another process will; what does not come back the same is
// reported to tb, as with JSON. Errors pass as they are.
func IdentityJSON(tb testing.TB, id platform.Identity) platform.Identity {
	return jsonIdentity{tb: tb, id: id}
}

type jsonIdentity struct {
	tb testing.TB
	id platform.Identity
}

func (j jsonIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	out, err := j.id.Persons(ctx)
	if err != nil {
		return nil, err
	}
	return trip(j.tb, out), nil
}

func (j jsonIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	out, err := j.id.HouseholdPersons(ctx)
	if err != nil {
		return nil, err
	}
	return trip(j.tb, out), nil
}

// ErrSignInRefused is the error of SignIn for a code it does not know.
var ErrSignInRefused = errors.New("fake: sign-in refused")

// SignIn signs in the person People holds under a code, and refuses every other code. It
// records the codes it got and is safe for concurrent use; set People before the first
// call.
type SignIn struct {
	People map[string]platform.Person

	mu    sync.Mutex
	codes []string
}

var _ platform.SignIn = (*SignIn)(nil)

// SignInURL is a page of no real platform with the state.
func (s *SignIn) SignInURL(state string) string {
	return "https://platform.invalid/signin?" + url.Values{"state": {state}}.Encode()
}

// Complete returns the person of code, else ErrSignInRefused.
func (s *SignIn) Complete(_ context.Context, code string) (platform.Person, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.codes = append(s.codes, code)
	p, ok := s.People[code]
	if !ok {
		return platform.Person{}, ErrSignInRefused
	}
	return p, nil
}

// Codes returns the codes Complete got.
func (s *SignIn) Codes() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.codes)
}

// FrontendHeader is the header Frontend reads the user from.
const FrontendHeader = "X-Fake-User"

// Frontend names the user of a request by exactly one FrontendHeader with a valid subject.
type Frontend struct{}

var _ platform.Frontend = Frontend{}

// RequestUser returns the subject of the request's only FrontendHeader.
func (Frontend) RequestUser(r *http.Request) (string, bool) {
	values := r.Header.Values(FrontendHeader)
	if len(values) != 1 || !platform.ValidSubject(values[0]) {
		return "", false
	}
	return values[0], true
}
