// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"crypto/ecdsa"
	"crypto/elliptic"
	"crypto/rand"
	"crypto/tls"
	"crypto/x509"
	"crypto/x509/pkix"
	"encoding/pem"
	"errors"
	"io"
	"log/slog"
	"math/big"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/hass"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/internal/tlscert"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// selfSigned writes a certificate for 127.0.0.1 and hm.example.org and its key into dir.
func selfSigned(t *testing.T, dir string) (certFile, keyFile string) {
	t.Helper()
	key, err := ecdsa.GenerateKey(elliptic.P256(), rand.Reader)
	if err != nil {
		t.Fatal(err)
	}
	tmpl := &x509.Certificate{SerialNumber: big.NewInt(1), Subject: pkix.Name{CommonName: "home-mandate test"},
		NotBefore: time.Now().Add(-time.Hour), NotAfter: time.Now().Add(time.Hour),
		IPAddresses: []net.IP{net.ParseIP("127.0.0.1")}, DNSNames: []string{"hm.example.org"}}
	der, err := x509.CreateCertificate(rand.Reader, tmpl, tmpl, &key.PublicKey, key)
	if err != nil {
		t.Fatal(err)
	}
	keyDER, err := x509.MarshalPKCS8PrivateKey(key)
	if err != nil {
		t.Fatal(err)
	}
	certFile, keyFile = filepath.Join(dir, "cert.pem"), filepath.Join(dir, "key.pem")
	if err := os.WriteFile(certFile, pem.EncodeToMemory(&pem.Block{Type: "CERTIFICATE", Bytes: der}), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(keyFile, pem.EncodeToMemory(&pem.Block{Type: "PRIVATE KEY", Bytes: keyDER}), 0o600); err != nil {
		t.Fatal(err)
	}
	return certFile, keyFile
}

func TestListenWithTLSAcceptsOnlyTLS13(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir())
	srv := &http.Server{Handler: http.NotFoundHandler()}
	ln, _, err := listen(config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile}, srv, time.Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()

	for _, tc := range []struct {
		name    string
		version uint16
		ok      bool
	}{{"TLS 1.3", tls.VersionTLS13, true}, {"TLS 1.2", tls.VersionTLS12, false}} {
		// Self-signed test certificate: verification is not what this test is about.
		conn, err := tls.Dial("tcp", ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, MinVersion: tc.version, MaxVersion: tc.version})
		if err == nil {
			// The server completes the handshake lazily; a read forces it.
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
			err = conn.Handshake()
			conn.Close()
		}
		if (err == nil) != tc.ok {
			t.Errorf("%s: handshake error %v, want ok=%v", tc.name, err, tc.ok)
		}
	}
}

func TestListenRefusesABrokenCertificate(t *testing.T) {
	dir := t.TempDir()
	missing := config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: filepath.Join(dir, "none.pem"), TLSKey: filepath.Join(dir, "none.key")}
	if _, _, err := listen(missing, &http.Server{}, time.Now, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("listen with a missing certificate succeeded in container mode")
	}
	broken := filepath.Join(dir, "broken.pem")
	_ = os.WriteFile(broken, []byte("not a certificate"), 0o600)
	if _, _, err := listen(config.Config{Mode: config.ModeApp, MCPAddr: "127.0.0.1:0", TLSCert: broken, TLSKey: broken}, &http.Server{}, time.Now, slog.New(slog.DiscardHandler)); err == nil {
		t.Error("listen with a broken certificate succeeded")
	}
}

func TestListenWithoutCertificateInAppModeFallsBackToLoopback(t *testing.T) {
	dir := t.TempDir()
	cfg := config.Config{Mode: config.ModeApp, MCPAddr: ":0", TLSCert: filepath.Join(dir, "fullchain.pem"), TLSKey: filepath.Join(dir, "privkey.pem")}
	ln, certs, err := listen(cfg, &http.Server{}, time.Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Skipf("port 8765 not available: %v", err)
	}
	defer ln.Close()
	if certs != nil {
		t.Error("a certificate loader without a certificate")
	}
	if host, _, _ := net.SplitHostPort(ln.Addr().String()); host != "127.0.0.1" {
		t.Errorf("listening on %s, want loopback", ln.Addr())
	}
}

// handshake connects with the given TLS settings and returns the connection state.
func handshake(addr string, c *tls.Config) (tls.ConnectionState, error) {
	conn, err := tls.Dial("tcp", addr, c)
	if err != nil {
		return tls.ConnectionState{}, err
	}
	defer conn.Close()
	return conn.ConnectionState(), nil
}

func TestListenNegotiatesTheHybridPostQuantumKeyExchange(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir())
	srv := &http.Server{Handler: http.NotFoundHandler()}
	ln, _, err := listen(config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile}, srv, time.Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	state, err := handshake(ln.Addr().String(), &tls.Config{InsecureSkipVerify: true, CurvePreferences: []tls.CurveID{tls.X25519MLKEM768, tls.X25519}})
	if err != nil {
		t.Fatal(err)
	}
	if state.CurveID != tls.X25519MLKEM768 {
		t.Errorf("key exchange %v, want X25519MLKEM768", state.CurveID)
	}
}

func TestListenAnswersNoPlaintext(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir())
	srv := &http.Server{Handler: http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "secret") })}
	ln, _, err := listen(config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile}, srv, time.Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	conn, err := net.Dial("tcp", ln.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	defer conn.Close()
	_, _ = io.WriteString(conn, "GET / HTTP/1.1\r\nHost: 127.0.0.1\r\n\r\n")
	_ = conn.SetReadDeadline(time.Now().Add(2 * time.Second))
	answer, _ := io.ReadAll(conn)
	if strings.Contains(string(answer), "secret") || strings.HasPrefix(string(answer), "HTTP/1.1 200") {
		t.Errorf("plaintext answer: %q", answer)
	}
}

func TestListenRefusesACertificateForAnotherHost(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir()) // valid for 127.0.0.1 and hm.example.org
	cfg := config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile, PublicURL: "https://other.example.org:8765"}
	if _, _, err := listen(cfg, &http.Server{}, time.Now, slog.New(slog.DiscardHandler)); !errors.Is(err, tlscert.ErrHostNotCovered) {
		t.Errorf("err = %v, want ErrHostNotCovered", err)
	}
	cfg.PublicURL = "https://127.0.0.1:8765"
	ln, certs, err := listen(cfg, &http.Server{}, time.Now, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	ln.Close()
	if st := (&gateway{certs: certs}).tlsStatus(); !st.Present || st.ValidUntil.IsZero() || st.RenewalFailed {
		t.Errorf("status = %+v", st)
	}
}

func TestListenTakesARenewedCertificateOver(t *testing.T) {
	dir := t.TempDir()
	certFile, keyFile := selfSigned(t, dir)
	srv := &http.Server{Handler: http.NotFoundHandler()}
	// The loader looks at the files at most once a minute: its clock runs ahead once set.
	var ahead atomic.Bool
	clock := func() time.Time {
		if ahead.Load() {
			return time.Now().Add(tlscert.CheckInterval)
		}
		return time.Now()
	}
	ln, _, err := listen(config.Config{Mode: config.ModeContainer, MCPAddr: "127.0.0.1:0", TLSCert: certFile, TLSKey: keyFile}, srv, clock, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	go func() { _ = srv.Serve(ln) }()
	defer srv.Close()
	insecure := &tls.Config{InsecureSkipVerify: true}
	before, err := handshake(ln.Addr().String(), insecure)
	if err != nil {
		t.Fatal(err)
	}
	renewed := t.TempDir()
	newCert, newKey := selfSigned(t, renewed)
	for src, dst := range map[string]string{newCert: certFile, newKey: keyFile} {
		data, err := os.ReadFile(src)
		if err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			t.Fatal(err)
		}
		_ = os.Chtimes(dst, time.Now().Add(time.Second), time.Now().Add(time.Second))
	}
	ahead.Store(true)
	after, err := handshake(ln.Addr().String(), insecure)
	if err != nil {
		t.Fatal(err)
	}
	if before.PeerCertificates[0].Equal(after.PeerCertificates[0]) {
		t.Error("the listener still serves the previous certificate")
	}
}

func TestWithOAuth(t *testing.T) {
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	mcpHandler := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusTeapot) })
	ui := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	logger := slog.New(slog.DiscardHandler)

	// Without a public URL, only the MCP endpoint is served.
	as, h, err := withOAuth(s, homeAssistantSignIn(t, s.cfg), mcpHandler, ui, "", dpop.NewVerifier(time.Now), nil, logger)
	if err != nil || as != nil {
		t.Fatal(as, err)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/.well-known/oauth-authorization-server", nil))
	if rec.Code != http.StatusTeapot {
		t.Errorf("OAuth off: %d", rec.Code)
	}

	s.cfg = config.Config{PublicURL: "https://hm.example.org", HABrowserURL: "https://ha.example.org",
		HAHTTPURL: "https://ha.example.org", HAURL: "wss://ha.example.org/api/websocket"}
	as, h, err = withOAuth(s, homeAssistantSignIn(t, s.cfg), mcpHandler, ui, "https://hm.example.org/mcp", dpop.NewVerifier(time.Now), nil, logger)
	if err != nil || as == nil {
		t.Fatal(as, err)
	}
	for path, want := range map[string]int{"/.well-known/oauth-authorization-server": http.StatusOK, "/mcp": http.StatusTeapot,
		"/ui": http.StatusAccepted, "/ui/": http.StatusAccepted, "/ui/api/session": http.StatusAccepted, "/uix": http.StatusNotFound} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d", path, rec.Code)
		}
	}

	s.cfg.HAHTTPURL = "http://ha.example.org" // plaintext on the LAN
	if _, _, err := withOAuth(s, homeAssistantSignIn(t, s.cfg), mcpHandler, ui, "https://hm.example.org/mcp", dpop.NewVerifier(time.Now), nil, logger); err == nil {
		t.Error("plaintext Home Assistant accepted")
	}

	// In app mode Home Assistant is reached in plaintext on the Supervisor's network.
	options := `{"approval_timeout_seconds":120,"public_url":"https://hm.example.org","ha_browser_url":"https://ha.example.org"}`
	s.cfg, err = config.Load(config.Env{Getenv: func(k string) string { return map[string]string{"SUPERVISOR_TOKEN": "s"}[k] },
		ReadFile: func(string) ([]byte, error) { return []byte(options), nil }})
	if err != nil {
		t.Fatal(err)
	}
	if as, _, err := withOAuth(s, homeAssistantSignIn(t, s.cfg), mcpHandler, ui, "https://hm.example.org/mcp", dpop.NewVerifier(time.Now), nil, logger); err != nil || as == nil {
		t.Errorf("app mode with public_url: %v", err)
	}
}

// The retention waits while the clock lies behind the newest entry: a warning, no
// deletion, the next run tries again.
func TestRetentionWaitsForTheClock(t *testing.T) {
	c := newCLI(t)
	c.register("A")
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	s.log.SetClock(func() time.Time { return time.Now().Add(-time.Hour) })
	expireLog(context.Background(), s.log, logger)
	if !strings.Contains(out.String(), `"level":"WARN","msg":"audit log retention postponed: the clock lies behind the newest entry"`) {
		t.Errorf("log = %s", out.String())
	}
	out.Reset()
	s.log.SetClock(time.Now)
	expireLog(context.Background(), s.log, logger)
	if out.Len() != 0 {
		t.Errorf("nothing old, nothing logged: %s", out.String())
	}
}

func TestPublicHostNeverTurnsTheCheckOff(t *testing.T) {
	if host, err := publicHost(""); host != "" || err != nil {
		t.Errorf("no public URL: %q, %v", host, err)
	}
	if host, err := publicHost("https://hm.example.org:8765"); host != "hm.example.org" || err != nil {
		t.Errorf("host = %q, %v", host, err)
	}
	for _, bad := range []string{"://broken", "https://", "%zz"} {
		if _, err := publicHost(bad); err == nil {
			t.Errorf("%q: no error", bad)
		}
	}
}

func TestDirectModeNeedsContainerModeTLSAndHTTPS(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir())
	certs, err := tlscert.New(tlscert.Config{CertFile: certFile, KeyFile: keyFile})
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		name  string
		cfg   config.Config
		certs *tlscert.Loader
		want  bool
	}{
		{"container, certificate, https", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org:8765"}, certs, true},
		{"no certificate", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org:8765"}, nil, false},
		{"plaintext public URL", config.Config{Mode: config.ModeContainer, PublicURL: "http://localhost:8765"}, certs, false},
		{"no public URL", config.Config{Mode: config.ModeContainer}, certs, false},
		{"app mode: Ingress", config.Config{Mode: config.ModeApp, PublicURL: "https://hm.example.org:8765"}, certs, false},
		{"behind a proxy, no certificate", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org",
			Proxy: netip.MustParseAddr("192.0.2.10")}, nil, true},
		{"app mode behind a proxy", config.Config{Mode: config.ModeApp, PublicURL: "https://hm.example.org",
			Proxy: netip.MustParseAddr("192.0.2.10")}, nil, false},
	} {
		if got := directMode(tc.cfg, tc.certs); got != tc.want {
			t.Errorf("%s: %v, want %v", tc.name, got, tc.want)
		}
	}
	g := &gateway{}
	rec := httptest.NewRecorder()
	g.serveDirect(rec, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if rec.Code != http.StatusNotFound {
		t.Errorf("direct mode off: %d", rec.Code)
	}
	h := http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { w.WriteHeader(http.StatusAccepted) })
	g.direct = h
	rec = httptest.NewRecorder()
	g.serveDirect(rec, httptest.NewRequest(http.MethodGet, "/ui/", nil))
	if rec.Code != http.StatusAccepted {
		t.Errorf("direct mode on: %d", rec.Code)
	}
}

// The UI has an address of its own only in direct mode (issue #48): a public URL alone
// is not enough, /ui/ would answer 404. The approval hint links to it.
func TestUIAddressOnlyInDirectMode(t *testing.T) {
	direct := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name   string
		cfg    config.Config
		direct http.Handler
		want   string
	}{
		{"app mode", config.Config{Mode: config.ModeApp, PublicURL: "https://hm.example.org"}, nil, ""},
		{"container, direct mode", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org:8765"}, direct,
			"https://hm.example.org:8765/ui/"},
		{"container, public URL without direct mode", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org"}, nil, ""},
		{"container, no public URL", config.Config{Mode: config.ModeContainer}, nil, ""},
	} {
		g := &gateway{state: &state{cfg: tc.cfg}, direct: tc.direct}
		if got := g.uiAddress(); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

// Issues #49 and #53: a tap on a request's notification and the bell open its page: in
// direct mode through its link, in the app in the panel with the route tail, or nothing.
func TestTapTarget(t *testing.T) {
	direct := http.HandlerFunc(func(http.ResponseWriter, *http.Request) {})
	for _, tc := range []struct {
		name   string
		cfg    config.Config
		direct http.Handler
		slug   string
		want   string
	}{
		{"app", config.Config{Mode: config.ModeApp}, nil, "a0d7b954_home_mandate", "/app/a0d7b954_home_mandate/requests/0123456789abcdef0123456789abcdef"},
		{"app, slug unknown", config.Config{Mode: config.ModeApp}, nil, "", ""},
		{"container, direct mode", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org"}, direct, "",
			"https://hm.example.org/ui/requests/0123456789abcdef0123456789abcdef"},
		{"container without direct mode", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org"}, nil, "", ""},
	} {
		g := &gateway{state: &state{cfg: tc.cfg}, direct: tc.direct, page: hass.Panel(tc.slug)}
		if got := g.requestAddress("0123456789abcdef0123456789abcdef"); got != tc.want {
			t.Errorf("%s: %q, want %q", tc.name, got, tc.want)
		}
	}
}

func TestLookUpSlug(t *testing.T) {
	saved := appSlug
	t.Cleanup(func() { appSlug = saved })
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "local_home_mandate", nil
	}
	if got := lookUpSlug(t.Context(), config.Config{}, slog.New(slog.DiscardHandler)); got != "local_home_mandate" {
		t.Errorf("slug = %q", got)
	}
	appSlug = func(context.Context, string, platform.Secret, hass.Plaintext) (string, error) {
		return "", errors.New("refused")
	}
	if got := lookUpSlug(t.Context(), config.Config{}, slog.New(slog.DiscardHandler)); got != "" {
		t.Errorf("slug after a refusal = %q", got)
	}
}

// A tool call waits at most the agent's wait for an approval, plus the grace for an
// execution after an answer within it (issue #27); the write timeout covers that and a
// margin, whatever the approval timeout.
func TestWriteTimeoutCoversTheApprovalWait(t *testing.T) {
	for wait, want := range map[time.Duration]time.Duration{45 * time.Second: 85 * time.Second, 55 * time.Second: 95 * time.Second,
		5 * time.Second: time.Minute} {
		if got := writeTimeout(wait); got != want {
			t.Errorf("writeTimeout(%v) = %v, want %v", wait, got, want)
		}
	}
}

// The gateway that serve starts serves the authorization server next to /mcp; checked on
// newGateway itself, not only on withOAuth.
func TestNewGatewayServesOAuth(t *testing.T) {
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	s.cfg = config.Config{Mode: config.ModeContainer, HAURL: "ws://localhost:1/api/websocket", HAToken: "t",
		MCPAddr: "127.0.0.1:0", PublicURL: "http://localhost:8765", HABrowserURL: "http://localhost:1",
		HAHTTPURL: "http://localhost:1", ApprovalTimeout: 2 * time.Minute, ApprovalWait: 45 * time.Second}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	g, err := newGatewayForHomeAssistant(ctx, s, slog.New(slog.DiscardHandler))
	if err != nil {
		t.Fatal(err)
	}
	defer g.listener.Close()
	for path, want := range map[string]int{"/.well-known/oauth-authorization-server": http.StatusOK, "/mcp": http.StatusUnauthorized} {
		rec := httptest.NewRecorder()
		g.server.Handler.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, path, nil))
		if rec.Code != want {
			t.Errorf("%s: %d, want %d", path, rec.Code, want)
		}
	}
	if g.server.WriteTimeout != 85*time.Second {
		t.Errorf("write timeout %v", g.server.WriteTimeout)
	}
}

// A restart must not hand an agent a fresh rate limit (SPEC-v0 section 11.2).
func TestRestoredLimiterCountsTheLastHour(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := audit.New(st.DB(), "household:t")
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	log.SetClock(func() time.Time { return now.Add(-10 * time.Minute) })
	for range 2 {
		if _, err := log.Append(ctx, audit.Entry{Event: audit.EventDecision, Agent: &audit.Agent{ClientID: "hm-client:a"},
			Request:    &audit.Request{Time: now, Resource: audit.Resource{EntityID: "light.x"}, Action: "turn_on"},
			Evaluation: &audit.Evaluation{Decision: "deny", Reason: "no_match"},
			Result:     &audit.Result{Status: audit.StatusDenied, DeniedBy: audit.DeniedByMandate}}); err != nil {
			t.Fatal(err)
		}
	}
	logger := slog.New(slog.NewTextHandler(io.Discard, nil))
	limiter := restoredLimiter(ctx, log, func() time.Time { return now }, logger)
	a := pdp.RateKey("hm-client:a", "")
	if !limiter.Allow(a, 3) {
		t.Error("third request within the hour denied")
	}
	if limiter.Allow(a, 3) {
		t.Error("fourth request within the hour allowed after a restart")
	}
	if !limiter.Allow(pdp.RateKey("hm-client:b", ""), 1) {
		t.Error("another agent is affected")
	}
	// A log that cannot be read leaves the limiter empty instead of failing the start.
	_ = st.Close()
	if !restoredLimiter(ctx, log, func() time.Time { return now }, logger).Allow("hm-client:a", 1) {
		t.Error("limiter unusable after a failed restore")
	}
}

// The restore keeps as many requests as the highest limit a mandate can set, so that a
// restart cannot raise a limit of up to 1000 an hour by dropping requests it counted.
func TestRestoredLimiterKeepsTheHighestLimit(t *testing.T) {
	ctx := context.Background()
	st, err := store.Open(ctx, filepath.Join(t.TempDir(), "hm.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = st.Close() })
	log := audit.New(st.DB(), "household:t")
	now := time.Date(2026, 10, 12, 12, 0, 0, 0, time.UTC)
	log.SetClock(func() time.Time { return now.Add(-10 * time.Minute) })
	rule := "r-lights"
	for range maxActionsPerHour {
		if _, err := log.Append(ctx, audit.Entry{Event: audit.EventDecision, Agent: &audit.Agent{ClientID: "hm-client:a"},
			Mandate: &audit.Mandate{ID: "m-lights", Digest: "sha256:" + strings.Repeat("a", 64)},
			Request: &audit.Request{Time: now.Add(-10 * time.Minute), Timezone: "Europe/Berlin",
				Resource: audit.Resource{EntityID: "light.x", Category: "light"}, Action: "turn_on"},
			Evaluation: &audit.Evaluation{Decision: "allow", Reason: "rule", RuleID: &rule},
			Result:     &audit.Result{Status: audit.StatusExecuted}}); err != nil {
			t.Fatal(err)
		}
	}
	limiter := restoredLimiter(ctx, log, func() time.Time { return now }, slog.New(slog.NewTextHandler(io.Discard, nil)))
	if limiter.Allow(pdp.RateKey("hm-client:a", "m-lights"), maxActionsPerHour) {
		t.Errorf("request %d within the hour allowed after a restart", maxActionsPerHour+1)
	}
}

// In app mode with a public URL, the addresses of Home Assistant for signing humans in come
// from the Supervisor: port and TLS are settings of the household. With TLS, the
// certificate is checked against the name the browser uses.
func TestAppHomeAssistantFromTheSupervisor(t *testing.T) {
	app := config.Config{Mode: config.ModeApp, HAToken: "sup", PublicURL: "https://hm.example.org:8765",
		HABrowserURL: "https://ha.example.org:8123", HAHTTPURL: "http://homeassistant:8123", HAUserURL: "ws://homeassistant:8123/api/websocket"}
	for _, tc := range []struct {
		name               string
		cfg                config.Config
		port               int
		tls                bool
		infoErr            error
		http, user, server string
		ok, asked          bool
	}{
		{"plaintext on another port", app, 80, false, nil, "http://homeassistant:80", "ws://homeassistant:80/api/websocket", "", true, true},
		{"own certificate", app, 8123, true, nil, "https://homeassistant:8123", "wss://homeassistant:8123/api/websocket", "ha.example.org", true, true},
		{"supervisor fails", app, 0, false, errors.New("refused"), "", "", "", false, true},
		{"no public URL: OAuth off", config.Config{Mode: config.ModeApp}, 0, false, nil, "", "", "", true, false},
		{"container mode", config.Config{Mode: config.ModeContainer, PublicURL: "https://hm.example.org", HAHTTPURL: "https://ha.example.org"},
			0, false, nil, "https://ha.example.org", "", "", true, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			asked := false
			info := func(_ context.Context, supervisor string, token platform.Secret, _ hass.Plaintext) (int, bool, error) {
				asked = true
				if supervisor != "http://supervisor" || token != "sup" {
					t.Errorf("asked %q with %q", supervisor, token)
				}
				return tc.port, tc.tls, tc.infoErr
			}
			got, err := appHomeAssistant(t.Context(), tc.cfg, info)
			if (err == nil) != tc.ok || asked != tc.asked {
				t.Fatalf("err %v, asked %v", err, asked)
			}
			if tc.ok && (got.HAHTTPURL != tc.http || got.HAUserURL != tc.user || got.HAServerName != tc.server) {
				t.Errorf("http %q, user %q, server name %q", got.HAHTTPURL, got.HAUserURL, got.HAServerName)
			}
		})
	}
}

// After the log retention, the retention removes revoked agents no entry refers to any
// more, as the system, and logs what it did (needs a specification with agent.removed,
// v0.1.0-alpha.3).
func TestRetentionRemovesRevokedAgents(t *testing.T) {
	c := newCLI(t)
	clientID := c.register("A")
	c.mustRun("", "agent", "revoke", clientID)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	expireRemovals(context.Background(), s, logger)
	if out.Len() != 0 {
		t.Errorf("entries refer to the agent, nothing removed: %s", out.String())
	}
	if _, err := s.log.Append(context.Background(), audit.Entry{Event: audit.EventEmergencyStopReleased, Actor: &localAdmin}); err != nil {
		t.Fatal(err)
	}
	if _, err := s.log.Truncate(context.Background(), time.Now().Add(time.Hour), audit.Actor{Kind: audit.ActorSystem, ID: "retention"}); err != nil {
		t.Fatal(err)
	}
	expireRemovals(context.Background(), s, logger)
	if !strings.Contains(out.String(), `"msg":"revoked agents and mandates removed","agents":1,"mandates":0`) {
		t.Errorf("log = %s", out.String())
	}
	if a, err := s.agents.Get(context.Background(), clientID); err != nil || a.RemovedBy != "retention" {
		t.Errorf("agent = %+v, %v", a, err)
	}
	_ = s.store.Close()
	expireRemovals(context.Background(), s, logger)
	if !strings.Contains(out.String(), `"level":"ERROR","msg":"removing revoked agents and mandates failed"`) {
		t.Errorf("log = %s", out.String())
	}
}

// The retention deletes the idempotency keys of direct actions a day old, and logs a
// failure.
func TestRetentionExpiresIdempotencyKeys(t *testing.T) {
	c := newCLI(t)
	s, err := openStore(context.Background(), c.envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	defer s.store.Close()
	ctx, now := context.Background(), time.Now()
	keys := intent.New(s.store.DB(), nil)
	for key, at := range map[string]time.Time{"old-key-1": now.Add(-intent.KeyTTL), "new-key-1": now.Add(-time.Hour)} {
		if err := keys.Claim(ctx, "hm-client:a", key, "light.kitchen", "sha256:1", at); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	logger := slog.New(slog.NewJSONHandler(&out, nil))
	expireKeys(ctx, keys, now, logger)
	var left []string
	rows, err := s.store.DB().Query(`SELECT idempotency_key FROM direct_keys`)
	if err != nil {
		t.Fatal(err)
	}
	for rows.Next() {
		var k string
		_ = rows.Scan(&k)
		left = append(left, k)
	}
	_ = rows.Close()
	if len(left) != 1 || left[0] != "new-key-1" || out.Len() != 0 {
		t.Errorf("keys left = %v, log = %s", left, out.String())
	}
	_ = s.store.Close()
	expireKeys(ctx, keys, now, logger)
	if !strings.Contains(out.String(), `"level":"ERROR","msg":"deleting expired idempotency keys failed"`) {
		t.Errorf("log = %s", out.String())
	}
}

// The daily purge keeps an expired access token as long as a request made with it may
// still be answered (approval timeout plus a margin), so the check after a late
// confirmation finds it (issue #27).
func TestTokenPurgeKeepsTokensOfOpenRequests(t *testing.T) {
	now := time.Date(2026, 10, 10, 12, 0, 0, 0, time.UTC)
	if got := tokenPurgeCutoff(now, 10*time.Minute); got != now.Add(-10*time.Minute-tokenKeepMargin) {
		t.Errorf("cutoff = %v", got)
	}
	if tokenKeepMargin < 10*time.Minute {
		t.Errorf("margin %v", tokenKeepMargin)
	}
}

func TestArchiveIsPrivateAndNeverOverwritten(t *testing.T) {
	dir := t.TempDir()
	at := time.Date(2026, 10, 21, 12, 0, 0, 0, time.UTC)
	w, name, err := newArchive(dir, at)
	if err != nil || filepath.Base(name) != "audit-archive-20261021T120000Z.jsonl" {
		t.Fatal(err)
	}
	if _, err := io.WriteString(w, "{}\n"); err != nil {
		t.Fatal(err)
	}
	if err := w.Close(); err != nil {
		t.Fatal(err)
	}
	info, err := os.Stat(filepath.Join(dir, "audit-archive-20261021T120000Z.jsonl"))
	if err != nil || info.Mode().Perm() != 0o600 || info.Size() != 3 {
		t.Fatalf("archive: %v, %v", info, err)
	}
	if _, _, err := newArchive(dir, at); err == nil {
		t.Error("an archive was overwritten")
	}
}
