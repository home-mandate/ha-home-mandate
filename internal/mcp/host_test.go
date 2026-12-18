// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"net/http"
	"strings"
	"testing"
)

// Issue #161: a proxy on the same host reaches the listener over loopback and passes the
// public name on as Host. The test server listens on loopback too. That name and loopback
// names are served; any other name, as after DNS rebinding, stays refused.
func TestHostOnALoopbackListener(t *testing.T) {
	h := newHarness(t, nil)
	url := h.serve(h.log)
	token := h.issue(h.agent.ClientID)
	public := strings.TrimSuffix(strings.TrimPrefix(testResource, "https://"), Path)
	name, _, _ := strings.Cut(public, ":")
	for host, want := range map[string]int{
		"":                            http.StatusOK, // the listener's own address
		public:                        http.StatusOK,
		name:                          http.StatusOK,
		strings.ToUpper(name):         http.StatusOK,
		name + ":443":                 http.StatusOK,
		"localhost:8765":              http.StatusOK,
		"[::1]:8765":                  http.StatusOK,
		"evil.example":                http.StatusForbidden,
		name + ".evil.example":        http.StatusForbidden,
		"evil." + name:                http.StatusForbidden,
		"192.0.2.10:8765":             http.StatusForbidden,
		"localhost.evil.example:8765": http.StatusForbidden,
	} {
		req, err := http.NewRequest(http.MethodPost, url, strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"ping"}`))
		if err != nil {
			t.Fatal(err)
		}
		req.Host = host
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != want {
			t.Errorf("Host %q = %d, want %d", host, resp.StatusCode, want)
		}
	}
}
