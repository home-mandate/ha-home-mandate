// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"net/http"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// noPage is a sign-in without a page to send the browser to.
type noPage struct{ platform.SignIn }

func (noPage) SignInURL(string) string { return "" }

// Without a sign-in page of the platform nobody signs in, and the browser is not sent
// anywhere.
func TestWithoutASignInPageNobodySignsIn(t *testing.T) {
	h := newHarness(t)
	h.server.cfg.SignIn = noPage{h.server.cfg.SignIn}
	_, challenge := pkce()
	for _, path := range []string{authorizeQuery(challenge, nil), PairPath} {
		if res := h.browser().get(path); res.status != http.StatusBadGateway || res.location != "" {
			t.Errorf("%s = %d to %q", path, res.status, res.location)
		}
	}
}
