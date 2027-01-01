// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"
)

// admins is a check of the administrator rights a test chooses.
type admins func(ctx context.Context) (bool, error)

func (a admins) IsAdminNow(ctx context.Context, _ string) (bool, error) { return a(ctx) }

// An administrator whose browser went away while the platform was asked about their rights
// keeps their session: nothing was found out about them. They are still refused, and a
// check that fails while they wait ends the session as before.
func TestARequestThatEndedKeepsTheSession(t *testing.T) {
	for _, tc := range []struct {
		name  string
		gone  bool
		after int
	}{{"the request ended", true, http.StatusOK}, {"the platform failed", false, http.StatusBadRequest}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.browser()
			_, challenge := pkce()
			page := b.consentAs(challenge, "admin-code")
			checked := h.server.cfg.Admins
			ctx, leave := context.WithCancel(t.Context())
			defer leave()
			h.server.cfg.Admins = admins(func(ctx context.Context) (bool, error) {
				if tc.gone {
					leave()
					<-ctx.Done()
				}
				return false, errors.New("no answer")
			})
			form := url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"approve"}, "name": {"Claude"}, "template": {voiceChoice}}
			req := httptest.NewRequestWithContext(ctx, http.MethodPost, h.srv.URL+ConsentPath, strings.NewReader(form.Encode()))
			req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
			req.Header.Set("Origin", testPublicURL)
			at, _ := url.Parse(h.srv.URL + ConsentPath)
			for _, c := range b.c.Jar.Cookies(at) {
				req.AddCookie(c)
			}
			rec := httptest.NewRecorder()
			h.server.Handler().ServeHTTP(rec, req)
			if rec.Code != http.StatusBadGateway || countAgents(t, h) != 0 {
				t.Errorf("consent = %d, %d agents", rec.Code, countAgents(t, h))
			}
			h.server.cfg.Admins = checked
			if res := b.get(ConsentPath); res.status != tc.after {
				t.Errorf("the consent page afterwards = %d, want %d", res.status, tc.after)
			}
		})
	}
}
