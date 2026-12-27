// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"context"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	maxHACodeLen     = 512
	maxHAAnswerBytes = 64 << 10
	haRevokeTimeout  = 5 * time.Second
)

// ErrSignInFailed means the sign-in through Home Assistant did not yield a user. The
// cause is wrapped for the log; it never contains a token or code.
var ErrSignInFailed = errors.New("home assistant: sign-in failed")

// SignInConfig configures SignIn.
type SignInConfig struct {
	// PublicURL is Home-Mandate's origin; it is the client ID at Home Assistant and the
	// origin of the callback, so Home Assistant needs no access to Home-Mandate.
	PublicURL string
	// BrowserURL is Home Assistant as the human's browser reaches it.
	BrowserURL string
	// HTTPURL and WebSocketURL are Home Assistant as Home-Mandate reaches it.
	HTTPURL      string
	WebSocketURL string
	Roots        *x509.CertPool
	// Plaintext are the hosts reached without TLS, as for Home-Mandate's own connection.
	Plaintext Plaintext
	// ServerName, if set, is the name Home Assistant's certificate is checked against
	// (app mode: Home Assistant with its own TLS, reached as homeassistant).
	ServerName string
	// Callback is the core's path Home Assistant sends the browser back to, e.g. the
	// authorization server's or, in direct mode, the UI's.
	Callback string
}

// SignIn signs a human in through Home Assistant's OAuth for external applications
// (IndieAuth), platform.SignIn: the browser is sent to SignInURL, Home Assistant sends it
// back to the callback with a code, and Complete turns the code into the person. It keeps
// no Home Assistant token of the human: the tokens from the exchange are used once for
// auth/current_user and revoked at once; the core never sees them.
type SignIn struct {
	clientID, redirectURI, browserURL, httpURL, wsURL string
	roots                                             *x509.CertPool
	client                                            *http.Client
	currentUser                                       func(context.Context, string, *x509.CertPool, platform.Secret) (User, error)
}

var _ platform.SignIn = (*SignIn)(nil)

// NewSignIn validates cfg.
func NewSignIn(cfg SignInConfig) (*SignIn, error) {
	if cfg.PublicURL == "" || cfg.BrowserURL == "" || cfg.WebSocketURL == "" {
		return nil, errors.New("home assistant: sign-in needs the public URL and the Home Assistant URLs")
	}
	client, err := HTTPClient(cfg.HTTPURL, cfg.Roots, cfg.Plaintext, cfg.ServerName)
	if err != nil {
		return nil, fmt.Errorf("home assistant: sign-in: HTTP URL: %w", err)
	}
	callback := cfg.Callback
	if !strings.HasPrefix(callback, "/") || strings.ContainsAny(callback, "?#") {
		return nil, errors.New("home assistant: sign-in: callback must be a path")
	}
	return &SignIn{clientID: cfg.PublicURL + "/", redirectURI: cfg.PublicURL + callback,
		browserURL: cfg.BrowserURL, httpURL: cfg.HTTPURL, wsURL: cfg.WebSocketURL, roots: cfg.Roots,
		client: client, currentUser: func(ctx context.Context, wsURL string, roots *x509.CertPool, token platform.Secret) (User, error) {
			return CurrentUser(ctx, wsURL, roots, cfg.Plaintext, cfg.ServerName, token)
		}}, nil
}

// SignInURL is Home Assistant's sign-in page for this sign-in.
func (s *SignIn) SignInURL(state string) string {
	q := url.Values{"response_type": {"code"}, "client_id": {s.clientID}, "redirect_uri": {s.redirectURI}, "state": {state}}
	return s.browserURL + "/auth/authorize?" + q.Encode()
}

// haTokens is the answer of /auth/token.
type haTokens struct {
	AccessToken  string `json:"access_token"`
	RefreshToken string `json:"refresh_token"`
}

// Complete exchanges code, looks up the user and revokes the Home Assistant tokens. The
// person is the user's ID and name, active (Home Assistant signs no deactivated user in);
// whether they are an administrator is not taken from auth/current_user, whose is_admin
// counts a deactivated owner too: the core asks Identity.Persons. A user whose ID is no
// subject of the contract's form (platform.ValidSubject) signs nobody in; a name the
// contract does not take (platform.ValidPersonName) is left out, the user still signs in.
func (s *SignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	if code == "" || len(code) > maxHACodeLen || strings.ContainsFunc(code, func(r rune) bool { return r <= ' ' || r > '~' }) {
		return platform.Person{}, fmt.Errorf("%w: malformed code", ErrSignInFailed)
	}
	tokens, err := s.exchange(ctx, code)
	if tokens.RefreshToken != "" {
		defer s.revoke(context.WithoutCancel(ctx), tokens.RefreshToken)
	}
	if err != nil {
		return platform.Person{}, fmt.Errorf("%w: %w", ErrSignInFailed, err)
	}
	u, err := s.currentUser(ctx, s.wsURL, s.roots, platform.Secret(tokens.AccessToken))
	if err != nil {
		return platform.Person{}, fmt.Errorf("%w: %w", ErrSignInFailed, err)
	}
	if !platform.ValidSubject(u.ID) {
		return platform.Person{}, fmt.Errorf("%w: %w: subject", ErrSignInFailed, platform.ErrInvalidPerson)
	}
	p := platform.Person{Subject: u.ID, Name: u.Name, Active: true}
	if !platform.ValidPersonName(p.Name) {
		p.Name = ""
	}
	return p, nil
}

func (s *SignIn) exchange(ctx context.Context, code string) (haTokens, error) {
	form := url.Values{"grant_type": {"authorization_code"}, "code": {code}, "client_id": {s.clientID}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.httpURL+"/auth/token", strings.NewReader(form.Encode()))
	if err != nil {
		return haTokens{}, err
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	resp, err := s.client.Do(req)
	if err != nil {
		return haTokens{}, fmt.Errorf("token request: %w", err)
	}
	defer resp.Body.Close()
	body, err := io.ReadAll(io.LimitReader(resp.Body, maxHAAnswerBytes+1))
	if err != nil {
		return haTokens{}, fmt.Errorf("token answer: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return haTokens{}, fmt.Errorf("token request: status %d", resp.StatusCode)
	}
	if len(body) > maxHAAnswerBytes {
		return haTokens{}, errors.New("token answer too large")
	}
	var t haTokens
	if err := json.Unmarshal(body, &t); err != nil {
		return haTokens{}, errors.New("token answer is not JSON")
	}
	if t.AccessToken == "" {
		return t, errors.New("token answer without access token")
	}
	return t, nil
}

// revoke ends the Home Assistant session of the sign-in on a best-effort basis.
func (s *SignIn) revoke(ctx context.Context, refreshToken string) {
	ctx, cancel := context.WithTimeout(ctx, haRevokeTimeout)
	defer cancel()
	form := url.Values{"token": {refreshToken}}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, s.httpURL+"/auth/revoke", strings.NewReader(form.Encode()))
	if err != nil {
		return
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	if resp, err := s.client.Do(req); err == nil {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxHAAnswerBytes))
		resp.Body.Close()
	}
}
