// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

func TestUnavailableOr(t *testing.T) {
	for _, err := range []error{people.ErrUnavailable, errors.Join(errHAUnavailable, errPlatform), context.DeadlineExceeded} {
		var e *apiError
		if !errors.As(unavailableOr(err), &e) || e.code != codeUnavailable {
			t.Errorf("unavailableOr(%v) = %v", err, unavailableOr(err))
		}
	}
	if err := unavailableOr(errPlatform); err != errPlatform {
		t.Errorf("other error = %v", err)
	}
}

// lyingFrontend names whatever it is told, valid or not.
type lyingFrontend string

func (f lyingFrontend) RequestUser(*http.Request) (string, bool) { return string(f), true }

// A user the platform's frontend names is taken only in the contract's form, and without a
// frontend nobody is named.
func TestTheFrontendsUserIsChecked(t *testing.T) {
	h := newHarness(t)
	for _, f := range []platform.Frontend{lyingFrontend("an na"), lyingFrontend(""), lyingFrontend(strings.Repeat("a", 65)), nil} {
		h.srv.cfg.Frontend = f
		if r := h.do(http.MethodGet, "/api/session", nil); r.errCode() != codeUnauthenticated {
			t.Errorf("frontend %v: %d %s", f, r.code, r.body)
		}
	}
	h.srv.cfg.Frontend = lyingFrontend(adminID)
	if r := h.do(http.MethodGet, "/api/session", nil, header(fake.FrontendHeader, "")); r.code != http.StatusOK {
		t.Errorf("valid user of the frontend: %d %s", r.code, r.body)
	}
}
