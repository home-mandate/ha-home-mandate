// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"errors"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/hass"
)

func TestUnavailableOr(t *testing.T) {
	for _, err := range []error{errUsersUnavailable, hass.ErrDisconnected} {
		var e *apiError
		if !errors.As(unavailableOr(err), &e) || e.code != codeUnavailable {
			t.Errorf("unavailableOr(%v) = %v", err, unavailableOr(err))
		}
	}
	if err := unavailableOr(errHA); err != errHA {
		t.Errorf("other error = %v", err)
	}
}
