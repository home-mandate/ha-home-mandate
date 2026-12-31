// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"crypto/tls"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/api"
	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/dpop"
	"github.com/home-mandate/ha-home-mandate/internal/mcp"
	"github.com/home-mandate/ha-home-mandate/internal/oauth"
	"github.com/home-mandate/ha-home-mandate/internal/tlscert"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// listenIngress opens the listener of the UI: always in app mode (:8099), in container
// mode only with HM_INGRESS_ADDR (decision U3). Whatever the address, the API serves only
// the Supervisor (172.30.32.2). It has no write timeout: the event stream stays open;
// every API request has its own time limit.
func (g *gateway) listenIngress() error {
	addr := g.state.cfg.IngressAddr
	if addr == "" {
		return nil
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return fmt.Errorf("ingress listener: %w", err)
	}
	g.ingressL = ln
	g.ingress = &http.Server{Handler: g.api.Handler(), ReadHeaderTimeout: 10 * time.Second, ReadTimeout: 30 * time.Second,
		IdleTimeout: 120 * time.Second, MaxHeaderBytes: 16 << 10, ErrorLog: slog.NewLogLogger(g.logger.Handler(), slog.LevelWarn)}
	g.logger.Info("UI listening for Ingress", "addr", ln.Addr().String())
	return nil
}

// tlsStatus reports the MCP endpoint's certificate for the UI, and whether TLS ends at
// the reverse proxy in front.
func (g *gateway) tlsStatus() api.TLSStatus {
	if g.certs == nil {
		return api.TLSStatus{Proxy: g.proxied}
	}
	until, err := g.certs.Status()
	return api.TLSStatus{Present: true, ValidUntil: until, RenewalFailed: err != nil, Proxy: g.proxied}
}

// directMode tells whether the UI is served on the MCP listener with Home-Mandate's own
// sign-in (ARCHITECTURE section 12): in container mode with TLS, of its own or ended by
// the reverse proxy (HM_PROXY), and an https public URL, which secure cookies and
// Sec-Fetch-Site need.
func directMode(cfg config.Config, certs *tlscert.Loader) bool {
	return cfg.Mode == config.ModeContainer && (certs != nil || cfg.Proxy.IsValid()) && strings.HasPrefix(cfg.PublicURL, "https://")
}

// uiAddress is where the UI can be opened in a browser outside Home Assistant: the public
// URL with the UI's path in direct mode, "" otherwise. The app's UI opens in Home
// Assistant's sidebar, and without direct mode /ui/ does not exist, whatever the public
// URL. Read only after newGateway set direct, like serveDirect.
func (g *gateway) uiAddress() string {
	if g.direct == nil {
		return ""
	}
	return g.state.cfg.PublicURL + api.DirectPrefix + "/"
}

// requestAddress is the link of the request id's page (issue #53), for the tap on its
// notification and the bell: in direct mode the
// link that keeps the request through the sign-in; in the app the panel with the route
// tail requests/<id>, which Home Assistant's frontend hands the UI (web/src/lib/app/
// panel.ts); "" otherwise.
func (g *gateway) requestAddress(id string) string {
	if g.direct != nil {
		return g.state.cfg.PublicURL + api.DirectRequestPath + id
	}
	return g.inside(panelRequestPath + id)
}

// inside is the link of the page path of the UI inside the platform's own interface, ""
// without one.
func (g *gateway) inside(path string) string {
	if g.page == nil {
		return ""
	}
	link := g.page(path)
	if !platform.ValidLink(link) {
		return ""
	}
	return link
}

// panelRequestPath is the route tail of a request's page in the app's panel.
const panelRequestPath = "/requests/"

// serveDirect serves direct mode once the API exists; 404 while it is off.
func (g *gateway) serveDirect(w http.ResponseWriter, r *http.Request) {
	if g.direct != nil {
		g.direct.ServeHTTP(w, r)
		return
	}
	http.NotFound(w, r)
}

// withOAuth adds the authorization server next to the MCP endpoint when a public URL is
// configured and people can sign in with the platform (signIns); else OAuth is off, every
// token is refused and nobody can pair. The
// UI of direct mode is served under /ui/ next to them.
func withOAuth(s *state, signIns func(callback string) (platform.SignIn, error), mcpHandler, ui http.Handler, resource string, proofs *dpop.Verifier, admins oauth.Admins, logger *slog.Logger) (*oauth.Server, http.Handler, error) {
	if s.cfg.PublicURL == "" {
		logger.Warn("no public URL configured: OAuth is off, agents cannot be admitted")
		return nil, mcpHandler, nil
	}
	if signIns == nil {
		logger.Warn("the platform has no sign-in for people: OAuth is off, agents cannot be admitted")
		return nil, mcpHandler, nil
	}
	signIn, err := signIns(oauth.CallbackPath)
	if err != nil {
		return nil, nil, err
	}
	as := oauth.New(oauth.Config{PublicURL: s.cfg.PublicURL, Resource: resource, SignIn: signIn, Admins: admins, Persons: s.persons,
		Clients: oauth.NewCIMDResolver(nil), Admission: s.admission, Tokens: s.agents, Audit: s.log, Logger: logger,
		DPoPMode: s.cfg.DPoP, DPoP: proofs})
	mux := http.NewServeMux()
	mux.Handle(mcp.Path, mcpHandler)
	mux.Handle(api.DirectPrefix, ui)
	mux.Handle(api.DirectPrefix+"/", ui)
	mux.Handle("/", as.Handler())
	return as, mux, nil
}

// listen opens the MCP listener: TLS 1.3 when a certificate is configured, plaintext to
// the reverse proxy alone with HM_PROXY, otherwise loopback only (decision 1). In app
// mode a missing certificate falls back to loopback. The certificate must cover the host
// of the public URL; renewed files are taken over without a restart.
func listen(cfg config.Config, srv *http.Server, now func() time.Time, logger *slog.Logger) (net.Listener, *tlscert.Loader, error) {
	addr := cfg.MCPAddr
	var certs *tlscert.Loader
	if cfg.TLSCert != "" {
		host, err := publicHost(cfg.PublicURL)
		if err != nil {
			return nil, nil, err
		}
		loader, err := tlscert.New(tlscert.Config{CertFile: cfg.TLSCert, KeyFile: cfg.TLSKey, Host: host, Now: now, Logger: logger})
		switch {
		case err == nil:
			certs = loader
			srv.TLSConfig = &tls.Config{MinVersion: tls.VersionTLS13, GetCertificate: loader.GetCertificate}
		case cfg.Mode == config.ModeApp && errors.Is(err, fs.ErrNotExist):
			logger.Warn("no TLS certificate in /ssl, MCP endpoint only on localhost")
			addr = net.JoinHostPort("127.0.0.1", "8765")
		default:
			return nil, nil, fmt.Errorf("load TLS certificate: %w", err)
		}
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return nil, nil, err
	}
	if srv.TLSConfig != nil {
		ln = tls.NewListener(ln, srv.TLSConfig)
	}
	attrs := []any{"addr", ln.Addr().String(), "tls", srv.TLSConfig != nil, "path", mcp.Path}
	if cfg.Proxy.IsValid() {
		attrs = append(attrs, "proxy", cfg.Proxy)
	}
	logger.Info("MCP endpoint listening", attrs...)
	return ln, certs, nil
}

// publicHost is the host of the public URL, empty without one; the certificate must
// cover it. A URL that cannot be read never turns the check off.
func publicHost(publicURL string) (string, error) {
	if publicURL == "" {
		return "", nil
	}
	u, err := url.Parse(publicURL)
	if err != nil || u.Hostname() == "" {
		return "", fmt.Errorf("public URL %q has no host", publicURL)
	}
	return u.Hostname(), nil
}

// writeTimeout lets a perform_action wait for an approval: the agent's wait, the grace
// for the execution after an answer within it (mcp.AnswerGrace) and a margin; longer
// approvals continue through approval_status.
func writeTimeout(wait time.Duration) time.Duration {
	return max(minWriteTimeout, wait+mcp.AnswerGrace+approvalSlack)
}
