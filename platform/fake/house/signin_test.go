// SPDX-License-Identifier: AGPL-3.0-or-later

package house_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

const (
	gatewayOrigin = "https://gateway.example.org"
	back          = "/back"
)

// signInHouse is a house with a sign-in page that is served.
func signInHouse(t *testing.T) (*house.House, platform.SignIn, string) {
	t.Helper()
	password := t.Name()
	mux := http.NewServeMux()
	srv := httptest.NewServer(mux)
	t.Cleanup(srv.Close)
	h, _, parts := running(t, house.Options{SignInPage: srv.URL, Gateway: gatewayOrigin, Password: password})
	mux.Handle("/", h.SignInPage())
	in, err := parts.SignIn(back)
	if err != nil {
		t.Fatal(err)
	}
	return h, in, password
}

// fill sends the form of the page with the user name and the password, and returns the
// answer without following it.
func fill(t *testing.T, page, user, password string) *http.Response {
	t.Helper()
	u, err := url.Parse(page)
	if err != nil {
		t.Fatal(err)
	}
	form := u.Query()
	form.Set("username", user)
	form.Set("password", password)
	c := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}
	res, err := c.PostForm(u.Scheme+"://"+u.Host+u.Path, form)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	return res
}

func codeOf(t *testing.T, res *http.Response) string {
	t.Helper()
	to, err := res.Location()
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(to.String(), gatewayOrigin+back+"?") || to.Query().Get("state") != "s1" {
		t.Errorf("sent to %s", to)
	}
	return to.Query().Get("code")
}

func TestSignIn(t *testing.T) {
	h, in, password := signInHouse(t)
	page := in.SignInURL("s1")
	res, err := http.Get(page)
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusOK {
		t.Fatalf("page = %d", res.StatusCode)
	}
	code := codeOf(t, fill(t, page, house.Other, password))
	p, err := in.Complete(t.Context(), code)
	if err != nil || p.Subject != house.Other {
		t.Fatalf("signed in %+v, %v", p, err)
	}
	if _, err := in.Complete(t.Context(), code); !errors.Is(err, house.ErrSignInRefused) {
		t.Errorf("the code a second time: %v", err)
	}
	// A code is good for the callback it was made for, and for no other.
	other, err := h.Parts().SignIn("/elsewhere")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Complete(t.Context(), codeOf(t, fill(t, page, house.Other, password))); !errors.Is(err, house.ErrSignInRefused) {
		t.Errorf("the code of another callback: %v", err)
	}
	code = codeOf(t, fill(t, page, house.Other, password))
	if err := h.Disconnect(); err != nil {
		t.Fatal(err)
	}
	if _, err := in.Complete(t.Context(), code); !errors.Is(err, house.ErrAway) {
		t.Errorf("sign-in while away: %v", err)
	}
}

func TestSignInsThatAreRefused(t *testing.T) {
	_, in, password := signInHouse(t)
	page := in.SignInURL("s1")
	for name, tc := range map[string]struct {
		page, user, password string
		want                 int
	}{
		"wrong password":       {page, house.Other, "x", http.StatusUnauthorized},
		"unknown user":         {page, "nobody", password, http.StatusUnauthorized},
		"the gateway's own":    {page, house.Service, password, http.StatusUnauthorized},
		"another callback":     {strings.Replace(page, "%2Fback", "%2Felse", 1), house.Other, password, http.StatusBadRequest},
		"without a state":      {in.SignInURL(""), house.Other, password, http.StatusBadRequest},
		"a callback elsewhere": {strings.Replace(page, "%2Fback", "%2F%2Fevil.example", 1), house.Other, password, http.StatusBadRequest},
	} {
		if res := fill(t, tc.page, tc.user, tc.password); res.StatusCode != tc.want {
			t.Errorf("%s = %d, want %d", name, res.StatusCode, tc.want)
		}
	}
	res, err := http.Get(strings.Replace(page, "%2Fback", "%2Felse", 1))
	if err != nil {
		t.Fatal(err)
	}
	_ = res.Body.Close()
	if res.StatusCode != http.StatusBadRequest {
		t.Errorf("page for another callback = %d", res.StatusCode)
	}
}

func TestTheSignInPageNeedsItsSurroundings(t *testing.T) {
	for _, o := range []house.Options{
		{Password: "x"},
		{SignInPage: "http://localhost:1", Gateway: gatewayOrigin},
		{SignInPage: "http://localhost:1/path", Gateway: gatewayOrigin, Password: "x"},
		{SignInPage: "http://localhost:1", Gateway: "gateway", Password: "x"},
	} {
		if _, err := house.New(o); !errors.Is(err, house.ErrSignInOptions) {
			t.Errorf("%+v: %v", o, err)
		}
	}
	h, err := house.New(house.Options{SignInPage: "http://localhost:1", Gateway: gatewayOrigin, Password: "x"})
	if err != nil {
		t.Fatal(err)
	}
	for _, callback := range []string{"", "back", "//evil.example", "/a?b", "/a#b", `/a\b`} {
		if _, err := h.Parts().SignIn(callback); err == nil {
			t.Errorf("callback %q admitted", callback)
		}
	}
	none, err := house.New(house.Options{})
	if err != nil {
		t.Fatal(err)
	}
	if none.Parts().SignIn != nil {
		t.Error("a sign-in without a page")
	}
	rec := httptest.NewRecorder()
	none.SignInPage().ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/signin", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("page = %d", rec.Code)
	}
}
