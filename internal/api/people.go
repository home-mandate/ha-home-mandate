// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// The people of the household who can be approvers: internal/people over the adapter's
// platform.Identity. Their devices come from the adapter's channel directory
// (Config.Channels), which takes the same household, so that one list of candidates reads
// the platform's people once.

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// errHAUnavailable means the adapter did not answer what the API asked.
var errHAUnavailable = errors.New("api: home assistant unavailable")

// unavailableOr maps a failure to ask the platform to unavailable.
func unavailableOr(err error) error {
	if errors.Is(err, people.ErrUnavailable) || errors.Is(err, errHAUnavailable) || errors.Is(err, context.DeadlineExceeded) {
		return fail(codeUnavailable)
	}
	return err
}

// errNoPersons is the failure of a server without Config.Persons.
var errNoPersons = errors.New("api: no persons")

// The API names everyone by the ID of their person (internal/people.Store), the platform by
// the subject of their account. For Home Assistant the two are the same.

// ensurePerson makes subject of the sign-in source a person on its first sighting (how)
// and returns the person's ID.
func (s *Server) ensurePerson(ctx context.Context, subject string, how people.Sighting) (string, error) {
	if s.cfg.Persons == nil {
		return "", errNoPersons
	}
	return s.cfg.Persons.EnsureSignIn(ctx, subject, how)
}

// subjectOf is what the platform calls the person id.
func (s *Server) subjectOf(ctx context.Context, id string) (string, error) {
	if s.cfg.Persons == nil {
		return "", errNoPersons
	}
	return s.cfg.Persons.SignInSubject(ctx, id)
}

// isOwnAccount tells whether the person id is Home-Mandate's own account on the platform,
// which never approves. Someone of whom that cannot be told is taken for it (fail closed).
func (s *Server) isOwnAccount(ctx context.Context, id string) bool {
	own, err := false, errNoPersons
	if s.cfg.Persons != nil {
		own, err = s.cfg.Persons.HoldsSignIn(ctx, id, s.cfg.Status().ServiceUser)
	}
	if err != nil {
		s.cfg.Logger.Error("not known whether a person is Home-Mandate's own account, taken as it", "user_id", id, "error", err)
		return true
	}
	return own
}

// householdPeople are the people of the household: candidates for approvers.
type householdPeople struct {
	people []wirePerson // sorted by user ID
	// reported are they as the adapter reported them, in its order, for its channel
	// directory, and ids their persons by the subjects it uses.
	reported []platform.HouseholdPerson
	ids      map[string]string
}

// household are the people of the household (people.Directory.Household).
func (s *Server) household(ctx context.Context) (householdPeople, error) {
	members, err := s.people.Household(ctx)
	if err != nil {
		return householdPeople{}, err
	}
	out := householdPeople{people: make([]wirePerson, 0, len(members)), reported: people.Reported(members), ids: map[string]string{}}
	for _, m := range members {
		// A candidate for approvers is a sighting: the person exists before they are added.
		id, err := s.ensurePerson(ctx, m.Subject, people.SightingHousehold)
		if err != nil {
			return householdPeople{}, fmt.Errorf("api: store the person of the household: %w", err)
		}
		out.ids[m.Subject] = id
		out.people = append(out.people, wirePerson{UserID: id, Name: m.Name, IsAdmin: m.Admin})
	}
	slices.SortFunc(out.people, func(a, b wirePerson) int { return strings.Compare(a.UserID, b.UserID) })
	return out, nil
}
