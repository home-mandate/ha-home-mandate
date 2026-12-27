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

// ensurePerson makes subject of the sign-in source a person on its first sighting (how).
func (s *Server) ensurePerson(ctx context.Context, subject string) error {
	return s.ensureSighting(ctx, subject, people.SightingSignIn)
}

func (s *Server) ensureSighting(ctx context.Context, subject string, how people.Sighting) error {
	if s.cfg.Persons == nil {
		return errNoPersons
	}
	_, err := s.cfg.Persons.EnsureSignIn(ctx, subject, how)
	return err
}

// household are the people of the household (people.Directory.Household), sorted by user ID:
// the candidates for approvers, and as the adapter reported them, in its order, for its
// channel directory.
func (s *Server) household(ctx context.Context) ([]wirePerson, []platform.HouseholdPerson, error) {
	members, err := s.people.Household(ctx)
	if err != nil {
		return nil, nil, err
	}
	out := make([]wirePerson, 0, len(members))
	for _, m := range members {
		// A candidate for approvers is a sighting: the person exists before they are added.
		if err := s.ensureSighting(ctx, m.Subject, people.SightingHousehold); err != nil {
			return nil, nil, fmt.Errorf("api: store the person of the household: %w", err)
		}
		out = append(out, wirePerson{UserID: m.Subject, Name: m.Name, IsAdmin: m.Admin})
	}
	slices.SortFunc(out, func(a, b wirePerson) int { return strings.Compare(a.UserID, b.UserID) })
	return out, people.Reported(members), nil
}
