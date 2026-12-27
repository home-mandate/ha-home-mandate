// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"net/http"
	"net/http/cookiejar"
	"net/http/httptest"
	"net/url"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/spec"

	"github.com/home-mandate/ha-home-mandate/internal/admission"
	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

const (
	testPublicURL = "https://hm.test"
	testResource  = testPublicURL + "/mcp"
	testClient    = "https://claude.example.org/client.json"
	testRedirect  = "http://127.0.0.1:33418/callback"
	testHousehold = "household:hm-0123456789ab"
)

var adminUser = platform.Person{Subject: "u-admin", Name: "Markus", Active: true}

// signedInPeople are the people the platform's sign-in names by code. "claimed-code" is a
// user whose sign-in claims administrator rights (as Home Assistant's current_user does
// for a deactivated owner) that the platform's list of people does not give.
var signedInPeople = map[string]platform.Person{"admin-code": adminUser, "plain-code": {Subject: "u-plain", Name: "Plain", Active: true},
	"claimed-code": {Subject: "u-claimed", Name: "Claimed", Admin: true, Active: true}, "invalid-code": {Subject: "u invalid", Name: "Bad"}}

// testPersons are the platform's people: the one administrator rule decides.
func testPersons() []platform.Person {
	return []platform.Person{{Subject: "u-admin", Name: "Markus", Admin: true, Active: true}, {Subject: "u-plain", Name: "Plain", Active: true},
		{Subject: "u-claimed", Name: "Claimed", Active: true}}
}

type fakeClients map[string]Client

func (f fakeClients) Resolve(_ context.Context, id string) (Client, error) {
	c, ok := f[id]
	if !ok {
		return Client{}, ErrInvalidClient
	}
	return c, nil
}

type testClock struct {
	mu  sync.Mutex
	now time.Time
}

func (c *testClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *testClock) Add(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

type harness struct {
	t      testing.TB
	srv    *httptest.Server
	server *Server
	clock  *testClock
	agents *agent.Store
	adm    *admission.Store
	log    *audit.Log
	// identity are the platform's people behind Config.Admins.
	identity *fake.Identity
	persons  *people.Store
}

// voiceChoice is the consent page's value for the voice assistant template: its name and
// the digest of what the page showed of it. Every harness stores the same document.
var (
	voiceChoice string
	voiceOnce   sync.Once
)

func newHarness(t testing.TB) *harness {
	t.Helper()
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := audit.New(st.DB(), testHousehold)
	agents := agent.New(st.DB(), log)
	mandates := mandate.New(st.DB(), log, testHousehold, "urn:uuid:5b0c9f4e-8f1a-4c2e-9d3b-7a6e5f4d3c2b")
	adm := admission.New(st.DB(), log, agents, mandates, testHousehold)
	data, err := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	if err != nil {
		t.Fatal(err)
	}
	if err := adm.PutTemplate(ctx, "voice-assistant", data, audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}); err != nil {
		t.Fatal(err)
	}
	clock := &testClock{now: time.Date(2026, 10, 13, 12, 0, 0, 0, time.UTC)}
	voiceOnce.Do(func() {
		_, info, err := adm.TemplateDocument(ctx, "voice-assistant")
		if err != nil {
			t.Fatal(err)
		}
		voiceChoice = "voice-assistant@" + info.Digest
	})
	identity := fake.NewIdentity(testPersons(), nil)
	persons, err := people.NewStore(st.DB(), people.StoreConfig{SignInSource: people.LegacySource, Now: clock.Now})
	if err != nil {
		t.Fatal(err)
	}
	adm.SetPersons(persons.IsPerson)
	h := &harness{t: t, clock: clock, agents: agents, adm: adm, log: log, identity: identity, persons: persons}
	h.server = New(Config{PublicURL: testPublicURL, Resource: testResource,
		SignIn: &fake.SignIn{People: signedInPeople}, Admins: people.New(people.Config{Identity: identity, Now: clock.Now}),
		Clients: fakeClients{
			testClient:    {ID: testClient, Name: "Claude <b>Code</b>", RedirectURIs: []string{testRedirect, "https://app.example.org/cb"}, Verified: true},
			"n8n-kitchen": {ID: "n8n-kitchen", Name: "n8n-kitchen"},
			dpopClient:    {ID: dpopClient, Name: "Bound client", RedirectURIs: []string{testRedirect}, Verified: true, DPoPBound: true},
		},
		Admission: adm, Tokens: agents, Audit: log, Now: clock.Now, Persons: persons})
	h.srv = httptest.NewTLSServer(h.server.Handler())
	t.Cleanup(h.srv.Close)
	return h
}

// browser is a cookie-keeping client that does not follow redirects.
type browser struct {
	h *harness
	c *http.Client
}

func (h *harness) browser() *browser {
	jar, _ := cookiejar.New(nil)
	c := h.srv.Client()
	c.Jar = jar
	c.CheckRedirect = func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }
	return &browser{h: h, c: c}
}

type response struct {
	status   int
	header   http.Header
	body     string
	location string
}

func (b *browser) do(req *http.Request) response {
	b.h.t.Helper()
	resp, err := b.c.Do(req)
	if err != nil {
		b.h.t.Fatal(err)
	}
	defer resp.Body.Close()
	body, _ := io.ReadAll(resp.Body)
	return response{status: resp.StatusCode, header: resp.Header, body: string(body), location: resp.Header.Get("Location")}
}

func (b *browser) get(path string) response {
	b.h.t.Helper()
	req, _ := http.NewRequest(http.MethodGet, b.h.srv.URL+path, nil)
	return b.do(req)
}

func (b *browser) post(path string, form url.Values, header ...string) response {
	b.h.t.Helper()
	req, _ := http.NewRequest(http.MethodPost, b.h.srv.URL+path, strings.NewReader(form.Encode()))
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	// A browser sends the origin of the page with every form post; a header given here
	// replaces it, and an empty value leaves it out.
	req.Header.Set("Origin", testPublicURL)
	for i := 0; i+1 < len(header); i += 2 {
		req.Header.Set(header[i], header[i+1])
		if header[i+1] == "" {
			req.Header.Del(header[i])
		}
	}
	return b.do(req)
}

var csrfPattern = regexp.MustCompile(`name="csrf" value="([^"]+)"`)

func csrfOf(t testing.TB, body string) string {
	t.Helper()
	m := csrfPattern.FindStringSubmatch(body)
	if m == nil {
		t.Fatalf("no CSRF token in page:\n%s", body)
	}
	return m[1]
}

// pkce returns a verifier and its S256 challenge.
func pkce() (string, string) {
	verifier := newSecret()
	sum := sha256.Sum256([]byte(verifier))
	return verifier, base64.RawURLEncoding.EncodeToString(sum[:])
}

func authorizeQuery(challenge string, edit func(url.Values)) string {
	q := url.Values{"response_type": {"code"}, "client_id": {testClient}, "redirect_uri": {testRedirect},
		"code_challenge": {challenge}, "code_challenge_method": {"S256"}, "state": {"agent-state"}, "resource": {testResource}}
	if edit != nil {
		edit(q)
	}
	return AuthorizePath + "?" + q.Encode()
}

// signIn follows the redirect to Home Assistant and comes back with haCode.
func (b *browser) signIn(toHA response, haCode string) response {
	b.h.t.Helper()
	if toHA.status != http.StatusFound || !strings.HasPrefix(toHA.location, "https://platform.invalid/signin?") {
		b.h.t.Fatalf("expected the redirect to Home Assistant, got %d %q\n%s", toHA.status, toHA.location, toHA.body)
	}
	u, _ := url.Parse(toHA.location)
	return b.get(CallbackPath + "?" + url.Values{"code": {haCode}, "state": {u.Query().Get("state")}}.Encode())
}

// consentAs signs in with haCode and returns the consent page.
func (b *browser) consentAs(challenge, haCode string) response {
	b.h.t.Helper()
	back := b.signIn(b.get(authorizeQuery(challenge, nil)), haCode)
	if back.status != http.StatusSeeOther || back.location != ConsentPath {
		b.h.t.Fatalf("callback = %d %q", back.status, back.location)
	}
	return b.get(ConsentPath)
}

// approve submits the consent form and returns the code from the redirect.
func (b *browser) approve(consentPage response) string {
	b.h.t.Helper()
	res := b.post(ConsentPath, url.Values{"csrf": {csrfOf(b.h.t, consentPage.body)}, "action": {"approve"},
		"name": {"Claude"}, "template": {voiceChoice}})
	if res.status != http.StatusSeeOther || !strings.HasPrefix(res.location, testRedirect+"?") {
		b.h.t.Fatalf("consent = %d %q\n%s", res.status, res.location, res.body)
	}
	u, _ := url.Parse(res.location)
	q := u.Query()
	if q.Get("state") != "agent-state" || q.Get("iss") != testPublicURL || q.Get("code") == "" {
		b.h.t.Fatalf("redirect = %s", res.location)
	}
	return q.Get("code")
}

func (h *harness) tokenRequest(form url.Values) (int, map[string]any, http.Header) {
	h.t.Helper()
	resp, err := h.srv.Client().PostForm(h.srv.URL+TokenPath, form)
	if err != nil {
		h.t.Fatal(err)
	}
	defer resp.Body.Close()
	var out map[string]any
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp.StatusCode, out, resp.Header
}

func exchangeForm(code, verifier string) url.Values {
	return url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {testClient},
		"redirect_uri": {testRedirect}, "code_verifier": {verifier}}
}

func (h *harness) auditLog() string {
	h.t.Helper()
	var buf bytes.Buffer
	if err := h.log.Export(context.Background(), &buf); err != nil {
		h.t.Fatal(err)
	}
	return buf.String()
}

func countAgents(t testing.TB, h *harness) int {
	t.Helper()
	list, err := h.agents.List(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	return len(list)
}

func TestMetadata(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	res := b.get(MetadataPath)
	var md map[string]any
	_ = json.Unmarshal([]byte(res.body), &md)
	if res.status != http.StatusOK || md["issuer"] != testPublicURL || md["token_endpoint"] != testPublicURL+TokenPath ||
		md["client_id_metadata_document_supported"] != true || md["registration_endpoint"] != nil ||
		!strings.Contains(res.body, `"code_challenge_methods_supported":["S256"]`) || res.header.Get("Cache-Control") != "no-store" {
		t.Errorf("metadata = %d %s", res.status, res.body)
	}
	for _, path := range []string{ResourceMetadataPath, ResourceMetadataPath + "/mcp"} {
		res := b.get(path)
		if res.status != http.StatusOK || !strings.Contains(res.body, `"resource":"`+testResource+`"`) ||
			!strings.Contains(res.body, `"authorization_servers":["`+testPublicURL+`"]`) {
			t.Errorf("%s = %d %s", path, res.status, res.body)
		}
	}
	if res := b.get(stylePath); res.status != http.StatusOK || !strings.HasPrefix(res.header.Get("Content-Type"), "text/css") {
		t.Errorf("style = %d %v", res.status, res.header)
	}
}

// The pages carry the logo of the UI: the same files, as SVG images under the static path.
func TestServesTheLogo(t *testing.T) {
	b := newHarness(t).browser()
	for _, name := range []string{"hm-logo.svg", "hm-logo-dark.svg"} {
		res := b.get(staticPath + name)
		ui, err := os.ReadFile(filepath.Join("..", "..", "web", "public", name))
		if err != nil {
			t.Fatal(err)
		}
		if res.status != http.StatusOK || res.header.Get("Content-Type") != "image/svg+xml" ||
			res.header.Get("X-Content-Type-Options") != "nosniff" || res.body != string(ui) {
			t.Errorf("%s = %d %v, same as the UI: %t", name, res.status, res.header, res.body == string(ui))
		}
	}
	if res := b.get(staticPath + "other.svg"); res.status != http.StatusNotFound {
		t.Errorf("unknown static file = %d", res.status)
	}
}

func TestAuthorizationCodeFlow(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	verifier, challenge := pkce()
	page := b.consentAs(challenge, "admin-code")
	if page.status != http.StatusOK {
		t.Fatalf("consent page = %d\n%s", page.status, page.body)
	}
	// The claimed name is shown escaped and marked as the agent's own claim; the page
	// has a strict policy that lets the form lead back to the agent only.
	if !strings.Contains(page.body, "Claude &lt;b&gt;Code&lt;/b&gt;") || strings.Contains(page.body, "<b>Code") ||
		!strings.Contains(page.body, "claude.example.org") || !strings.Contains(page.body, "Markus") {
		t.Errorf("consent page:\n%s", page.body)
	}
	csp := page.header.Get("Content-Security-Policy")
	if !strings.Contains(csp, "default-src 'none'") || !strings.Contains(csp, "form-action 'self' http://127.0.0.1:33418") ||
		!strings.Contains(csp, "img-src 'self'") ||
		strings.Contains(csp, "unsafe") || page.header.Get("X-Frame-Options") != "DENY" || page.header.Get("Referrer-Policy") != "same-origin" ||
		!strings.Contains(page.body, `<meta name="referrer" content="same-origin">`) ||
		!strings.Contains(page.body, `src="/oauth/static/hm-logo.svg"`) || !strings.Contains(page.body, `srcset="/oauth/static/hm-logo-dark.svg"`) {
		t.Errorf("headers = %v", page.header)
	}
	code := b.approve(page)
	status, tokens, header := h.tokenRequest(exchangeForm(code, verifier))
	if status != http.StatusOK || tokens["token_type"] != "Bearer" || tokens["expires_in"] != float64(600) ||
		header.Get("Cache-Control") != "no-store" {
		t.Fatalf("token = %d %v", status, tokens)
	}
	a, err := h.agents.Authenticate(context.Background(), tokens["access_token"].(string), testResource, "")
	if err != nil || a.DisplayName != "Claude" || a.OAuthClient != testClient || !a.ClientVerified || a.CreatedBy != "u-admin" {
		t.Errorf("agent = %+v, %v", a, err)
	}
	// The code is single-use.
	if status, out, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("second exchange = %d %v", status, out)
	}
	// Refresh with rotation through the endpoint.
	refresh := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"].(string)}, "client_id": {testClient}}
	status, next, _ := h.tokenRequest(refresh)
	if status != http.StatusOK || next["refresh_token"] == tokens["refresh_token"] {
		t.Fatalf("refresh = %d %v", status, next)
	}
	// Presented again after the grace period, it is reuse (#71).
	h.agents.SetClock(func() time.Time { return time.Now().Add(agent.RefreshGracePeriod + time.Second) })
	if status, out, _ := h.tokenRequest(refresh); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("reused refresh token = %d %v", status, out)
	}
	if _, err := h.agents.Authenticate(context.Background(), next["access_token"].(string), testResource, ""); err == nil {
		t.Error("token of the reused family still valid")
	}
	out := h.auditLog()
	if !strings.Contains(out, `"event":"agent.registered"`) || !strings.Contains(out, `"id":"u-admin"`) ||
		!strings.Contains(out, `"error":"refresh_token_reused"`) {
		t.Errorf("audit log:\n%s", out)
	}
}

// Negative catalog: PKCE missing or wrong verifier, redirect URI differs, client
// metadata unusable → rejected. Errors about client and redirect URI are never
// redirected.
func TestAuthorizeRejects(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	pages := map[string]func(url.Values){
		"unknown client":       func(q url.Values) { q.Set("client_id", "https://evil.example.org/c.json") },
		"unverified client":    func(q url.Values) { q.Set("client_id", "n8n-kitchen") },
		"no client":            func(q url.Values) { q.Del("client_id") },
		"other redirect":       func(q url.Values) { q.Set("redirect_uri", "https://evil.example.org/cb") },
		"redirect upper case":  func(q url.Values) { q.Set("redirect_uri", "https://APP.example.org/cb") },
		"redirect longer path": func(q url.Values) { q.Set("redirect_uri", "https://app.example.org/cb/x") },
		"no redirect":          func(q url.Values) { q.Del("redirect_uri") },
		"repeated parameter":   func(q url.Values) { q.Add("state", "again") },
		"state with newline":   func(q url.Values) { q.Set("state", "a\nb") },
		"state too long":       func(q url.Values) { q.Set("state", strings.Repeat("s", 513)) },
	}
	for name, edit := range pages {
		res := h.browser().get(authorizeQuery(challenge, edit))
		if res.status != http.StatusBadRequest || res.location != "" {
			t.Errorf("%s: %d %q", name, res.status, res.location)
		}
	}
	redirects := map[string]struct {
		edit func(url.Values)
		want string
	}{
		"implicit flow":       {func(q url.Values) { q.Set("response_type", "token") }, "unsupported_response_type"},
		"no challenge":        {func(q url.Values) { q.Del("code_challenge") }, "invalid_request"},
		"plain challenge":     {func(q url.Values) { q.Set("code_challenge_method", "plain") }, "invalid_request"},
		"short challenge":     {func(q url.Values) { q.Set("code_challenge", "abc") }, "invalid_request"},
		"no resource":         {func(q url.Values) { q.Del("resource") }, "invalid_target"},
		"other resource":      {func(q url.Values) { q.Set("resource", "https://other.example.org/mcp") }, "invalid_target"},
		"resource with slash": {func(q url.Values) { q.Set("resource", testResource+"/") }, "invalid_target"},
	}
	for name, tc := range redirects {
		res := h.browser().get(authorizeQuery(challenge, tc.edit))
		u, _ := url.Parse(res.location)
		if res.status != http.StatusFound || !strings.HasPrefix(res.location, testRedirect) || u.Query().Get("error") != tc.want ||
			u.Query().Get("state") != "agent-state" || u.Query().Get("iss") != testPublicURL {
			t.Errorf("%s: %d %q", name, res.status, res.location)
		}
	}
}

// Negative catalog: PKCE missing or wrong verifier, redirect URI or client differ, code
// expired → rejected at the token endpoint.
func TestTokenExchangeRejects(t *testing.T) {
	h := newHarness(t)
	consumes := map[string]func(url.Values){
		"wrong verifier": func(f url.Values) { f.Set("code_verifier", strings.Repeat("v", 43)) },
		"short verifier": func(f url.Values) { f.Set("code_verifier", "abc") },
		"other client":   func(f url.Values) { f.Set("client_id", "https://evil.example.org/c.json") },
		"other redirect": func(f url.Values) { f.Set("redirect_uri", "http://127.0.0.1:1/callback") },
		"other resource": func(f url.Values) { f.Set("resource", "https://other.example.org/mcp") },
	}
	for name, edit := range consumes {
		b := h.browser()
		verifier, challenge := pkce()
		code := b.approve(b.consentAs(challenge, "admin-code"))
		form := exchangeForm(code, verifier)
		edit(form)
		if status, out, _ := h.tokenRequest(form); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
			t.Errorf("%s: %d %v", name, status, out)
		}
		// A failed attempt consumes the code: no second try with the right values.
		if status, _, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusBadRequest {
			t.Errorf("%s: code still usable", name)
		}
	}
	malformed := map[string]struct {
		edit func(url.Values, string)
		want string
	}{
		"no verifier":        {func(f url.Values, _ string) { f.Del("code_verifier") }, "invalid_request"},
		"repeated parameter": {func(f url.Values, v string) { f.Add("code_verifier", v) }, "invalid_request"},
		"unknown grant type": {func(f url.Values, _ string) { f.Set("grant_type", "password") }, "unsupported_grant_type"},
		"client credentials": {func(f url.Values, _ string) { f.Set("grant_type", "client_credentials") }, "unsupported_grant_type"},
		"unknown code":       {func(f url.Values, _ string) { f.Set("code", "hmc_"+strings.Repeat("A", 43)) }, "invalid_grant"},
	}
	for name, tc := range malformed {
		verifier, _ := pkce()
		form := exchangeForm("hmc_x", verifier)
		tc.edit(form, verifier)
		if status, out, _ := h.tokenRequest(form); status != http.StatusBadRequest || out["error"] != tc.want {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// An expired code.
	b := h.browser()
	verifier, challenge := pkce()
	code := b.approve(b.consentAs(challenge, "admin-code"))
	h.clock.Add(codeTTL)
	if status, out, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("expired code: %d %v", status, out)
	}
	// Not a form.
	resp, err := h.srv.Client().Post(h.srv.URL+TokenPath, "application/json", strings.NewReader(`{"grant_type":"refresh_token"}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("JSON body: %d", resp.StatusCode)
	}
	if n := countAgents(t, h); n != 0 {
		t.Errorf("%d agents admitted", n)
	}
}

// Client authentication is refused, not ignored: nobody may believe it was checked (#70).
// The refusal comes before the code is looked at, so the code stays usable.
func TestTokenRequestRefusesClientAuthentication(t *testing.T) {
	h := newHarness(t)
	for _, param := range []string{"client_assertion", "client_assertion_type", "client_secret"} {
		b := h.browser()
		verifier, challenge := pkce()
		code := b.approve(b.consentAs(challenge, "admin-code"))
		form := exchangeForm(code, verifier)
		form.Set(param, "x")
		if status, out, _ := h.tokenRequest(form); status != http.StatusBadRequest || out["error"] != "invalid_client" {
			t.Errorf("%s: %d %v", param, status, out)
		}
		if status, out, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusOK {
			t.Errorf("%s: code consumed by the refused request: %d %v", param, status, out)
		}
	}
}

// A client that presents the same refresh token twice in a row, as after a retry, gets
// two working pairs instead of losing access (#71).
// Basic authentication in the header (client_secret_basic) is refused the same way, with
// 401 as RFC 6749 section 5.2 asks for (#70).
func TestTokenRequestRefusesBasicAuthentication(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	verifier, challenge := pkce()
	code := b.approve(b.consentAs(challenge, "admin-code"))
	req, err := http.NewRequest(http.MethodPost, h.srv.URL+TokenPath, strings.NewReader(exchangeForm(code, verifier).Encode()))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	req.SetBasicAuth(testClient, "secret")
	resp, err := h.srv.Client().Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusUnauthorized || resp.Header.Get("WWW-Authenticate") == "" {
		t.Errorf("basic auth: %d %q", resp.StatusCode, resp.Header.Get("WWW-Authenticate"))
	}
	if status, out, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusOK {
		t.Errorf("code consumed by the refused request: %d %v", status, out)
	}
}

func TestRefreshTwiceWithinTheGracePeriod(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	verifier, challenge := pkce()
	_, tokens, _ := h.tokenRequest(exchangeForm(b.approve(b.consentAs(challenge, "admin-code")), verifier))
	form := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["refresh_token"].(string)}, "client_id": {testClient}, "resource": {testResource}}
	for i := range 2 {
		if status, out, _ := h.tokenRequest(form); status != http.StatusOK || out["access_token"] == nil {
			t.Errorf("refresh %d: %d %v", i+1, status, out)
		}
	}
}

func TestRefreshRejects(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	verifier, challenge := pkce()
	_, tokens, _ := h.tokenRequest(exchangeForm(b.approve(b.consentAs(challenge, "admin-code")), verifier))
	rt := tokens["refresh_token"].(string)
	for name, tc := range map[string]struct {
		form url.Values
		want string
	}{
		"other client":   {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {"https://evil.example.org/c.json"}}, "invalid_grant"},
		"no client":      {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}}, "invalid_request"},
		"other resource": {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {testClient}, "resource": {"https://x.example.org/mcp"}}, "invalid_target"},
		"access token":   {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {tokens["access_token"].(string)}, "client_id": {testClient}}, "invalid_grant"},
		"assertion":      {url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {testClient}, "client_assertion": {"x"}}, "invalid_client"},
	} {
		if status, out, _ := h.tokenRequest(tc.form); status != http.StatusBadRequest || out["error"] != tc.want {
			t.Errorf("%s: %d %v", name, status, out)
		}
	}
	// The refused attempts did not use the token up.
	ok := url.Values{"grant_type": {"refresh_token"}, "refresh_token": {rt}, "client_id": {testClient}, "resource": {testResource}}
	if status, out, _ := h.tokenRequest(ok); status != http.StatusOK {
		t.Errorf("valid refresh: %d %v", status, out)
	}
}

// Negative catalog: admission by a non-admin → rejected (E2E scenario 10 at unit level).
func TestNonAdminCannotAdmit(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	res := b.signIn(b.get(authorizeQuery(challenge, nil)), "plain-code")
	if res.status != http.StatusForbidden || !strings.Contains(res.body, "administrators") {
		t.Errorf("non-admin = %d\n%s", res.status, res.body)
	}
	if res := b.get(ConsentPath); res.status != http.StatusBadRequest {
		t.Errorf("consent after refusal = %d", res.status)
	}
	if out := h.auditLog(); !strings.Contains(out, `"event":"auth.rejected"`) || !strings.Contains(out, `"error":"not_admin"`) ||
		!strings.Contains(out, `"id":"u-plain"`) || !strings.Contains(out, `"auth":{"reason":"other"}`) {
		t.Errorf("audit log:\n%s", out)
	}
	if n := countAgents(t, h); n != 0 {
		t.Errorf("%d agents", n)
	}
}

// One rule of administrator rights (S6-F2): what the platform's list of people says, never
// what a sign-in claims; rights given there count at once after the cache's time.
func TestOnlyTheListOfPeopleMakesAnAdministrator(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	res := b.signIn(b.get(authorizeQuery(challenge, nil)), "claimed-code")
	if res.status != http.StatusForbidden || !strings.Contains(res.body, "administrators") {
		t.Errorf("claimed administrator = %d\n%s", res.status, res.body)
	}
	if out := h.auditLog(); !strings.Contains(out, `"error":"not_admin"`) || !strings.Contains(out, `"id":"u-claimed"`) {
		t.Errorf("audit log:\n%s", out)
	}
	h.identity.SetAdmin("u-claimed", true)
	h.clock.Add(people.TTL)
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "claimed-code"); res.status != http.StatusSeeOther {
		t.Errorf("administrator by the list = %d\n%s", res.status, res.body)
	}
}

// Without an answer of the platform nobody signs in (fail closed); a person the contract
// refuses signs nobody in, logged by the field; without Admins nobody signs in either.
func TestAdministratorCheckFailsClosed(t *testing.T) {
	h := newHarness(t)
	h.identity.Fail(errors.New("platform down"))
	b := h.browser()
	_, challenge := pkce()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); res.status != http.StatusBadGateway {
		t.Errorf("administrator check failing = %d\n%s", res.status, res.body)
	}

	// A fresh harness: nothing of the failure above is cached or rate-limited in the log.
	h = newHarness(t)
	var logs lockedBuffer
	h.server.cfg.Logger = slog.New(slog.NewTextHandler(&logs, nil))
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "invalid-code"); res.status != http.StatusBadGateway {
		t.Errorf("invalid person = %d\n%s", res.status, res.body)
	}
	if out := logs.String(); !strings.Contains(out, "invalid person: subject") || strings.Contains(out, "u invalid") {
		t.Errorf("logs = %s", out)
	}
	if persons, _ := h.identity.Calls(); persons != 0 {
		t.Errorf("the platform was asked %d times about a person the contract refuses", persons)
	}

	h.server.cfg.Admins = nil
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); res.status != http.StatusBadGateway {
		t.Errorf("without Admins = %d\n%s", res.status, res.body)
	}
	if out := logs.String(); !strings.Contains(out, "no administrator check") {
		t.Errorf("logs = %s", out)
	}
}

// The callback asks the platform's list of people afresh, not the cache: rights given or
// taken a moment ago count at once (as main did with a live current_user).
func TestTheCallbackReadsTheAdministratorsFresh(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	b := h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); res.status != http.StatusSeeOther {
		t.Fatalf("administrator = %d\n%s", res.status, res.body)
	}
	before, _ := h.identity.Calls()
	h.identity.SetAdmin("u-claimed", true)
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "claimed-code"); res.status != http.StatusSeeOther {
		t.Errorf("administrator a moment ago = %d\n%s", res.status, res.body)
	}
	h.identity.SetAdmin("u-admin", false)
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "admin-code"); res.status != http.StatusForbidden {
		t.Errorf("rights taken a moment ago = %d\n%s", res.status, res.body)
	}
	if after, _ := h.identity.Calls(); after != before+2 {
		t.Errorf("the platform was asked %d times for two sign-ins", after-before)
	}
}

// A name the contract does not take keeps nobody out: only the subject decides.
func TestSignInWithAnInvalidName(t *testing.T) {
	h := newHarness(t)
	h.server.cfg.SignIn = &fake.SignIn{People: map[string]platform.Person{
		"long-code": {Subject: "u-admin", Name: strings.Repeat("n", platform.MaxNameBytes+1), Active: true},
		"utf8-code": {Subject: "u-admin", Name: "\xff", Active: true},
	}}
	_, challenge := pkce()
	for _, code := range []string{"long-code", "utf8-code"} {
		b := h.browser()
		if res := b.signIn(b.get(authorizeQuery(challenge, nil)), code); res.status != http.StatusSeeOther || res.location != ConsentPath {
			t.Errorf("%s = %d %q", code, res.status, res.location)
		}
	}
}

// Who loses administrator rights after signing in cannot admit an agent with the session
// they still hold: the consent is checked afresh (fail closed if the platform is down).
func TestConsentOfADemotedAdministrator(t *testing.T) {
	for _, tc := range []struct {
		name   string
		demote func(h *harness)
		status int
	}{
		{"rights taken", func(h *harness) { h.identity.SetAdmin("u-admin", false) }, http.StatusForbidden},
		{"platform down", func(h *harness) { h.identity.Fail(errors.New("platform down")) }, http.StatusBadGateway},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newHarness(t)
			b := h.browser()
			_, challenge := pkce()
			page := b.consentAs(challenge, "admin-code")
			tc.demote(h)
			res := b.post(ConsentPath, url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"approve"},
				"name": {"Claude"}, "template": {voiceChoice}})
			if res.status != tc.status {
				t.Errorf("consent = %d %q\n%s", res.status, res.location, res.body)
			}
			if res := b.get(ConsentPath); res.status != http.StatusBadRequest {
				t.Errorf("consent page afterwards = %d", res.status)
			}
			if tc.status == http.StatusForbidden && !strings.Contains(h.auditLog(), `"error":"not_admin"`) {
				t.Errorf("audit log:\n%s", h.auditLog())
			}
			if n := countAgents(t, h); n != 0 {
				t.Errorf("%d agents", n)
			}
		})
	}
}

func TestCallbackRejects(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()

	// No session.
	if res := h.browser().get(CallbackPath + "?code=admin-code&state=x"); res.status != http.StatusBadRequest {
		t.Errorf("no session: %d", res.status)
	}
	// Wrong state: the attempt is used up.
	b := h.browser()
	toHA := b.get(authorizeQuery(challenge, nil))
	if res := b.get(CallbackPath + "?code=admin-code&state=wrong"); res.status != http.StatusBadRequest {
		t.Errorf("wrong state: %d", res.status)
	}
	if res := b.signIn(toHA, "admin-code"); res.status != http.StatusBadRequest {
		t.Errorf("right state after a wrong one: %d", res.status)
	}
	// State replayed.
	b = h.browser()
	toHA = b.get(authorizeQuery(challenge, nil))
	b.signIn(toHA, "admin-code")
	if res := b.signIn(toHA, "admin-code"); res.status != http.StatusBadRequest {
		t.Errorf("replayed state: %d", res.status)
	}
	// Home Assistant refuses the code.
	b = h.browser()
	if res := b.signIn(b.get(authorizeQuery(challenge, nil)), "bad-code"); res.status != http.StatusBadGateway {
		t.Errorf("sign-in failed: %d", res.status)
	}
	// Repeated parameters.
	b = h.browser()
	toHA = b.get(authorizeQuery(challenge, nil))
	u, _ := url.Parse(toHA.location)
	if res := b.get(CallbackPath + "?code=admin-code&state=" + url.QueryEscape(u.Query().Get("state")) + "&state=x"); res.status != http.StatusBadRequest {
		t.Errorf("repeated state: %d", res.status)
	}
	// An expired session.
	b = h.browser()
	toHA = b.get(authorizeQuery(challenge, nil))
	h.clock.Add(sessionTTL)
	if res := b.signIn(toHA, "admin-code"); res.status != http.StatusBadRequest {
		t.Errorf("expired session: %d", res.status)
	}
}

// Under an https public origin only the cookie with the __Host- prefix counts; the same
// session under the name without it is ignored (SPEC-v0 section 11.7 item 5, issue #163).
func TestOnlyTheHostPrefixedCookieCounts(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	b.consentAs(challenge, "admin-code")
	srvURL, _ := url.Parse(h.srv.URL)
	cookies := b.c.Jar.Cookies(srvURL)
	if len(cookies) != 1 || cookies[0].Name != "__Host-hm_session" {
		t.Fatalf("cookies = %v", cookies)
	}
	for _, name := range []string{"__Host-hm_session", "hm_session"} {
		req, _ := http.NewRequest(http.MethodGet, h.srv.URL+ConsentPath, nil)
		req.AddCookie(&http.Cookie{Name: name, Value: cookies[0].Value})
		res := h.browser().do(req)
		if ok := res.status == http.StatusOK; ok != (name == "__Host-hm_session") {
			t.Errorf("%s: %d", name, res.status)
		}
	}
}

// The session cookie changes at sign-in; a cookie planted before is worth nothing.
func TestSessionFixation(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	toHA := b.get(authorizeQuery(challenge, nil))
	srvURL, _ := url.Parse(h.srv.URL)
	before := b.c.Jar.Cookies(srvURL)
	b.signIn(toHA, "admin-code")
	after := b.c.Jar.Cookies(srvURL)
	if len(before) != 1 || len(after) != 1 || before[0].Value == after[0].Value || before[0].Name != "__Host-hm_session" {
		t.Fatalf("cookies before %v, after %v", before, after)
	}
	attacker := h.browser()
	attacker.c.Jar.SetCookies(srvURL, before)
	if res := attacker.get(ConsentPath); res.status != http.StatusBadRequest {
		t.Errorf("planted cookie: %d", res.status)
	}
}

// Negative catalog (UI): request without CSRF token → rejected.
func TestConsentRejects(t *testing.T) {
	h := newHarness(t)
	h.server.onboarding.raise(1000, 1000) // many sign-ins from one sender on purpose
	_, challenge := pkce()
	form := func(csrf, name, template string, action ...string) url.Values {
		f := url.Values{"name": {name}, "template": {template}}
		if csrf != "" {
			f.Set("csrf", csrf)
		}
		if len(action) > 0 {
			f.Set("action", action[0])
		}
		return f
	}
	for name, tc := range map[string]struct {
		form   func(csrf string) url.Values
		header []string
		status int
	}{
		"no csrf":      {func(string) url.Values { return form("", "x", "voice-assistant", "approve") }, nil, http.StatusForbidden},
		"wrong csrf":   {func(string) url.Values { return form("x", "x", "voice-assistant", "approve") }, nil, http.StatusForbidden},
		"cross origin": {func(c string) url.Values { return form(c, "x", "voice-assistant", "approve") }, []string{"Origin", "https://evil.example.org"}, http.StatusForbidden},
		"null origin":  {func(c string) url.Values { return form(c, "x", voiceChoice, "approve") }, []string{"Origin", "null"}, http.StatusForbidden},
		"bad name":     {func(c string) url.Values { return form(c, "bad\u202ename", "voice-assistant", "approve") }, nil, http.StatusBadRequest},
		"empty name":   {func(c string) url.Values { return form(c, " ", "voice-assistant", "approve") }, nil, http.StatusBadRequest},
		"no template":  {func(c string) url.Values { return form(c, "x", "none", "approve") }, nil, http.StatusBadRequest},
		"no action":    {func(c string) url.Values { return form(c, "x", "voice-assistant") }, nil, http.StatusBadRequest},
		"no digest":    {func(c string) url.Values { return form(c, "x", "voice-assistant", "approve") }, nil, http.StatusBadRequest},
	} {
		b := h.browser()
		page := b.consentAs(challenge, "admin-code")
		res := b.post(ConsentPath, tc.form(csrfOf(t, page.body)), tc.header...)
		if res.status != tc.status || res.location != "" {
			t.Errorf("%s: %d %q", name, res.status, res.location)
		}
	}
	// Deny goes back to the agent with access_denied.
	b := h.browser()
	page := b.consentAs(challenge, "admin-code")
	res := b.post(ConsentPath, url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"deny"}})
	if u, _ := url.Parse(res.location); res.status != http.StatusSeeOther || u.Query().Get("error") != "access_denied" {
		t.Errorf("deny = %d %q", res.status, res.location)
	}
	if n := countAgents(t, h); n != 0 {
		t.Errorf("%d agents", n)
	}
}

// A consent post without Origin counts as coming from another origin (SPEC-v0 section 11.7
// item 5, issue #163): browsers send it with every form post.
func TestConsentNeedsTheOrigin(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	b := h.browser()
	page := b.consentAs(challenge, "admin-code")
	form := url.Values{"csrf": {csrfOf(t, page.body)}, "name": {"x"}, "template": {voiceChoice}, "action": {"approve"}}
	if res := b.post(ConsentPath, form, "Origin", ""); res.status != http.StatusForbidden || res.location != "" {
		t.Errorf("no origin: %d %q", res.status, res.location)
	}
	if n := countAgents(t, h); n != 0 {
		t.Errorf("%d agents", n)
	}
}

func TestConsentWithoutTemplates(t *testing.T) {
	h := newHarness(t)
	if err := h.adm.RemoveTemplate(context.Background(), "voice-assistant", audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"hm-read-only", "hm-light-climate", "hm-voice-cautious"} {
		if err := h.adm.SetHidden(context.Background(), name, true, audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}); err != nil {
			t.Fatal(err)
		}
	}
	_, challenge := pkce()
	if res := h.browser().consentAs(challenge, "admin-code"); res.status != http.StatusConflict {
		t.Errorf("consent page = %d", res.status)
	}
}

// E2E scenario 7 at unit level: no admission during the emergency stop.
func TestEmergencyStopBlocksAdmission(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	verifier, challenge := pkce()
	code := b.approve(b.consentAs(challenge, "admin-code"))
	if _, err := h.agents.SetEmergencyStop(context.Background(), true, audit.Actor{Kind: audit.ActorUser, ID: "u-admin"}); err != nil {
		t.Fatal(err)
	}
	if status, out, _ := h.tokenRequest(exchangeForm(code, verifier)); status != http.StatusBadRequest || out["error"] != "invalid_grant" {
		t.Errorf("exchange during stop = %d %v", status, out)
	}
	if n := countAgents(t, h); n != 0 {
		t.Errorf("%d agents", n)
	}
}

func TestPagesFollowTheBrowserLanguage(t *testing.T) {
	h := newHarness(t)
	req, _ := http.NewRequest(http.MethodGet, h.srv.URL+ConsentPath, nil)
	req.Header.Set("Accept-Language", "fr-FR, de-DE;q=0.8, en;q=0.5")
	res := h.browser().do(req)
	if !strings.Contains(res.body, `lang="de"`) || !strings.Contains(res.body, "abgelaufen") {
		t.Errorf("page:\n%s", res.body)
	}
	if res := h.browser().get(ConsentPath); !strings.Contains(res.body, `lang="en"`) {
		t.Errorf("default language:\n%s", res.body)
	}
}

// Unauthenticated requests cannot fill the session store: one sender gets at most
// maxSessionsPerSender sessions, all together at most maxSessions.
func TestTooManySignInsInProgress(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	for range maxSessionsPerSender {
		h.browser().get(authorizeQuery(challenge, nil))
	}
	if res := h.browser().get(authorizeQuery(challenge, nil)); res.status != http.StatusServiceUnavailable {
		t.Errorf("one sender over its limit: status %d", res.status)
	}
	// A pairing sign-in needs a session only after Home Assistant signed in an administrator.
	b := h.browser()
	if res := b.signIn(b.get(PairPath), "admin-code"); res.status != http.StatusServiceUnavailable {
		t.Errorf("pairing of one sender over its limit: status %d", res.status)
	}
	senders := 0
	h.server.clientAddr = func(*http.Request) string { senders++; return fmt.Sprint("10.0.", senders/250, ".", senders%250) }
	for range maxSessions - maxSessionsPerSender {
		h.browser().get(authorizeQuery(challenge, nil))
	}
	if res := h.browser().get(authorizeQuery(challenge, nil)); res.status != http.StatusServiceUnavailable {
		t.Errorf("status %d", res.status)
	}
	b = h.browser()
	if res := b.signIn(b.get(PairPath), "admin-code"); res.status != http.StatusServiceUnavailable {
		t.Errorf("pair: status %d", res.status)
	}
	h.clock.Add(sessionTTL)
	if res := h.browser().get(authorizeQuery(challenge, nil)); res.status != http.StatusFound {
		t.Errorf("after expiry: status %d", res.status)
	}
}

func TestErrorsReachTheAgentWithoutDetails(t *testing.T) {
	h := newHarness(t)
	h.server.cfg.Tokens = failingTokens{}
	status, out, _ := h.tokenRequest(url.Values{"grant_type": {"refresh_token"}, "refresh_token": {"x"}, "client_id": {testClient}})
	if status != http.StatusInternalServerError || len(out) != 1 || out["error"] != "server_error" {
		t.Errorf("%d %v", status, out)
	}
}

type failingTokens struct{}

func (failingTokens) Refresh(context.Context, string, string, string, agent.Holder) (agent.TokenPair, error) {
	return agent.TokenPair{}, errors.New("database is locked")
}

func (failingTokens) Bind(context.Context, agent.TokenPair, agent.Holder) (agent.TokenPair, error) {
	return agent.TokenPair{}, errors.New("database is locked")
}

// Two decisions posted at the same time in one session admit one agent.
func TestConcurrentConsentDecidesOnce(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	page := b.consentAs(challenge, "admin-code")
	form := url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"approve"}, "name": {"x"}, "template": {voiceChoice}}
	var wg sync.WaitGroup
	results := make([]response, 8)
	for i := range results {
		wg.Go(func() { results[i] = b.post(ConsentPath, form) })
	}
	wg.Wait()
	codes := 0
	for _, res := range results {
		if strings.Contains(res.location, "code=") {
			codes++
		}
	}
	if codes != 1 {
		t.Errorf("%d codes issued", codes)
	}
}

// The consent page says in plain words what each template allows, offers no hidden base
// template and refuses one named anyway.
func TestConsentShowsTemplatesInPlainWords(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	if err := h.adm.SetHidden(ctx, "hm-light-climate", true, audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}); err != nil {
		t.Fatal(err)
	}
	_, challenge := pkce()
	b := h.browser()
	page := b.consentAs(challenge, "admin-code")
	for _, want := range []string{"Voice assistant (cautious)", "Built in", "Asks you first", "Locks: unlock, open",
		"Never", "Cameras: everything", "Everything else is forbidden.", `value="hm-read-only@sha256:`, `aria-describedby="template-0-details" required checked`, `value="` + voiceChoice + `"`} {
		if !strings.Contains(page.body, want) {
			t.Errorf("consent page lacks %q", want)
		}
	}
	if strings.Contains(page.body, `value="hm-light-climate"`) {
		t.Error("a hidden base template is offered")
	}
	res := b.post(ConsentPath, url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"approve"}, "name": {"Claude"}, "template": {"hm-light-climate"}})
	if res.status != http.StatusBadRequest {
		t.Errorf("approve with a hidden template = %d", res.status)
	}
}

// Names and device IDs of templates are text, never markup, and a template granting
// critical actions without approval is not offered here (it needs the UI's separate
// confirmation).
func TestConsentEscapesAndLeavesOutCriticalTemplates(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	local := audit.Actor{Kind: audit.ActorUser, ID: "local-admin"}
	doc := mustDocument(t, h, "voice-assistant")
	evil := strings.Replace(string(doc), `{"any":true}`, `{"entity_id":"light.<script>x</script>"}`, 1)
	if err := h.adm.PutTemplate(ctx, "evil", []byte(evil), local); err != nil {
		t.Fatal(err)
	}
	critical := strings.Replace(string(doc), `"rules":[`, `"rules":[{"id":"r-door","resource":{"category":"lock"},"actions":["unlock"],"decision":"allow","allow_critical":true},`, 1)
	if err := h.adm.PutTemplate(ctx, "doors", []byte(critical), local); err != nil {
		t.Fatal(err)
	}
	_, challenge := pkce()
	page := h.browser().consentAs(challenge, "admin-code")
	if strings.Contains(page.body, "<script>") || !strings.Contains(page.body, "light.&lt;script&gt;x&lt;/script&gt;") {
		t.Error("an entity ID was not escaped")
	}
	if strings.Contains(page.body, `value="doors@`) {
		t.Error("a template granting critical actions without approval is offered")
	}
}

// RFC 6749 section 4.1.1: state is opaque to the server. Every printable ASCII
// character, the space and the tilde included, and up to maxStateLen of them, reach the
// agent unchanged.
func TestAuthorizeReturnsAStateAtTheLimits(t *testing.T) {
	h := newHarness(t)
	_, challenge := pkce()
	state := " ~" + strings.Repeat("s", maxStateLen-2)
	res := h.browser().get(authorizeQuery(challenge, func(q url.Values) {
		q.Set("state", state)
		q.Set("response_type", "token") // answered at the redirect URI, with the state
	}))
	u, _ := url.Parse(res.location)
	if res.status != http.StatusFound || u.Query().Get("state") != state {
		t.Errorf("state of %d characters: %d %q", len(state), res.status, res.location)
	}
}

// New keeps a DPoP mode the configuration sets; only an empty one becomes off.
func TestNewKeepsTheConfiguredDPoPMode(t *testing.T) {
	for set, want := range map[dpop.Mode]dpop.Mode{"": dpop.ModeOff, dpop.ModeOptional: dpop.ModeOptional, dpop.ModeRequired: dpop.ModeRequired} {
		if got := New(Config{DPoPMode: set}).dpopMode(); got != want {
			t.Errorf("DPoPMode %q => %q, want %q", set, got, want)
		}
	}
}

// A template that passes a name without a value still renders: the dangling name is
// ignored instead of crashing the page.
func TestTranslationIgnoresANameWithoutValue(t *testing.T) {
	p := page{Lang: i18n.EN}
	if got, want := p.T(i18n.SummaryLine, "subject", "Lights", "actions"), p.T(i18n.SummaryLine, "subject", "Lights"); got != want {
		t.Errorf("T with a dangling name = %q, want %q", got, want)
	}
}

// The decision ends the browser session: the cookie is deleted at once (Max-Age=0), not
// kept for another second.
func TestConsentDeletesTheSessionCookie(t *testing.T) {
	h := newHarness(t)
	b := h.browser()
	_, challenge := pkce()
	page := b.consentAs(challenge, "admin-code")
	res := b.post(ConsentPath, url.Values{"csrf": {csrfOf(t, page.body)}, "action": {"approve"},
		"name": {"Claude"}, "template": {voiceChoice}})
	var deleted bool
	for _, c := range (&http.Response{Header: res.header}).Cookies() {
		if c.Name == h.server.cookie && c.Value == "" && c.MaxAge < 0 {
			deleted = true
		}
	}
	if res.status != http.StatusSeeOther || !deleted {
		t.Errorf("consent = %d, Set-Cookie %q", res.status, res.header.Values("Set-Cookie"))
	}
}

// Admissions are logged for the operator, and an audit entry that was written is not
// reported as a failed write.
func TestAdmissionIsLoggedAndAuditWritesAreQuiet(t *testing.T) {
	h := newHarness(t)
	var log syncBuffer
	h.server.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	ctx := context.Background()
	_, _ = h.server.Check(ctx, uiSession, "BBBB-BBBB") // a refusal, written to the audit log
	a := h.device("n8n-kitchen")
	c, err := h.server.Check(ctx, uiSession, a.UserCode)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.server.Approve(ctx, uiSession, approval(a.UserCode, c.PairingID)); err != nil {
		t.Fatal(err)
	}
	if out := log.String(); strings.Count(out, `msg="agent admitted"`) != 1 || strings.Contains(out, "audit log write failed") {
		t.Errorf("log:\n%s", out)
	}

	h.server.cfg.Audit = brokenAudit{}
	_, _ = h.server.Check(ctx, "other-user", "BBBB-BBBB")
	if !strings.Contains(log.String(), "audit log write failed") {
		t.Errorf("failed audit write not logged:\n%s", log.String())
	}
}

// A reconnection is logged for the operator like an admission.
func TestReconnectIsLogged(t *testing.T) {
	h := newHarness(t)
	ctx := context.Background()
	first := h.device("n8n-kitchen")
	c, _ := h.server.Check(ctx, uiSession, first.UserCode)
	admitted, err := h.server.Approve(ctx, uiSession, approval(first.UserCode, c.PairingID))
	if err != nil {
		t.Fatal(err)
	}
	h.clock.Add(deviceInterval)
	h.poll(first, "n8n-kitchen")
	h.stopAndRelease()

	var log syncBuffer
	h.server.cfg.Logger = slog.New(slog.NewTextHandler(&log, nil))
	again := h.device("n8n-kitchen")
	c, _ = h.server.Check(ctx, uiSession, again.UserCode)
	r := PairingReconnect{Code: again.UserCode, PairingID: c.PairingID, ClientID: admitted.ClientID, By: adminUser.Subject}
	if _, err := h.server.Reconnect(ctx, uiSession, r); err != nil {
		t.Fatal(err)
	}
	if out := log.String(); strings.Count(out, `msg="agent reconnected"`) != 1 || strings.Contains(out, "agent admitted") {
		t.Errorf("log:\n%s", out)
	}
}

// lockedBuffer is a log the server writes to while a test reads it.
type lockedBuffer struct {
	mu  sync.Mutex
	buf bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buf.String()
}
