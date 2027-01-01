// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"net/http"
	"net/url"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// Signing out ends the session at the gateway, not only the cookie of the browser; the
// person's other browser stays signed in.
func TestSigningOutEndsTheSession(t *testing.T) {
	household(t)
	ui, other := uiSignIn(t, house.Approver), uiSignIn(t, house.Approver)
	at, err := url.Parse(env.public + "/ui/")
	if err != nil {
		t.Fatal(err)
	}
	session := ui.c.Jar.Cookies(at)
	if len(session) == 0 {
		t.Fatal("no cookie after the sign-in")
	}
	signOut := func(b *browser, csrf string) int {
		req, err := http.NewRequest(http.MethodPost, env.public+"/ui/signout", nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-HM-CSRF", csrf)
		return b.do(b.c, req).status
	}
	if status := signOut(ui, other.csrf+"x"); status != http.StatusForbidden {
		t.Errorf("sign-out without the token of the page = %d", status)
	}
	ui.ok(http.MethodGet, "session", nil, nil)
	if status := signOut(ui, ui.csrf); status != http.StatusNoContent {
		t.Fatalf("sign-out = %d", status)
	}
	if p := ui.api(http.MethodGet, "session", nil); p.status != http.StatusUnauthorized {
		t.Errorf("session after the sign-out = %d", p.status)
	}
	ui.c.Jar.SetCookies(at, session) // a copy of the cookie from before
	if p := ui.api(http.MethodGet, "session", nil); p.status != http.StatusUnauthorized {
		t.Errorf("session with the old cookie = %d", p.status)
	}
	other.ok(http.MethodGet, "session", nil, nil)
}
