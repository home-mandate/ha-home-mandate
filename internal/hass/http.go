// SPDX-License-Identifier: AGPL-3.0-or-later

package hass

import (
	"crypto/x509"
	"net/http"
	"net/url"
	"time"
)

// httpTimeout bounds one request to Home Assistant's HTTP API.
const httpTimeout = 10 * time.Second

// HTTPClient returns a client for Home Assistant's HTTP API at origin (http:// or
// https://), e.g. to exchange the sign-in code of a human. The rules of the WebSocket
// connection apply: TLS 1.3, no redirects, no proxy, plaintext only as plaintext allows.
// serverName, if set, is the name the certificate is checked against instead of origin's
// host (app mode: homeassistant on the Supervisor's network, certificate for the public name).
func HTTPClient(origin string, roots *x509.CertPool, plaintext Plaintext, serverName string) (*http.Client, error) {
	u, err := url.Parse(origin)
	if err != nil || u.Path != "" && u.Path != "/" {
		return nil, ErrInvalidURL
	}
	switch u.Scheme {
	case "https":
		u.Scheme = "wss"
	case "http":
		u.Scheme = "ws"
	default:
		return nil, ErrInvalidURL
	}
	if err := validateURL(u.String(), plaintext); err != nil {
		return nil, err
	}
	c := newHTTPClient(u.String(), roots, plaintext, serverName)
	c.Timeout = httpTimeout
	return c, nil
}
