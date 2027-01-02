// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"crypto/x509"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"sync"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// fakeHAAuth is Home Assistant's /auth/token and /auth/revoke.
type fakeHAAuth struct {
	srv *httptest.Server

	mu       sync.Mutex
	status   int
	body     string
	forms    []url.Values
	revoked  []string
	exchange int
	codes    map[string]bool // if set, the codes /auth/token takes, each once
}

func newFakeHAAuth(t testing.TB) *fakeHAAuth {
	t.Helper()
	f := &fakeHAAuth{status: http.StatusOK,
		body: `{"access_token":"ha-access","refresh_token":"ha-refresh","token_type":"Bearer","expires_in":1800}`}
	f.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_ = r.ParseForm()
		f.mu.Lock()
		defer f.mu.Unlock()
		switch r.URL.Path {
		case "/auth/token":
			f.exchange++
			f.forms = append(f.forms, r.PostForm)
			if code := r.PostForm.Get("code"); f.codes != nil && !f.codes[code] {
				w.WriteHeader(http.StatusBadRequest)
				return
			} else if f.codes != nil {
				f.codes[code] = false
			}
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(f.status)
			_, _ = w.Write([]byte(f.body))
		case "/auth/revoke":
			f.revoked = append(f.revoked, r.PostForm.Get("token"))
		default:
			http.NotFound(w, r)
		}
	}))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeHAAuth) roots() *x509.CertPool {
	p := x509.NewCertPool()
	p.AddCert(f.srv.Certificate())
	return p
}

func (f *fakeHAAuth) set(status int, body string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.status, f.body = status, body
}

func (f *fakeHAAuth) revokedTokens() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.revoked...)
}

func (f *fakeHAAuth) exchanges() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.exchange
}

// testCallback is the core's callback the tests sign in with.
const testCallback = "/oauth/ha/callback"

type userLookup = func(context.Context, string, *x509.CertPool, platform.Secret) (User, error)

func newSignIn(t *testing.T, f *fakeHAAuth, user userLookup) *SignIn {
	t.Helper()
	s, err := NewSignIn(SignInConfig{
		PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org", HTTPURL: f.srv.URL,
		WebSocketURL: "wss://ha.example.org/api/websocket", Roots: f.roots(), Callback: testCallback,
	})
	if err != nil {
		t.Fatal(err)
	}
	s.currentUser = user
	return s
}

func TestSignInURL(t *testing.T) {
	f := newFakeHAAuth(t)
	s := newSignIn(t, f, nil)
	u, err := url.Parse(s.SignInURL("st-123"))
	if err != nil {
		t.Fatal(err)
	}
	q := u.Query()
	if u.Scheme+"://"+u.Host+u.Path != "https://ha.example.org/auth/authorize" || q.Get("client_id") != "https://hm.example.org/" ||
		q.Get("redirect_uri") != "https://hm.example.org"+testCallback || q.Get("state") != "st-123" || q.Get("response_type") != "code" {
		t.Errorf("authorize URL = %s", u)
	}
}

func TestSignIn(t *testing.T) {
	f := newFakeHAAuth(t)
	var gotToken platform.Secret
	s := newSignIn(t, f, func(_ context.Context, ws string, _ *x509.CertPool, token platform.Secret) (User, error) {
		gotToken = token
		if ws != "wss://ha.example.org/api/websocket" {
			t.Errorf("websocket URL %s", ws)
		}
		return User{ID: "u-1", Name: "Markus", IsAdmin: true}, nil
	})
	u, err := s.Complete(context.Background(), "ha-code")
	if err != nil {
		t.Fatal(err)
	}
	// Who signed in, active since they could; administrator rights are not taken from
	// auth/current_user's is_admin (the core asks Identity.Persons).
	if u != (platform.Person{Subject: "u-1", Name: "Markus", Active: true}) || gotToken != "ha-access" {
		t.Errorf("person %+v, token %q", u, string(gotToken))
	}
	form := f.forms[0]
	if form.Get("grant_type") != "authorization_code" || form.Get("code") != "ha-code" || form.Get("client_id") != "https://hm.example.org/" {
		t.Errorf("token request = %v", form)
	}
	// Home-Mandate keeps no Home Assistant token of the human.
	if got := f.revokedTokens(); len(got) != 1 || got[0] != "ha-refresh" {
		t.Errorf("revoked = %v", got)
	}
}

func TestSignInRejects(t *testing.T) {
	lookupFails := func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
		return User{}, ErrAuthInvalid
	}
	lookupOK := func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
		return User{ID: "u-1"}, nil
	}
	tests := map[string]struct {
		status        int
		body, code    string
		lookup        userLookup
		wantRevoke    bool
		wantExchanges int
	}{
		"code rejected":     {http.StatusBadRequest, `{"error":"invalid_request"}`, "c", lookupOK, false, 1},
		"malformed answer":  {http.StatusOK, `{`, "c", lookupOK, false, 1},
		"no access token":   {http.StatusOK, `{"refresh_token":"ha-refresh"}`, "c", lookupOK, true, 1},
		"user lookup fails": {http.StatusOK, "", "c", lookupFails, true, 1},
		"oversized answer":  {http.StatusOK, `{"access_token":"` + strings.Repeat("a", 70<<10) + `"}`, "c", lookupOK, false, 1},
		"empty code":        {http.StatusOK, "", "", lookupOK, false, 0},
		"code with spaces":  {http.StatusOK, "", "a b", lookupOK, false, 0},
		"oversized code":    {http.StatusOK, "", strings.Repeat("a", 600), lookupOK, false, 0},
	}
	for name, tc := range tests {
		t.Run(name, func(t *testing.T) {
			f := newFakeHAAuth(t)
			if tc.body != "" {
				f.set(tc.status, tc.body)
			}
			s := newSignIn(t, f, tc.lookup)
			if _, err := s.Complete(context.Background(), tc.code); !errors.Is(err, ErrSignInFailed) {
				t.Errorf("SignIn = %v, want ErrSignInFailed", err)
			}
			if got := len(f.revokedTokens()) > 0; got != tc.wantRevoke {
				t.Errorf("revoked = %v, want %v", f.revokedTokens(), tc.wantRevoke)
			}
			if n := f.exchanges(); n != tc.wantExchanges {
				t.Errorf("exchanges = %d", n)
			}
		})
	}
}

func TestSignInErrorsDoNotLeakSecrets(t *testing.T) {
	f := newFakeHAAuth(t)
	s := newSignIn(t, f, func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
		return User{}, errors.New("boom")
	})
	_, err := s.Complete(context.Background(), "ha-code")
	if err == nil || strings.Contains(err.Error(), "ha-access") || strings.Contains(err.Error(), "ha-refresh") || strings.Contains(err.Error(), "ha-code") {
		t.Errorf("error = %v", err)
	}
}

func TestNewSignInValidates(t *testing.T) {
	base := SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org",
		HTTPURL: "https://ha.example.org", WebSocketURL: "wss://ha.example.org/api/websocket", Callback: testCallback}
	for name, edit := range map[string]func(*SignInConfig){
		"no public url":          func(c *SignInConfig) { c.PublicURL = "" },
		"no browser url":         func(c *SignInConfig) { c.BrowserURL = "" },
		"plaintext ha http":      func(c *SignInConfig) { c.HTTPURL = "http://ha.example.org" },
		"no websocket":           func(c *SignInConfig) { c.WebSocketURL = "" },
		"no callback":            func(c *SignInConfig) { c.Callback = "" },
		"relative callback":      func(c *SignInConfig) { c.Callback = "ui/signin/callback" },
		"callback with query":    func(c *SignInConfig) { c.Callback = "/ui/signin/callback?x=1" },
		"callback with fragment": func(c *SignInConfig) { c.Callback = "/ui/signin/callback#x" },
	} {
		cfg := base
		edit(&cfg)
		if _, err := NewSignIn(cfg); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
	if _, err := NewSignIn(base); err != nil {
		t.Errorf("valid config: %v", err)
	}
	own := base
	own.Callback = "/ui/signin/callback"
	s, err := NewSignIn(own)
	if err != nil {
		t.Fatal(err)
	}
	u, _ := url.Parse(s.SignInURL("st"))
	if got := u.Query().Get("redirect_uri"); got != "https://hm.example.org/ui/signin/callback" || u.Query().Get("client_id") != "https://hm.example.org/" {
		t.Errorf("redirect_uri = %s, client_id = %s", got, u.Query().Get("client_id"))
	}
}

// The limits on Home Assistant's sign-in are inclusive: a code of exactly maxHACodeLen
// printable characters, the tilde included, is exchanged, and an answer of exactly
// maxHAAnswerBytes is read.
func TestSignInAtTheLimits(t *testing.T) {
	lookupOK := func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
		return User{ID: "u-1"}, nil
	}
	f := newFakeHAAuth(t)
	head := `{"access_token":"ha-access","refresh_token":"ha-refresh","pad":"`
	f.set(http.StatusOK, head+strings.Repeat("x", maxHAAnswerBytes-len(head)-2)+`"}`)
	s := newSignIn(t, f, lookupOK)
	code := "~" + strings.Repeat("c", maxHACodeLen-1)
	if _, err := s.Complete(context.Background(), code); err != nil {
		t.Errorf("code of %d characters, answer of %d bytes: %v", len(code), maxHAAnswerBytes, err)
	}
	if n := f.exchanges(); n != 1 {
		t.Errorf("exchanges = %d", n)
	}
}

// Revoking Home Assistant's tokens is best effort: a revocation that fails on the way
// does not undo a successful sign-in.
func TestSignInSurvivesAFailedRevocation(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/auth/revoke" {
			conn, _, err := http.NewResponseController(w).Hijack()
			if err == nil {
				_ = conn.Close() // the connection breaks before an answer
			}
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"access_token":"ha-access","refresh_token":"ha-refresh"}`))
	}))
	t.Cleanup(srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(srv.Certificate())
	s, err := NewSignIn(SignInConfig{PublicURL: "https://hm.example.org", BrowserURL: "https://ha.example.org",
		HTTPURL: srv.URL, WebSocketURL: "wss://ha.example.org/api/websocket", Roots: roots, Callback: testCallback})
	if err != nil {
		t.Fatal(err)
	}
	s.currentUser = func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
		return User{ID: "u-1"}, nil
	}
	if u, err := s.Complete(context.Background(), "ha-code"); err != nil || u.Subject != "u-1" {
		t.Errorf("SignIn = %+v, %v", u, err)
	}
}

func TestSignInWithUnreachableHomeAssistant(t *testing.T) {
	f := newFakeHAAuth(t)
	s := newSignIn(t, f, nil)
	f.srv.Close()
	if _, err := s.Complete(context.Background(), "code"); !errors.Is(err, ErrSignInFailed) {
		t.Errorf("Complete = %v", err)
	}
}

// Home Assistant naming a user whose ID is not of the contract's form signs nobody in.
// A user whose name the contract does not take (too long, not UTF-8) still signs in,
// without the name: only the subject decides who signs in.
func TestSignInKeepsAUserWithAnInvalidName(t *testing.T) {
	for _, name := range []string{"\xff", strings.Repeat("n", platform.MaxNameBytes+1)} {
		f := newFakeHAAuth(t)
		s := newSignIn(t, f, func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) {
			return User{ID: "u-1", Name: name, IsAdmin: true}, nil
		})
		p, err := s.Complete(context.Background(), "ha-code")
		if want := (platform.Person{Subject: "u-1", Active: true}); err != nil || p != want {
			t.Errorf("%q: Complete = %+v, %v, want %+v", name, p, err, want)
		}
	}
}

func TestSignInRefusesAnInvalidPerson(t *testing.T) {
	for _, u := range []User{{ID: "an na"}, {ID: strings.Repeat("u", platform.MaxSubjectLength+1)}, {ID: "", Name: "Anna"}} {
		f := newFakeHAAuth(t)
		s := newSignIn(t, f, func(context.Context, string, *x509.CertPool, platform.Secret) (User, error) { return u, nil })
		if p, err := s.Complete(context.Background(), "ha-code"); !errors.Is(err, ErrSignInFailed) || p != (platform.Person{}) {
			t.Errorf("%+v: Complete = %+v, %v", u, p, err)
		}
		if got := f.revokedTokens(); len(got) != 1 {
			t.Errorf("%+v: revoked = %v", u, got)
		}
	}
}
