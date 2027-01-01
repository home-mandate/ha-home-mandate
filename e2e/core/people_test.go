// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"bytes"
	"context"
	"crypto/tls"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/cookiejar"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

var senders atomic.Int32

// newClient is a client at an address of its own, as the gateway sees it: agents and browsers
// in different places. It waits out a limit of the gateway as a well-behaved client does.
func newClient() *http.Client {
	dialer := &net.Dialer{LocalAddr: &net.TCPAddr{IP: loopback(int(senders.Add(1)))}}
	return &http.Client{Timeout: 2 * time.Minute, Transport: polite{&http.Transport{
		// The gate listens on 127.0.0.1 only; localhost may mean ::1 as well.
		DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
			return dialer.DialContext(ctx, "tcp4", "127.0.0.1:"+env.gate.port())
		},
		TLSClientConfig: &tls.Config{RootCAs: env.roots, MinVersion: tls.VersionTLS13}}}}
}

// polite sends a request again after a 429, once the time in Retry-After is over. A refused
// request was not processed.
type polite struct{ next http.RoundTripper }

func (p polite) RoundTrip(r *http.Request) (*http.Response, error) {
	const maxWait = 70 * time.Second // the gateway counts in windows of a minute
	resp, err := p.next.RoundTrip(r)
	if err != nil || resp.StatusCode != http.StatusTooManyRequests || (r.Body != nil && r.GetBody == nil) {
		return resp, err
	}
	seconds, err := strconv.Atoi(resp.Header.Get("Retry-After"))
	wait := time.Duration(seconds) * time.Second
	if err != nil || wait <= 0 || wait > maxWait {
		return resp, nil
	}
	resp.Body.Close()
	select {
	case <-r.Context().Done():
		return nil, r.Context().Err()
	case <-time.After(wait):
	}
	again := r.Clone(r.Context())
	if r.GetBody != nil {
		if again.Body, err = r.GetBody(); err != nil {
			return nil, err
		}
	}
	return p.next.RoundTrip(again)
}

// browser is a person's browser: it keeps cookies and follows no redirect by itself, so that
// every step can be checked.
type browser struct {
	t    *testing.T
	c    *http.Client
	csrf string // of the UI, once signed in there
}

type page struct {
	status   int
	body     string
	location string
}

func newBrowser(t *testing.T) *browser {
	t.Helper()
	c := newClient()
	c.Jar, _ = cookiejar.New(nil)
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &browser{t: t, c: c}
}

func (b *browser) do(c *http.Client, req *http.Request) page {
	b.t.Helper()
	resp, err := c.Do(req)
	if err != nil {
		b.t.Fatal(err)
	}
	defer resp.Body.Close()
	for _, cookie := range resp.Cookies() { // the sessions of the UI, the pages and the house
		env.secrets.add(cookie.Value)
	}
	body, err := io.ReadAll(resp.Body)
	if err != nil {
		b.t.Fatal(err)
	}
	return page{status: resp.StatusCode, body: string(body), location: resp.Header.Get("Location")}
}

func (b *browser) get(path string) page {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodGet, env.public+path, nil)
	if err != nil {
		b.t.Fatal(err)
	}
	return b.do(b.c, req)
}

// post submits a form of the gateway's pages.
func (b *browser) post(path string, form url.Values) page {
	b.t.Helper()
	req, err := http.NewRequest(http.MethodPost, env.public+path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.Header.Set("Origin", env.public)
	return b.do(b.c, req)
}

var csrfPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

// token is the CSRF token of a form on one of the gateway's pages.
func (b *browser) token(p page) string {
	b.t.Helper()
	m := csrfPattern.FindStringSubmatch(p.body)
	if m == nil {
		b.t.Fatalf("no CSRF token in page %d:\n%s", p.status, p.body)
	}
	env.secrets.add(m[1])
	return m[1]
}

// signIn follows a redirect of the gateway to the sign-in page of the house, signs in there as
// user and returns the gateway's answer to the callback.
func (b *browser) signIn(to page, user string) page {
	b.t.Helper()
	at, err := url.Parse(to.location)
	if (to.status != http.StatusFound && to.status != http.StatusSeeOther) || err != nil || at.Path != "/signin" {
		b.t.Fatalf("expected the redirect to the house's sign-in, got %d %q", to.status, to.location)
	}
	form := at.Query()
	form.Set("username", user)
	form.Set("password", env.password)
	req, err := http.NewRequest(http.MethodPost, at.Scheme+"://"+at.Host+at.Path, strings.NewReader(form.Encode()))
	if err != nil {
		b.t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	back := b.do(&http.Client{Timeout: shortly, CheckRedirect: b.c.CheckRedirect}, req)
	path, ours := strings.CutPrefix(back.location, env.public)
	callback, err := url.Parse(path)
	if back.status != http.StatusSeeOther || !ours || err != nil || callback.Query().Get("code") == "" {
		b.t.Fatalf("sign-in of %s at the house = %d %q", user, back.status, back.location)
	}
	env.secrets.add(callback.Query().Get("code"), callback.Query().Get("state"))
	return b.get(path)
}

// uiSignIn is a browser signed in to the UI as user, through direct mode.
func uiSignIn(t *testing.T, user string) *browser {
	t.Helper()
	b := newBrowser(t)
	if back := b.signIn(b.get("/ui/signin"), user); back.status != http.StatusSeeOther || back.location != "/ui/" {
		t.Fatalf("sign-in of %s to the UI = %d %q", user, back.status, back.location)
	}
	var s struct {
		CSRF string `json:"csrf_token"`
	}
	b.ok(http.MethodGet, "session", nil, &s)
	b.csrf = s.CSRF
	env.secrets.add(s.CSRF)
	return b
}

// api sends a request of the UI's page to its API.
func (b *browser) api(method, path string, body any) page {
	b.t.Helper()
	var data []byte
	if body != nil {
		var err error
		if data, err = json.Marshal(body); err != nil {
			b.t.Fatal(err)
		}
	}
	req, err := http.NewRequest(method, env.public+"/ui/api/"+path, bytes.NewReader(data))
	if err != nil {
		b.t.Fatal(err)
	}
	if method != http.MethodGet {
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-HM-CSRF", b.csrf)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	return b.do(b.c, req)
}

// ok is api for a request that must succeed; its answer goes to out.
func (b *browser) ok(method, path string, body, out any) {
	b.t.Helper()
	p := b.api(method, path, body)
	if p.status != http.StatusOK && p.status != http.StatusNoContent {
		b.t.Fatalf("%s %s = %d %s", method, path, p.status, p.body)
	}
	if out != nil {
		if err := json.Unmarshal([]byte(p.body), out); err != nil {
			b.t.Fatalf("%s %s: %v", method, path, err)
		}
	}
}

type approvers struct {
	Version   string `json:"version"`
	Approvers []struct {
		UserID string `json:"user_id"`
		Reach  struct{ Normal, Critical string }
	} `json:"approvers"`
	Candidates struct {
		People []struct {
			UserID  string `json:"user_id"`
			Name    string `json:"name"`
			IsAdmin bool   `json:"is_admin"`
		} `json:"people"`
		Devices []struct {
			Service string `json:"service"`
			Owner   string `json:"owner_user_id"`
			Binding string `json:"binding"`
		} `json:"devices"`
	} `json:"candidates"`
}

// people are the household's in a new house, by user name.
var people = map[string]string{house.Approver: "Admin Approver", house.Other: "Admin Other", house.Plain: "User Plain"}

// household makes admin-approver the approver, with their phone, in the settings of the UI as
// a person does it first, and learns the IDs the gateway gives people. Once per run.
func household(t *testing.T) {
	t.Helper()
	if env.ids != nil {
		return
	}
	ui := uiSignIn(t, house.Approver)
	var a approvers
	ui.ok(http.MethodGet, "approvers", nil, &a)
	ids := map[string]string{}
	for user, name := range people {
		for _, p := range a.Candidates.People {
			if p.Name == name {
				ids[user] = p.UserID
			}
		}
		if ids[user] == "" || ids[user] == user {
			t.Fatalf("no person with an ID of the gateway for %s: %+v", user, a.Candidates.People)
		}
	}
	binding := ""
	for _, d := range a.Candidates.Devices {
		if d.Service == house.PhoneOf(house.Approver) && d.Owner == ids[house.Approver] {
			binding = d.Binding
		}
	}
	if binding == "" {
		t.Fatalf("the approver's phone is not offered: %+v", a.Candidates.Devices)
	}
	ui.ok(http.MethodPut, "approvers/"+ids[house.Approver], map[string]any{"devices": []any{map[string]any{
		"service": house.PhoneOf(house.Approver), "critical": true, "binding": binding}}, "base_version": a.Version}, &a)
	if len(a.Approvers) != 1 || a.Approvers[0].UserID != ids[house.Approver] || a.Approvers[0].Reach.Critical == "" {
		t.Fatalf("approvers = %+v", a.Approvers)
	}
	env.ids = ids
}
