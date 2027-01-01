// SPDX-License-Identifier: AGPL-3.0-or-later

package house

import (
	"context"
	"crypto/rand"
	"crypto/subtle"
	"errors"
	"fmt"
	"html/template"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	signInPath = "/signin"
	// codeLifetime is how long a code of the sign-in page can be used.
	codeLifetime = time.Minute
	// maxForm bounds the form of the sign-in page.
	maxForm = 8 << 10
)

// The errors of the sign-in.
var (
	ErrSignInRefused = errors.New("house: sign-in refused")
	ErrSignInOptions = errors.New("house: the sign-in page needs its address, the gateway's origin and a password")
)

// signInPage is the page where the people of the house sign in. It sends them back to the
// gateway with a code that is good once and for one callback.
type signInPage struct {
	address, gateway, password string

	mu        sync.Mutex
	callbacks []string // the paths of the gateway it sends people back to
	codes     map[string]signedIn
}

type signedIn struct {
	subject, callback string
	until             time.Time
}

// newSignInPage returns the page of o, nil if it has none.
func newSignInPage(o Options) (*signInPage, error) {
	if o == (Options{}) {
		return nil, nil
	}
	if !origin(o.SignInPage) || !origin(o.Gateway) || o.Password == "" {
		return nil, ErrSignInOptions
	}
	return &signInPage{address: o.SignInPage, gateway: o.Gateway, password: o.Password, codes: map[string]signedIn{}}, nil
}

// origin reports whether s is a scheme and a host, without a path.
func origin(s string) bool {
	u, err := url.Parse(s)
	return err == nil && (u.Scheme == "http" || u.Scheme == "https") && u.Host != "" && u.Scheme+"://"+u.Host == s
}

// part is platform.Parts.SignIn: a sign-in for each callback.
func (p *signInPage) part(h *House) func(string) (platform.SignIn, error) {
	return func(callback string) (platform.SignIn, error) {
		if !strings.HasPrefix(callback, "/") || strings.HasPrefix(callback, "//") || strings.ContainsAny(callback, "?#\\") {
			return nil, fmt.Errorf("house: %q is no path of the gateway", callback)
		}
		p.mu.Lock()
		defer p.mu.Unlock()
		p.callbacks = append(p.callbacks, callback)
		return signIn{h: h, page: p, callback: callback}, nil
	}
}

// signIn is the sign-in that comes back to callback (platform.SignIn).
type signIn struct {
	h        *House
	page     *signInPage
	callback string
}

func (s signIn) SignInURL(state string) string {
	return s.page.address + signInPath + "?" + url.Values{"callback": {s.callback}, "state": {state}}.Encode()
}

// Complete uses up code.
func (s signIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	if err := s.h.reachable(ctx); err != nil {
		return platform.Person{}, err
	}
	s.page.mu.Lock()
	in, ok := s.page.codes[code]
	delete(s.page.codes, code)
	s.page.mu.Unlock()
	if !ok || in.callback != s.callback || time.Now().After(in.until) {
		return platform.Person{}, ErrSignInRefused
	}
	p, ok := person(in.subject)
	if !ok {
		return platform.Person{}, ErrSignInRefused
	}
	return p, nil
}

// SignInPage serves the sign-in page; it answers 404 in a house without one.
func (h *House) SignInPage() http.Handler {
	if h.signIn == nil {
		return http.NotFoundHandler()
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET "+signInPath, h.signIn.form)
	mux.HandleFunc("POST "+signInPath, h.signIn.submit)
	return mux
}

var page = template.Must(template.New("signin").Parse(`<!DOCTYPE html>
<html lang="en">
<head><meta charset="utf-8"><title>The house</title></head>
<body>
<main>
<h1>Sign in to the house</h1>
{{if .Refused}}<p role="alert">Wrong user name or password</p>{{end}}
<form method="post">
<input type="hidden" name="callback" value="{{.Callback}}">
<input type="hidden" name="state" value="{{.State}}">
<p><label>User name <input name="username" autocomplete="username" required></label></p>
<p><label>Password <input name="password" type="password" autocomplete="current-password" required></label></p>
<p><button type="submit">Sign in</button></p>
</form>
</main>
</body>
</html>
`))

type pageData struct {
	Callback, State string
	Refused         bool
}

func (p *signInPage) show(w http.ResponseWriter, status int, d pageData) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = page.Execute(w, d) // the browser went away
}

// known reports whether callback is one of the gateway's: the page sends nobody elsewhere.
func (p *signInPage) known(callback string) bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return slices.Contains(p.callbacks, callback)
}

func (p *signInPage) form(w http.ResponseWriter, r *http.Request) {
	d := pageData{Callback: r.URL.Query().Get("callback"), State: r.URL.Query().Get("state")}
	if !p.known(d.Callback) || d.State == "" {
		http.Error(w, "unknown callback or no state", http.StatusBadRequest)
		return
	}
	p.show(w, http.StatusOK, d)
}

func (p *signInPage) submit(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxForm)
	d := pageData{Callback: r.PostFormValue("callback"), State: r.PostFormValue("state")}
	if !p.known(d.Callback) || d.State == "" {
		http.Error(w, "unknown callback or no state", http.StatusBadRequest)
		return
	}
	who, ok := person(r.PostFormValue("username"))
	if subtle.ConstantTimeCompare([]byte(r.PostFormValue("password")), []byte(p.password)) != 1 || !ok {
		d.Refused = true
		p.show(w, http.StatusUnauthorized, d)
		return
	}
	code := rand.Text()
	p.mu.Lock()
	p.codes[code] = signedIn{subject: who.Subject, callback: d.Callback, until: time.Now().Add(codeLifetime)}
	p.mu.Unlock()
	http.Redirect(w, r, p.gateway+d.Callback+"?"+url.Values{"code": {code}, "state": {d.State}}.Encode(), http.StatusSeeOther)
}
