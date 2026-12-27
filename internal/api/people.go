// SPDX-License-Identifier: AGPL-3.0-or-later

package api

// The people of Home Assistant who can be approvers. This is the part of the approvers'
// candidates that still reads Home Assistant's users and persons directly, until the core
// has a model of people (#238 step 6); the devices come from the adapter
// (Config.Channels).

import (
	"context"
	"errors"
	"slices"
	"strings"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

// errHAUnavailable means Home Assistant did not answer what the API asked.
var errHAUnavailable = errors.New("api: home assistant unavailable")

// unavailableOr maps a failure to ask Home Assistant to unavailable.
func unavailableOr(err error) error {
	if errors.Is(err, errUsersUnavailable) || errors.Is(err, errHAUnavailable) || errors.Is(err, hass.ErrDisconnected) ||
		errors.Is(err, context.DeadlineExceeded) {
		return fail(codeUnavailable)
	}
	return err
}

// people are the persons (person.*) with an active Home Assistant user, not Home-Mandate's
// own and no system user, sorted by user ID: the candidates for approvers.
//
// It reads the states itself, and the adapter's channel directory reads them again for the
// owners of the devices (hass.Phones.Channels): two reads per list of candidates. Sharing
// one snapshot would need Home Assistant's states in the core or a cache that may be
// stale; people discovery moves into the adapter with the person model (#238 step 6),
// and with it the second read.
func (s *Server) people(ctx context.Context) ([]wirePerson, error) {
	users, err := s.users.all(ctx)
	if err != nil {
		return nil, err
	}
	states, err := s.cfg.HA.GetStates(ctx)
	if err != nil {
		return nil, errors.Join(errHAUnavailable, err)
	}
	self := s.cfg.Status().ServiceUser
	people := []wirePerson{}
	for _, st := range states {
		if !strings.HasPrefix(st.EntityID, "person.") {
			continue
		}
		user, _ := st.Attributes["user_id"].(string)
		u, ok := users[user]
		if !ok || user == self || u.SystemGenerated || !u.IsActive {
			continue
		}
		name, _ := st.Attributes["friendly_name"].(string)
		if name == "" {
			name = u.Name
		}
		people = append(people, wirePerson{UserID: user, Name: name, IsAdmin: u.IsAdmin()})
	}
	slices.SortFunc(people, func(a, b wirePerson) int { return strings.Compare(a.UserID, b.UserID) })
	return people, nil
}
