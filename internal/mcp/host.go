// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"strings"
)

// rebindingGuard refuses a request that arrived over loopback under a foreign name, as a
// browser sends it after DNS rebinding. It stands in for the same check of the MCP SDK,
// which knows loopback names only and so refused every request of a reverse proxy on the
// same host (issue #161): the host of resource, the public address, is served as well.
func rebindingGuard(resource string, next http.Handler) http.Handler {
	public := ""
	if u, err := url.Parse(resource); err == nil {
		public = u.Hostname()
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		local, ok := r.Context().Value(http.LocalAddrContextKey).(net.Addr)
		if ok && local != nil && isLoopback(hostOf(local.String())) {
			host := hostOf(r.Host)
			if !isLoopback(host) && (public == "" || !strings.EqualFold(host, public)) {
				http.Error(w, "Forbidden: invalid Host header", http.StatusForbidden)
				return
			}
		}
		next.ServeHTTP(w, r)
	})
}

// hostOf is the host of an address with or without a port, without brackets.
func hostOf(address string) string {
	if host, _, err := net.SplitHostPort(address); err == nil {
		return host
	}
	return strings.Trim(address, "[]")
}

func isLoopback(host string) bool {
	if strings.EqualFold(host, "localhost") {
		return true
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.IsLoopback()
}
