// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"testing"
	"testing/synctest"
	"time"
)

// The whole gateway in a bubble (testing/synctest): time passes at once as soon as every
// goroutine waits, so hours cost nothing and a time limit is an exact number; the test ends
// only if every goroutine of the gateway does. What waits for the network is no wait to a
// bubble, so agents reach the gateway over pipes in memory.

// inBubble runs test in a bubble at a time when the mandates of the tests are valid: a
// bubble starts in the year 2000.
func inBubble(t *testing.T, test func(t *testing.T)) {
	t.Helper()
	if _, err := emptyStore(); err != nil { // made once, outside any bubble
		t.Fatal(err)
	}
	synctest.Test(t, func(t *testing.T) {
		time.Sleep(time.Until(time.Date(2027, 1, 1, 12, 0, 0, 0, time.UTC)))
		test(t)
	})
}

// pipes is a listener whose connections are pipes in memory; client reaches it.
type pipes struct {
	conns chan net.Conn
	done  chan struct{}
	once  sync.Once
}

func newPipes() *pipes { return &pipes{conns: make(chan net.Conn), done: make(chan struct{})} }

func (l *pipes) Accept() (net.Conn, error) {
	select {
	case c := <-l.conns:
		return c, nil
	case <-l.done:
		return nil, net.ErrClosed
	}
}

func (l *pipes) Close() error {
	l.once.Do(func() { close(l.done) })
	return nil
}

func (l *pipes) Addr() net.Addr { return pipeAddr{} }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "pipe" }
func (pipeAddr) String() string  { return "gateway.invalid:80" }

// fromProxy is a connection that comes from the proxy in front of the gateway.
type fromProxy struct{ net.Conn }

func (fromProxy) RemoteAddr() net.Addr {
	return net.TCPAddrFromAddrPort(netip.AddrPortFrom(uiProxy, 1234))
}

// client is a transport to the listener, whatever the host of a request.
func (l *pipes) client(t *testing.T) *http.Transport {
	tr := &http.Transport{DialContext: func(ctx context.Context, _, _ string) (net.Conn, error) {
		near, far := net.Pipe()
		select {
		case l.conns <- fromProxy{far}:
			return near, nil
		case <-l.done:
			return nil, net.ErrClosed
		case <-ctx.Done():
			return nil, ctx.Err()
		}
	}}
	t.Cleanup(tr.CloseIdleConnections)
	return tr
}
