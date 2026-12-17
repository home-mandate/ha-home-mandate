// SPDX-License-Identifier: AGPL-3.0-or-later

package oauth

import (
	"context"
	"crypto/x509"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// cimdServer serves client metadata documents; the resolver may reach it on loopback
// and any port, unlike in production.
type cimdServer struct {
	srv     *httptest.Server
	fetches atomic.Int64
	docs    map[string]func(w http.ResponseWriter, id string)
}

func newCIMDServer(t *testing.T) (*cimdServer, *CIMDResolver) {
	t.Helper()
	c := &cimdServer{docs: map[string]func(http.ResponseWriter, string){}}
	c.srv = httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		c.fetches.Add(1)
		h, ok := c.docs[r.URL.Path]
		if !ok {
			http.NotFound(w, r)
			return
		}
		h(w, c.srv.URL+r.URL.Path)
	}))
	t.Cleanup(c.srv.Close)
	roots := x509.NewCertPool()
	roots.AddCert(c.srv.Certificate())
	r := NewCIMDResolver(roots)
	r.allowAddr = func(netip.Addr) bool { return true }
	r.anyPort = true
	return c, r
}

func (c *cimdServer) json(path, body string) string {
	c.docs[path] = func(w http.ResponseWriter, id string) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.ReplaceAll(body, "$ID", id)))
	}
	return c.srv.URL + path
}

const goodDoc = `{"client_id":"$ID","client_name":"Claude Code","redirect_uris":["http://127.0.0.1:33418/callback","https://app.example.org/cb"],
"token_endpoint_auth_method":"none","grant_types":["authorization_code","refresh_token"],"response_types":["code"]}`

func TestResolveFetchesTheMetadataDocument(t *testing.T) {
	c, r := newCIMDServer(t)
	id := c.json("/client.json", goodDoc)
	got, err := r.Resolve(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || got.Name != "Claude Code" || !got.Verified || len(got.RedirectURIs) != 2 {
		t.Errorf("client = %+v", got)
	}
	// Cached: a second resolve does not fetch again.
	if _, err := r.Resolve(context.Background(), id); err != nil || c.fetches.Load() != 1 {
		t.Errorf("fetches = %d, %v", c.fetches.Load(), err)
	}
	r.now = func() time.Time { return time.Now().Add(cimdCacheTTL + time.Second) }
	if _, err := r.Resolve(context.Background(), id); err != nil || c.fetches.Load() != 2 {
		t.Errorf("after expiry: fetches = %d, %v", c.fetches.Load(), err)
	}
}

// ChatGPT's document declares private_key_jwt but also lists none among the methods it
// supports; it then redeems the code without client authentication (#70). Such a client
// is admitted as a public client like every other.
func TestResolveAcceptsAClientThatAlsoSupportsNone(t *testing.T) {
	c, r := newCIMDServer(t)
	id := c.json("/chatgpt.json", strings.Replace(goodDoc, `"token_endpoint_auth_method":"none"`,
		`"token_endpoint_auth_method":"private_key_jwt","token_endpoint_auth_methods_supported":["none","private_key_jwt"],"jwks_uri":"https://app.example.org/jwks.json"`, 1))
	got, err := r.Resolve(context.Background(), id)
	if err != nil {
		t.Fatal(err)
	}
	if got.ID != id || !got.Verified {
		t.Errorf("client = %+v", got)
	}
}

// RFC 9449 section 5.2: a client whose metadata say dpop_bound_access_tokens gets only
// bound tokens; without the member, or with false, nothing changes.
func TestResolveReadsDPoPBoundAccessTokens(t *testing.T) {
	c, r := newCIMDServer(t)
	for path, want := range map[string]bool{
		"/bound.json":   true,
		"/unbound.json": false,
		"/plain.json":   false,
	} {
		doc := goodDoc
		if path != "/plain.json" {
			doc = strings.Replace(goodDoc, `"response_types"`, fmt.Sprintf(`"dpop_bound_access_tokens":%t,"response_types"`, want), 1)
		}
		got, err := r.Resolve(context.Background(), c.json(path, doc))
		if err != nil || got.DPoPBound != want {
			t.Errorf("%s: %+v, %v", path, got, err)
		}
	}
	if _, err := r.Resolve(context.Background(), c.json("/string.json", strings.Replace(goodDoc, `"response_types"`,
		`"dpop_bound_access_tokens":"true","response_types"`, 1))); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("not a boolean: %v", err)
	}
}

// Negative catalog: client metadata unreachable, wrong format, client ID ≠ URL → rejected.
func TestResolveRejectsBadDocuments(t *testing.T) {
	c, r := newCIMDServer(t)
	cases := map[string]string{
		"client id differs":     c.json("/a", strings.Replace(goodDoc, `"client_id":"$ID"`, `"client_id":"https://evil.example.org/c"`, 1)),
		"client id with suffix": c.json("/b", strings.Replace(goodDoc, `"client_id":"$ID"`, `"client_id":"$ID/"`, 1)),
		"not json":              c.json("/c", `<html>`),
		"array":                 c.json("/d", `[]`),
		"secret auth":           c.json("/e", strings.Replace(goodDoc, `"none"`, `"client_secret_basic"`, 1)),
		"key auth only":         c.json("/n", strings.Replace(goodDoc, `"none"`, `"private_key_jwt"`, 1)),
		"key auth, no none":     c.json("/o", strings.Replace(goodDoc, `"none"`, `"private_key_jwt","token_endpoint_auth_methods_supported":["private_key_jwt"]`, 1)),
		"methods not a list":    c.json("/p", strings.Replace(goodDoc, `"none"`, `"private_key_jwt","token_endpoint_auth_methods_supported":"none"`, 1)),
		"redirect not a string": c.json("/f", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `42`, 1)),
		"plaintext redirect":    c.json("/g", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `"http://app.example.org/cb"`, 1)),
		"redirect fragment":     c.json("/h", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `"https://app.example.org/cb#x"`, 1)),
		"relative redirect":     c.json("/i", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `"/cb"`, 1)),
		"custom scheme":         c.json("/j", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `"com.example:/cb"`, 1)),
		"directive in host":     c.json("/m", strings.Replace(goodDoc, `"https://app.example.org/cb"`, `"https://a.example;sandbox/cb"`, 1)),
		"too large":             c.json("/k", `{"client_id":"$ID","pad":"`+strings.Repeat("x", 6<<10)+`"}`),
		"unknown":               c.srv.URL + "/missing",
		"duplicate keys":        c.json("/l", `{"client_id":"https://evil.example.org/c","client_id":"$ID","redirect_uris":[]}`),
	}
	c.docs["/redirect"] = func(w http.ResponseWriter, id string) {
		w.Header().Set("Location", "/a")
		w.WriteHeader(http.StatusFound)
	}
	cases["redirect"] = c.srv.URL + "/redirect"
	c.docs["/html"] = func(w http.ResponseWriter, id string) {
		w.Header().Set("Content-Type", "text/html")
		_, _ = w.Write([]byte(strings.ReplaceAll(goodDoc, "$ID", id)))
	}
	cases["wrong content type"] = c.srv.URL + "/html"
	for name, id := range cases {
		if _, err := r.Resolve(context.Background(), id); !errors.Is(err, ErrInvalidClient) {
			t.Errorf("%s: %v, want ErrInvalidClient", name, err)
		}
	}
}

// A failed fetch is remembered for a short while, so that repeated requests for a slow
// or broken document do not tie up the fetch slots; failures that are not the
// document's are never remembered.
func TestResolveRemembersFailuresBriefly(t *testing.T) {
	c, r := newCIMDServer(t)
	now := time.Now()
	r.now = func() time.Time { return now }
	var broken atomic.Bool
	broken.Store(true)
	c.docs["/flaky.json"] = func(w http.ResponseWriter, id string) {
		if broken.Load() {
			http.Error(w, "down", http.StatusInternalServerError)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(strings.ReplaceAll(goodDoc, "$ID", id)))
	}
	id := c.srv.URL + "/flaky.json"
	for range 3 {
		if _, err := r.Resolve(context.Background(), id); !errors.Is(err, ErrInvalidClient) {
			t.Fatalf("broken document: %v", err)
		}
	}
	broken.Store(false)
	if _, err := r.Resolve(context.Background(), id); !errors.Is(err, ErrInvalidClient) || c.fetches.Load() != 1 {
		t.Errorf("within the failure time: fetches = %d, %v", c.fetches.Load(), err)
	}
	now = now.Add(cimdFailTTL)
	if _, err := r.Resolve(context.Background(), id); err != nil || c.fetches.Load() != 2 {
		t.Errorf("after the failure time: fetches = %d, %v", c.fetches.Load(), err)
	}

	// The caller gave up, or all fetch slots were busy: not the document's failure.
	good := c.json("/good.json", goodDoc)
	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := r.Resolve(cancelled, good); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("cancelled: %v", err)
	}
	for range cimdParallel {
		r.fetching <- struct{}{}
	}
	other := c.json("/other.json", goodDoc)
	if _, err := r.Resolve(context.Background(), other); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("all slots busy: %v", err)
	}
	for range cimdParallel {
		<-r.fetching
	}
	for _, id := range []string{good, other} {
		if _, err := r.Resolve(context.Background(), id); err != nil {
			t.Errorf("%s afterwards: %v", id, err)
		}
	}

	// The memory of failures is bounded.
	for i := range cimdFailSize + 10 {
		_, _ = r.Resolve(context.Background(), fmt.Sprintf("%s/missing-%d", c.srv.URL, i))
	}
	if n := len(r.failed); n > cimdFailSize {
		t.Errorf("%d failures remembered", n)
	}
}

func TestResolveSanitizesTheName(t *testing.T) {
	c, r := newCIMDServer(t)
	for name, doc := range map[string]string{
		"bidi override": strings.Replace(goodDoc, `"Claude Code"`, `"Claude\u202eedoC"`, 1),
		"noncharacter":  strings.Replace(goodDoc, `"Claude Code"`, `"Claude\ufffe"`, 1),
		"too long":      strings.Replace(goodDoc, `"Claude Code"`, `"`+strings.Repeat("n", 81)+`"`, 1),
		"missing":       strings.Replace(goodDoc, `"client_name":"Claude Code",`, ``, 1),
	} {
		id := c.json("/"+strings.ReplaceAll(name, " ", "-"), doc)
		got, err := r.Resolve(context.Background(), id)
		if err != nil {
			t.Fatalf("%s: %v", name, err)
		}
		if got.Name != "127.0.0.1" {
			t.Errorf("%s: name %q, want the host", name, got.Name)
		}
	}
}

func TestResolveFreeIdentifiers(t *testing.T) {
	r := NewCIMDResolver(nil)
	got, err := r.Resolve(context.Background(), "n8n-kitchen")
	if err != nil || got.Verified || got.Name != "n8n-kitchen" || len(got.RedirectURIs) != 0 {
		t.Errorf("free identifier = %+v, %v", got, err)
	}
	for _, id := range []string{"", "N8N", "-x", "a b", strings.Repeat("a", 65), "http://plain.example.org/c",
		"https://example.org", "https://example.org/", "https://u:p@example.org/c", "https://example.org/c#f",
		"https://example.org:8443/c", "https://example.org/a/../c", "https://example.org/./c", "hm-client:x"} {
		if _, err := r.Resolve(context.Background(), id); !errors.Is(err, ErrInvalidClient) {
			t.Errorf("Resolve(%q) = %v, want ErrInvalidClient", id, err)
		}
	}
}

// The production resolver connects only to public addresses: the check runs on the
// address actually dialled, after DNS resolution.
func TestResolverRefusesNonPublicAddresses(t *testing.T) {
	r := NewCIMDResolver(nil)
	for addr, ok := range map[string]bool{
		"93.184.215.14:443": true, "[2606:2800:21f:cb07:6820:80da:af6b:8b2c]:443": true,
		"127.0.0.1:443": false, "[::1]:443": false, "10.0.0.5:443": false, "192.168.1.2:443": false,
		"172.16.0.1:443": false, "169.254.169.254:443": false, "100.64.0.1:443": false, "0.0.0.0:443": false,
		"[fd00::1]:443": false, "[fe80::1]:443": false, "[::ffff:127.0.0.1]:443": false, "[64:ff9b::a00:1]:443": false,
		"224.0.0.1:443": false, "198.18.0.1:443": false, "not-an-ip:443": false,
		"[::a00:1]:443": false, "[fec0::1]:443": false, "[2001:0:4136:e378:8000:63bf:3fff:fdd2]:443": false,
		"192.88.99.10:443": true, // deprecated 6to4 relay anycast, the E2E suite's public stand-in
	} {
		if err := r.control("tcp", addr, nil); (err == nil) != ok {
			t.Errorf("%s: %v", addr, err)
		}
	}
	// End to end: a metadata server on loopback is not reached.
	srv := httptest.NewTLSServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {
		t.Error("loopback server was contacted")
	}))
	defer srv.Close()
	r.anyPort = true
	if _, err := r.Resolve(context.Background(), srv.URL+"/client.json"); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("loopback: %v", err)
	}
}

func TestRedirectAllowed(t *testing.T) {
	registered := []string{"https://app.example.org/cb", "http://127.0.0.1:33418/callback", "http://localhost/cb", "http://[::1]:1/cb"}
	for uri, ok := range map[string]bool{
		"https://app.example.org/cb":        true,
		"https://APP.example.org/cb":        false,
		"https://app.example.org/CB":        false,
		"https://app.example.org/cb/x":      false,
		"https://app.example.org/cb?x=1":    false,
		"https://app.example.org/cb#x":      false,
		"https://app.example.org:8443/cb":   false,
		"http://127.0.0.1:50123/callback":   true, // RFC 8252 section 7.3: any port on loopback
		"http://127.0.0.1/callback":         true,
		"http://127.0.0.1:50123/callback/x": false,
		"http://127.0.0.1:50123/callback?a": false,
		"https://127.0.0.1:50123/callback":  false,
		"http://localhost:9000/cb":          true,
		"http://[::1]:9/cb":                 true,
		"http://127.0.0.2:1/callback":       false,
		"http://u@127.0.0.1:1/callback":     false,
		"":                                  false,
		"::":                                false,
	} {
		if got := redirectAllowed(registered, uri); got != ok {
			t.Errorf("redirectAllowed(%q) = %v, want %v", uri, got, ok)
		}
	}
}

// A cached document is used for less than cimdCacheTTL: exactly an hour after the fetch
// it is fetched again.
func TestResolveCacheExpiresAtTheTTL(t *testing.T) {
	c, r := newCIMDServer(t)
	now := time.Now()
	r.now = func() time.Time { return now }
	id := c.json("/client.json", goodDoc)
	if _, err := r.Resolve(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	now = now.Add(cimdCacheTTL - time.Nanosecond)
	if _, err := r.Resolve(context.Background(), id); err != nil || c.fetches.Load() != 1 {
		t.Errorf("just before the TTL: fetches = %d, %v", c.fetches.Load(), err)
	}
	now = now.Add(time.Nanosecond)
	if _, err := r.Resolve(context.Background(), id); err != nil || c.fetches.Load() != 2 {
		t.Errorf("at the TTL: fetches = %d, %v", c.fetches.Load(), err)
	}
}

// Every failed client is remembered, not only the last one: a second broken document
// does not make the resolver fetch the first one again.
func TestResolveRemembersEachFailedClient(t *testing.T) {
	c, r := newCIMDServer(t)
	first, second := c.srv.URL+"/missing-1", c.srv.URL+"/missing-2"
	for _, id := range []string{first, second, first, second} {
		if _, err := r.Resolve(context.Background(), id); !errors.Is(err, ErrInvalidClient) {
			t.Fatalf("%s: %v", id, err)
		}
	}
	if n := c.fetches.Load(); n != 2 {
		t.Errorf("fetches = %d, want 2 (each broken document once)", n)
	}
}

// The limits on a metadata document are inclusive: a document of exactly cimdMaxBytes,
// with exactly maxRedirectURIs redirect URIs and a name of exactly maxClientName
// characters (counted in characters, not bytes) is used as it is; one more is too much.
func TestResolveAcceptsDocumentsAtTheLimits(t *testing.T) {
	c, r := newCIMDServer(t)
	uris := make([]string, maxRedirectURIs+1)
	for i := range uris {
		uris[i] = fmt.Sprintf(`"https://app.example.org/cb%d"`, i)
	}
	name := strings.Repeat("ä", maxClientName)
	doc := func(uris []string) string {
		return `{"client_id":"$ID","client_name":"` + name + `","redirect_uris":[` + strings.Join(uris, ",") + `]}`
	}
	id := c.json("/ten.json", doc(uris[:maxRedirectURIs]))
	got, err := r.Resolve(context.Background(), id)
	if err != nil || len(got.RedirectURIs) != maxRedirectURIs || got.Name != name {
		t.Errorf("at the limits: %+v, %v", got, err)
	}
	if _, err := r.Resolve(context.Background(), c.json("/eleven.json", doc(uris))); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("one redirect URI too many: %v", err)
	}

	sized := func(path string, size int) string {
		id := c.srv.URL + path
		head := strings.ReplaceAll(`{"client_id":"$ID","redirect_uris":[],"pad":"`, "$ID", id)
		return c.json(path, head+strings.Repeat("x", size-len(head)-2)+`"}`)
	}
	if _, err := r.Resolve(context.Background(), sized("/max.json", cimdMaxBytes)); err != nil {
		t.Errorf("document of exactly %d bytes: %v", cimdMaxBytes, err)
	}
	if _, err := r.Resolve(context.Background(), sized("/over.json", cimdMaxBytes+1)); !errors.Is(err, ErrInvalidClient) {
		t.Errorf("document of %d bytes: %v", cimdMaxBytes+1, err)
	}
}

// A metadata URL uses port 443, written or not, and is at most maxClientIDLen bytes
// long; every other port is refused.
func TestMetadataURLPortAndLength(t *testing.T) {
	r := NewCIMDResolver(nil)
	long := func(n int) string {
		base := "https://example.org/"
		return base + strings.Repeat("c", n-len(base))
	}
	for id, ok := range map[string]bool{
		"https://example.org/c":      true,
		"https://example.org:443/c":  true,
		"https://example.org:8443/c": false,
		"https://example.org:80/c":   false,
		long(maxClientIDLen):         true,
		long(maxClientIDLen + 1):     false,
	} {
		if _, got := r.metadataURL(id); got != ok {
			t.Errorf("metadataURL(%q) = %v, want %v", id, got, ok)
		}
	}
}
