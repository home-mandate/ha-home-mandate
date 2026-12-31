// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/api"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

const (
	ownerID      = "8f2b1c0d9e7a4b3c8f2b1c0d9e7a4b3c"
	leftoverBell = "hm_approval_00112233445566778899aabbccddeeff"
)

// uiAnswer asks the UI's listener of g through its proxy, for user if it is not "".
func uiAnswer(g *gateway, path, user string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = netip.AddrPortFrom(uiProxy, 1234).String()
	if user != "" {
		req.Header.Set(fake.FrontendHeader, user)
	}
	rec := httptest.NewRecorder()
	g.ingress.Handler.ServeHTTP(rec, req)
	return rec
}

// The gateway as serve starts it: connected to its platform, it takes the household's
// configuration, removes approval hints a crash left on the board, reports its state to
// the UI and serves the UI on its listener only to the platform's proxy.
func TestGatewayWithThePlatformAndTheUI(t *testing.T) {
	certFile, keyFile := selfSigned(t, t.TempDir())
	f := newFakePlatform(t, func(f *fakePlatform) {
		c := &f.state.cfg
		c.TLSCert, c.TLSKey, c.PublicURL, c.UIAddr = certFile, keyFile, "https://hm.example.org:8765", "127.0.0.1:0"
		f.board.Left = []string{leftoverBell}
		f.adapter.Offers.Frontend = fake.Frontend{}
	})
	f.connects()
	g := f.gateway
	waitUntil(t, func() bool { return len(f.board.Removed()) > 0 })
	st := g.status()
	if !st.HAConnected || st.HAVersion != berlin.Version || st.TimeZone != "Europe/Berlin" || st.Language != "de" || st.Country != "DE" ||
		st.Units["temperature"] != "°C" || st.ServiceUser != "hm" || st.HASince.IsZero() || g.householdLanguage() != "de" {
		t.Errorf("status = %+v", st)
	}
	if removed := f.board.Removed(); !slices.Equal(removed, []string{leftoverBell}) || len(f.board.Rung()) != 0 {
		t.Errorf("removed %v, rung %v, want the leftover removed only", removed, f.board.Rung())
	}

	// Over the network the UI's listener answers nobody but the proxy.
	resp, err := http.Get("http://" + g.ingressL.Addr().String() + "/api/session")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusForbidden {
		t.Errorf("from 127.0.0.1 = %d", resp.StatusCode)
	}
	// As the proxy: the API with the gateway's state.
	rec := uiAnswer(g, "/api/system", ownerID)
	var sys struct {
		Mode   string  `json:"mode"`
		MCPURL *string `json:"mcp_url"`
		HA     struct {
			Connected bool    `json:"connected"`
			UserName  *string `json:"user_name"`
		} `json:"ha"`
		TLS struct {
			Present    bool    `json:"present"`
			ValidUntil *string `json:"valid_until"`
		} `json:"tls"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &sys); err != nil || rec.Code != http.StatusOK {
		t.Fatalf("system = %d %s", rec.Code, rec.Body)
	}
	if sys.Mode != "container" || sys.MCPURL == nil || *sys.MCPURL != "https://hm.example.org:8765/mcp" || !sys.HA.Connected ||
		sys.HA.UserName == nil || *sys.HA.UserName != "Home-Mandate" || !sys.TLS.Present || sys.TLS.ValidUntil == nil {
		t.Errorf("system = %+v", sys)
	}
	// The UI itself (the embedded build or its placeholder).
	rec = uiAnswer(g, "/", "")
	if rec.Code != http.StatusOK || !strings.Contains(rec.Header().Get("Content-Security-Policy"), "default-src 'none'") {
		t.Errorf("UI = %d %v", rec.Code, rec.Header())
	}

	g.host.Status(platform.Status{})
	if g.status().HAConnected || g.householdTimeZone() != "" {
		t.Error("disconnect not recorded")
	}
}

func TestUIListenerNeedsAFreeAddress(t *testing.T) {
	busy := httptest.NewServer(http.NotFoundHandler())
	defer busy.Close()
	if _, err := bareGateway(t, Config{UIAddr: strings.TrimPrefix(busy.URL, "http://")}, wholeAdapter()); err == nil {
		t.Error("gateway started on a busy address of the UI")
	}
}

func TestTLSStatusWithoutCertificate(t *testing.T) {
	if st := (&gateway{}).tlsStatus(); st.Present || !st.ValidUntil.IsZero() || st.RenewalFailed || st.Proxy {
		t.Errorf("status = %+v", st)
	}
	if st := (&gateway{proxied: true}).tlsStatus(); st.Present || !st.Proxy {
		t.Errorf("behind a proxy: status = %+v", st)
	}
}

// startBehindProxy runs a gateway in container mode behind the reverse proxy at proxy,
// without a certificate of its own, until the test ends. Its people sign in at the
// platform, which sends them back to the callback the core gave.
func startBehindProxy(t *testing.T, proxy string) *gateway {
	t.Helper()
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.state.cfg.Proxy, f.state.cfg.UIAddr = netip.MustParseAddr(proxy), "127.0.0.1:0"
		f.adapter.Offers.Frontend = fake.Frontend{}
		f.adapter.Offers.SignIn = func(callback string) (platform.SignIn, error) { return signInAt{&fake.SignIn{}, callback}, nil }
	})
	f.connects()
	return f.gateway
}

// signInAt is a sign-in whose page names the callback it comes back to.
type signInAt struct {
	*fake.SignIn
	callback string
}

func (s signInAt) SignInURL(state string) string {
	return s.SignIn.SignInURL(state) + "&back=" + s.callback
}

// Behind a reverse proxy (HM_PROXY) the MCP listener speaks plaintext to the proxy only:
// the UI runs in direct mode without a certificate of its own, the UI shows the MCP
// address, and any other sender gets an empty 403.
func TestGatewayBehindAProxy(t *testing.T) {
	noRedirect := &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }}

	t.Run("served to the proxy", func(t *testing.T) {
		g := startBehindProxy(t, "127.0.0.1")
		if g.certs != nil || g.direct == nil {
			t.Fatalf("certificate %v, direct mode %v", g.certs, g.direct != nil)
		}
		base := "http://" + g.listener.Addr().String()
		resp, err := noRedirect.Get(base + "/ui/signin")
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if loc := resp.Header.Get("Location"); resp.StatusCode != http.StatusSeeOther || !strings.HasPrefix(loc, (&fake.SignIn{}).SignInURL("")) ||
			!strings.HasSuffix(loc, "&back="+api.DirectCallbackPath) {
			t.Errorf("sign-in = %d %q", resp.StatusCode, loc)
		}
		resp, err = http.Get(base + "/.well-known/oauth-authorization-server")
		if err != nil {
			t.Fatal(err)
		}
		var meta struct{ Issuer string }
		err = json.NewDecoder(resp.Body).Decode(&meta)
		resp.Body.Close()
		if err != nil || meta.Issuer != "https://hm.example.org" {
			t.Errorf("issuer %q, %v", meta.Issuer, err)
		}
		rec := uiAnswer(g, "/api/system", ownerID)
		var sys struct {
			MCPURL *string `json:"mcp_url"`
			TLS    struct {
				Present, Proxy bool
			} `json:"tls"`
		}
		if err := json.Unmarshal(rec.Body.Bytes(), &sys); err != nil || sys.MCPURL == nil || *sys.MCPURL != "https://hm.example.org/mcp" ||
			sys.TLS.Present || !sys.TLS.Proxy {
			t.Errorf("system = %d %s", rec.Code, rec.Body)
		}
	})

	// Issue #161: the proxy passes the public name on over loopback.
	t.Run("an agent through the proxy on the same host", func(t *testing.T) {
		g := startBehindProxy(t, "127.0.0.1")
		ctx := t.Context()
		a, err := g.state.agents.Register(ctx, "Proxy", localAdmin)
		if err != nil {
			t.Fatal(err)
		}
		tokens, err := g.state.agents.IssueTokens(ctx, a.ClientID, fakeResource)
		if err != nil {
			t.Fatal(err)
		}
		for host, want := range map[string]int{"hm.example.org": http.StatusOK, "evil.example": http.StatusForbidden} {
			req, _ := http.NewRequest(http.MethodPost, "http://"+g.listener.Addr().String()+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
			req.Host = host
			req.Header.Set("Authorization", "Bearer "+tokens.AccessToken)
			req.Header.Set("Content-Type", "application/json")
			req.Header.Set("Accept", "application/json, text/event-stream")
			resp, err := http.DefaultClient.Do(req)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != want {
				t.Errorf("Host %s = %d %q, want %d", host, resp.StatusCode, body, want)
			}
		}
	})

	t.Run("refused to anyone else", func(t *testing.T) {
		g := startBehindProxy(t, "192.0.2.10")
		for _, path := range []string{"/ui/signin", "/mcp", "/.well-known/oauth-authorization-server"} {
			resp, err := noRedirect.Get("http://" + g.listener.Addr().String() + path)
			if err != nil {
				t.Fatal(err)
			}
			body, _ := io.ReadAll(resp.Body)
			resp.Body.Close()
			if resp.StatusCode != http.StatusForbidden || len(body) != 0 {
				t.Errorf("%s from 127.0.0.1 with another proxy = %d %q", path, resp.StatusCode, body)
			}
		}
	})
}

// Announcements started by the platform's reports read the database; run returns only
// after they ended, so that nothing reads it once it is closed.
func TestRunWaitsForBackgroundAnnouncements(t *testing.T) {
	var finished atomic.Bool
	release := make(chan struct{})
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.before = func(g *gateway) {
			g.background.Go(func() {
				<-release
				finished.Store(true)
			})
		}
	})
	f.stop()
	select {
	case code := <-f.done:
		f.done <- code
		close(release)
		t.Fatal("run returned while an announcement was still running")
	case <-time.After(testwait.Never):
	}
	close(release)
	if f.ended(); !finished.Load() {
		t.Error("announcement did not finish")
	}
}
