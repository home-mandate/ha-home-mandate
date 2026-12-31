// SPDX-License-Identifier: AGPL-3.0-or-later

// Package hass is the Home Assistant adapter. Adapter is the whole (platform.Adapter): it
// holds the client for the Home Assistant WebSocket API (Client) and what the core gets
// from it, e.g. the directory (Directory), which sends the entities and areas of Home
// Assistant to the core as platform snapshots. Supervisor asks what an app learns from the
// Supervisor. The package imports no package of the core, only platform
// (docs/ARCHITECTURE.md, "Boundaries").
//
// Only commands on a fixed allowlist (docs/ARCHITECTURE.md section 11.2) are ever sent.
// Requests never wait for a connection: while disconnected they fail with
// ErrDisconnected, and requests in flight fail with ErrOutcomeUnknown when the connection
// is lost, so nothing is executed later (E2E scenario 12). Run reconnects with exponential backoff and
// restores event subscriptions; a rejected access token stops it for good.
package hass

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net"
	"net/http"
	"net/netip"
	"net/url"
	"slices"
	"sync"
	"sync/atomic"
	"time"

	"github.com/coder/websocket"

	"github.com/home-mandate/ha-home-mandate/platform"
)

var (
	// ErrInvalidConfig means the configuration is incomplete.
	ErrInvalidConfig = errors.New("home assistant: invalid configuration")
	// ErrInvalidURL means the URL is not a ws:// or wss:// URL without credentials,
	// query or fragment.
	ErrInvalidURL = errors.New("home assistant: invalid URL")
	// ErrInsecureURL means a plaintext ws:// URL to a host Plaintext does not allow.
	ErrInsecureURL = errors.New("home assistant: plaintext connection outside localhost")
	// ErrAuthInvalid means Home Assistant rejected the access token. Run does not retry.
	ErrAuthInvalid = errors.New("home assistant: access token rejected")
	// ErrDisconnected means there is no connection. Alone, the request was not sent; with
	// ErrOutcomeUnknown, it was lost after it went out.
	ErrDisconnected = errors.New("home assistant: not connected")
	// ErrOutcomeUnknown means the request was written, or may have been, and its answer
	// never came: the connection was lost, the write failed half way, or the caller's
	// context ended while waiting. Home Assistant may have carried it out. The error also
	// satisfies what it did before: ErrDisconnected for a lost connection or a failed
	// write, the context's error for an ended context. An error without it was not sent.
	ErrOutcomeUnknown = errors.New("home assistant: outcome unknown")
	// ErrAlreadyRun means Run was called more than once.
	ErrAlreadyRun = errors.New("home assistant: Run called twice")
	// ErrStopped means Run has returned; the client does not connect again.
	ErrStopped = errors.New("home assistant: client stopped")
)

// Defaults for zero Config fields.
const (
	DefaultReadLimit    = 16 << 20
	DefaultAuthTimeout  = 10 * time.Second
	DefaultPingInterval = 30 * time.Second
	DefaultPingTimeout  = 10 * time.Second
	DefaultReconnectMin = time.Second
	DefaultReconnectMax = 30 * time.Second

	writeTimeout = 10 * time.Second
	// stableSession is how long a connection must last before the backoff resets, so a
	// server that accepts and immediately drops connections is not hammered.
	stableSession = 10 * time.Second
)

// Plaintext says which hosts may be reached without TLS. The configuration decides it
// per mode, the client never guesses. The zero value allows loopback only: literal
// loopback addresses and "localhost" (container mode).
type Plaintext struct {
	// Hosts are the only host names allowed when Network is set, e.g. "supervisor" and
	// "homeassistant" in app mode; literal addresses and "localhost" are then refused.
	Hosts []string
	// Network must contain every address the hosts resolve to, e.g. the Supervisor's
	// hassio network 172.30.32.0/23.
	Network netip.Prefix
}

// allowsHost checks the host name of a ws:// URL before any resolution.
func (p Plaintext) allowsHost(host string) bool {
	if !p.Network.IsValid() {
		ip := net.ParseIP(host)
		return host == "localhost" || ip != nil && ip.IsLoopback()
	}
	return slices.Contains(p.Hosts, host)
}

// allowsAddr checks an address the host resolved to, right before dialing.
func (p Plaintext) allowsAddr(ip netip.Addr) bool {
	ip = ip.Unmap()
	if !p.Network.IsValid() {
		return ip.IsLoopback()
	}
	return p.Network.Contains(ip)
}

// Config configures a Client.
type Config struct {
	// URL of the WebSocket API, e.g. ws://supervisor/core/websocket or
	// wss://ha.example.org/api/websocket.
	URL string
	// Plaintext are the hosts allowed for ws://; the zero value allows loopback only.
	Plaintext Plaintext
	// Token is the access token of Home-Mandate's own HA user (or SUPERVISOR_TOKEN).
	Token platform.Secret
	// RootCAs replaces the system roots for wss:// when set.
	RootCAs *x509.CertPool
	// ServerName, if set, is the name the certificate of wss:// is checked against.
	ServerName string
	// Logger receives connection events; nothing is logged when nil.
	Logger *slog.Logger
	// OnConnect, if set, runs in its own goroutine after every successful
	// authentication, once HA confirmed the event subscriptions again, e.g. to reload
	// state that may have changed while disconnected. Its context ends with the
	// connection; it does not run if the connection is lost before. If HA does not
	// confirm a Required subscription, the connection is closed and Run reconnects; a
	// refused Optional one is logged and does not hold OnConnect back.
	OnConnect func(ctx context.Context)
	// OnDisconnect, if set, runs after a connection was lost, before reconnecting. It
	// must return quickly.
	OnDisconnect func()
	// OnPhonesChanged, if set, is told when the phones may have changed: the device
	// registry changed, or the subscriptions are back after connecting. It runs on the
	// client's read loop and must not block.
	OnPhonesChanged func()

	ReadLimit    int64 // maximum size of one message in bytes
	AuthTimeout  time.Duration
	PingInterval time.Duration
	PingTimeout  time.Duration
	ReconnectMin time.Duration
	ReconnectMax time.Duration
}

// Client is a connection to Home Assistant. Create it with New and start it with Run.
type Client struct {
	cfg        Config
	log        *slog.Logger
	httpClient *http.Client

	// writeSem (capacity 1) serializes id assignment and writes, because HA rejects ids
	// that do not increase. A channel instead of a mutex lets waiting honour ctx.
	writeSem chan struct{}
	nextID   int64
	attempts atomic.Int64 // connection attempts, for tests

	mu        sync.Mutex
	conn      *websocket.Conn // nil while disconnected
	gen       uint64          // incremented for every authenticated connection
	pending   map[int64]chan message
	subs      map[*Subscription]struct{}
	subByID   map[int64]*Subscription
	changed   chan struct{} // closed and replaced on every state change
	permanent error
	started   bool

	// phones is the view of the device registry the phones are checked with before every
	// message (phonebook.go); a registry event or a new connection drops it.
	phones *phoneBook
}

// Format prints a Client as its type only, for every verb: its Config holds the token in
// a field fmt cannot reach the redaction of (platform.Secret.Format), so nothing of the
// struct is printed.
func (c *Client) Format(f fmt.State, _ rune) {
	_, _ = io.WriteString(f, "hass.Client")
}

// New validates cfg and returns a client that is not yet connected.
func New(cfg Config) (*Client, error) {
	if cfg.Token == "" {
		return nil, fmt.Errorf("%w: empty access token", ErrInvalidConfig)
	}
	if err := validateURL(cfg.URL, cfg.Plaintext); err != nil {
		return nil, err
	}
	cfg = withDefaults(cfg)
	log := cfg.Logger
	if log == nil {
		log = slog.New(slog.DiscardHandler)
	}
	c := &Client{
		cfg:        cfg,
		log:        log,
		httpClient: newHTTPClient(cfg.URL, cfg.RootCAs, cfg.Plaintext, cfg.ServerName),
		writeSem:   make(chan struct{}, 1),
		pending:    map[int64]chan message{},
		subs:       map[*Subscription]struct{}{},
		subByID:    map[int64]*Subscription{},
		changed:    make(chan struct{}),
	}
	c.phones = newPhoneBook(readPhones(c))
	c.phones.onChange = cfg.OnPhonesChanged
	return c, nil
}

func withDefaults(cfg Config) Config {
	setDefault := func(d *time.Duration, v time.Duration) {
		if *d <= 0 {
			*d = v
		}
	}
	if cfg.ReadLimit <= 0 {
		cfg.ReadLimit = DefaultReadLimit
	}
	setDefault(&cfg.AuthTimeout, DefaultAuthTimeout)
	setDefault(&cfg.PingInterval, DefaultPingInterval)
	setDefault(&cfg.PingTimeout, DefaultPingTimeout)
	setDefault(&cfg.ReconnectMin, DefaultReconnectMin)
	setDefault(&cfg.ReconnectMax, DefaultReconnectMax)
	cfg.ReconnectMax = max(cfg.ReconnectMax, cfg.ReconnectMin)
	return cfg
}

// validateURL never includes the URL in errors: it may contain credentials.
func validateURL(raw string, plaintext Plaintext) error {
	u, err := url.Parse(raw)
	if err != nil || u.User != nil || u.RawQuery != "" || u.ForceQuery || u.Fragment != "" ||
		u.Opaque != "" || u.Hostname() == "" {
		return ErrInvalidURL
	}
	switch u.Scheme {
	case "wss":
		return nil
	case "ws":
		if plaintext.allowsHost(u.Hostname()) {
			return nil
		}
		return ErrInsecureURL
	default:
		return ErrInvalidURL
	}
}

// newHTTPClient refuses redirects (they could leave the configured host or downgrade to
// ws://), ignores proxy settings and requires TLS 1.3. For ws:// it dials only addresses
// that plaintext allows after name resolution.
func newHTTPClient(rawURL string, roots *x509.CertPool, plaintext Plaintext, serverName string) *http.Client {
	transport := &http.Transport{
		TLSClientConfig: &tls.Config{MinVersion: tls.VersionTLS13, RootCAs: roots, ServerName: serverName},
	}
	if u, err := url.Parse(rawURL); err == nil && u.Scheme == "ws" {
		transport.DialContext = plaintext.dialer(net.DefaultResolver.LookupIPAddr)
	}
	return &http.Client{
		Transport:     transport,
		CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse },
	}
}

// dialer resolves the host with lookup and connects only to an allowed address, so a name
// like "localhost" or "homeassistant" cannot be pointed elsewhere via DNS.
func (p Plaintext) dialer(lookup func(context.Context, string) ([]net.IPAddr, error)) func(context.Context, string, string) (net.Conn, error) {
	return func(ctx context.Context, network, addr string) (net.Conn, error) {
		host, port, err := net.SplitHostPort(addr)
		if err != nil {
			return nil, err
		}
		if !p.allowsHost(host) {
			return nil, fmt.Errorf("%w: %s", ErrInsecureURL, host)
		}
		ips, err := lookup(ctx, host)
		if err != nil {
			return nil, err
		}
		return p.dialAllowed(ctx, network, host, port, ips)
	}
}

// dialAllowed tries every allowed address, as net.Dialer does: "localhost" may resolve to
// ::1 first while the server listens on 127.0.0.1 only.
func (p Plaintext) dialAllowed(ctx context.Context, network, host, port string, ips []net.IPAddr) (net.Conn, error) {
	var d net.Dialer
	var errs []error
	for _, ip := range ips {
		addr, ok := netip.AddrFromSlice(ip.IP)
		if !ok || !p.allowsAddr(addr) {
			continue
		}
		conn, err := d.DialContext(ctx, network, net.JoinHostPort(addr.Unmap().String(), port))
		if err == nil {
			return conn, nil
		}
		errs = append(errs, err)
	}
	if len(errs) > 0 {
		return nil, errors.Join(errs...)
	}
	return nil, fmt.Errorf("%w: %s does not resolve to an allowed address", ErrInsecureURL, host)
}

// Run connects and keeps the connection alive until ctx is cancelled or Home Assistant
// rejects the access token. It returns ctx.Err() or ErrAuthInvalid.
func (c *Client) Run(ctx context.Context) error {
	c.mu.Lock()
	if c.started {
		c.mu.Unlock()
		return ErrAlreadyRun
	}
	c.started = true
	c.mu.Unlock()

	defer c.setPermanentIfUnset(ErrStopped)

	delay := c.cfg.ReconnectMin
	for {
		connectedFor, err := c.session(ctx)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if errors.Is(err, ErrAuthInvalid) {
			c.log.Error("home assistant rejected the access token, not retrying")
			c.setPermanent(err)
			return err
		}
		if connectedFor >= stableSession {
			delay = c.cfg.ReconnectMin
		}
		wait := jitter(delay)
		c.log.Warn("home assistant connection lost", "error", err, "retry_in", wait)
		select {
		case <-time.After(wait):
		case <-ctx.Done():
			return ctx.Err()
		}
		delay = nextBackoff(delay, c.cfg.ReconnectMax)
	}
}

// WaitReady blocks until the client is connected. It returns ErrAuthInvalid if the
// token was rejected and ErrStopped once Run has returned.
func (c *Client) WaitReady(ctx context.Context) error {
	for {
		c.mu.Lock()
		conn, permanent, changed := c.conn, c.permanent, c.changed
		c.mu.Unlock()
		if permanent != nil {
			return permanent
		}
		if conn != nil {
			return nil
		}
		select {
		case <-changed:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

// session runs one connection: dial, authenticate, serve until it breaks. It reports
// how long the connection was usable.
func (c *Client) session(ctx context.Context) (connectedFor time.Duration, err error) {
	c.attempts.Add(1)
	conn, err := c.dial(ctx)
	if err != nil {
		return 0, err
	}
	defer conn.CloseNow()
	conn.SetReadLimit(c.cfg.ReadLimit)
	if err := c.authenticate(ctx, conn); err != nil {
		return 0, err
	}
	start := time.Now()

	sctx, cancel := context.WithCancel(ctx)
	defer cancel()
	c.connected(conn)
	c.log.Info("connected to home assistant")

	var wg sync.WaitGroup
	readErr := make(chan error, 1)
	subErr := make(chan error, 1)
	wg.Go(func() { readErr <- c.readLoop(sctx, conn) })
	wg.Go(func() { c.pingLoop(sctx, conn) })
	wg.Go(func() {
		// Events flow before OnConnect reloads anything: a change after its read is then
		// delivered as an event, none falls between the read and the subscriptions.
		if err := c.resubscribe(sctx); err != nil {
			// Without a required subscription the client would silently stop following
			// HA: end the connection, Run reconnects with backoff.
			if sctx.Err() == nil {
				subErr <- err
				_ = conn.CloseNow()
			}
			return
		}
		// Changes of the registry before the subscription came back were not seen.
		c.phones.invalidate()
		if c.cfg.OnConnect != nil && sctx.Err() == nil {
			c.cfg.OnConnect(sctx)
		}
	})

	err = <-readErr
	select {
	case err = <-subErr: // the cause, not the closed connection it led to
	default:
	}
	cancel()
	_ = conn.CloseNow()
	c.disconnected()
	if c.cfg.OnDisconnect != nil {
		c.cfg.OnDisconnect()
	}
	wg.Wait()
	return time.Since(start), err
}

func (c *Client) dial(ctx context.Context) (*websocket.Conn, error) {
	dctx, cancel := context.WithTimeout(ctx, c.cfg.AuthTimeout)
	defer cancel()
	conn, _, err := websocket.Dial(dctx, c.cfg.URL, &websocket.DialOptions{HTTPClient: c.httpClient})
	if err != nil {
		return nil, fmt.Errorf("home assistant: connect: %w", err)
	}
	return conn, nil
}

func (c *Client) authenticate(ctx context.Context, conn *websocket.Conn) error {
	actx, cancel := context.WithTimeout(ctx, c.cfg.AuthTimeout)
	defer cancel()

	m, err := readMessage(actx, conn)
	if err != nil {
		return fmt.Errorf("home assistant: authenticate: %w", err)
	}
	if m.Type != typeAuthRequired {
		return fmt.Errorf("%w: expected auth_required, got %q", ErrProtocol, m.Type)
	}
	// The token is written only here; Secret redacts itself everywhere else.
	auth, err := json.Marshal(map[string]string{"type": "auth", "access_token": string(c.cfg.Token)})
	if err != nil {
		return fmt.Errorf("home assistant: authenticate: %w", err)
	}
	if err := conn.Write(actx, websocket.MessageText, auth); err != nil {
		return fmt.Errorf("home assistant: authenticate: %w", err)
	}
	m, err = readMessage(actx, conn)
	if err != nil {
		return fmt.Errorf("home assistant: authenticate: %w", err)
	}
	switch m.Type {
	case typeAuthOK:
		return nil
	case typeAuthInvalid:
		return ErrAuthInvalid
	default:
		return fmt.Errorf("%w: expected auth_ok, got %q", ErrProtocol, m.Type)
	}
}

func readMessage(ctx context.Context, conn *websocket.Conn) (message, error) {
	typ, data, err := conn.Read(ctx)
	if err != nil {
		return message{}, err
	}
	if typ != websocket.MessageText {
		return message{}, fmt.Errorf("%w: binary message", ErrProtocol)
	}
	return decodeMessage(data)
}

func (c *Client) readLoop(ctx context.Context, conn *websocket.Conn) error {
	for {
		m, err := readMessage(ctx, conn)
		if err != nil {
			return err
		}
		c.dispatch(m)
	}
}

// dispatch hands results to waiting requests and events to subscriptions. Event
// handlers run on the read loop and must return quickly.
func (c *Client) dispatch(m message) {
	switch m.Type {
	case typeResult, typePong:
		c.mu.Lock()
		ch, ok := c.pending[m.ID]
		delete(c.pending, m.ID)
		c.mu.Unlock()
		if ok {
			ch <- m // buffered; each channel receives at most one message
		}
	case typeEvent:
		c.mu.Lock()
		sub := c.subByID[m.ID]
		c.mu.Unlock()
		if sub == nil {
			return
		}
		var e Event
		if sub.eventType == eventDeviceRegistryUpdated {
			c.phones.invalidate() // also for a malformed one: something changed
		}
		if err := json.Unmarshal(m.Event, &e); err != nil || e.EventType != sub.eventType {
			c.log.Warn("ignored malformed home assistant event", "event_type", sub.eventType)
			return
		}
		sub.handler(e) // may still run once after Unsubscribe returned
	default:
		c.log.Debug("ignored home assistant message", "type", m.Type)
	}
}

func (c *Client) pingLoop(ctx context.Context, conn *websocket.Conn) {
	ticker := time.NewTicker(c.cfg.PingInterval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
		}
		pctx, cancel := context.WithTimeout(ctx, c.cfg.PingTimeout)
		_, err := c.request(pctx, command{Type: "ping"})
		cancel()
		if err != nil && ctx.Err() == nil {
			c.log.Warn("home assistant did not answer ping", "error", err)
			_ = conn.CloseNow()
			return
		}
	}
}

func (c *Client) connected(conn *websocket.Conn) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = conn
	c.gen++
	c.notifyLocked()
	c.phones.invalidate() // events may have been missed
}

// disconnected fails all requests in flight; they are never sent again.
func (c *Client) disconnected() {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.conn = nil
	c.phones.invalidate()
	for _, ch := range c.pending {
		close(ch)
	}
	c.pending = map[int64]chan message{}
	c.subByID = map[int64]*Subscription{}
	c.notifyLocked()
}

func (c *Client) setPermanent(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.permanent = err
	c.notifyLocked()
}

func (c *Client) setPermanentIfUnset(err error) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.permanent == nil {
		c.permanent = err
		c.notifyLocked()
	}
}

func (c *Client) notifyLocked() {
	close(c.changed)
	c.changed = make(chan struct{})
}

// errSkipped means onID declined to send; see Client.send.
var errSkipped = errors.New("home assistant: request skipped")

// request sends an allowlisted command and waits for its result.
func (c *Client) request(ctx context.Context, cmd command) (json.RawMessage, error) {
	return c.send(ctx, cmd, nil)
}

// send is request with a hook: onID runs with c.mu held once the id is known and may
// return false to cancel the request before it is written.
func (c *Client) send(ctx context.Context, cmd command, onID func(id int64, gen uint64) bool) (json.RawMessage, error) {
	if err := checkAllowed(cmd); err != nil {
		return nil, err
	}
	// The request belongs to the connection that is current now; if that one is gone by
	// the time it can be written, it fails instead of going out on a new connection.
	c.mu.Lock()
	conn, gen := c.conn, c.gen
	c.mu.Unlock()
	if conn == nil {
		return nil, ErrDisconnected
	}
	id, ch, err := c.write(ctx, gen, cmd, onID)
	if err != nil {
		return nil, err
	}
	select {
	case m, ok := <-ch:
		if !ok {
			return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ErrDisconnected)
		}
		if m.Type == typePong {
			return nil, nil
		}
		if !m.Success {
			if m.Error == nil {
				return nil, &CommandError{Code: "unknown_error"}
			}
			return nil, m.Error
		}
		return m.Result, nil
	case <-ctx.Done():
		c.forget(id)
		return nil, fmt.Errorf("%w: %w", ErrOutcomeUnknown, ctx.Err())
	}
}

func (c *Client) write(ctx context.Context, gen uint64, cmd command, onID func(int64, uint64) bool) (int64, chan message, error) {
	select {
	case c.writeSem <- struct{}{}:
	case <-ctx.Done():
		return 0, nil, ctx.Err()
	}
	defer func() { <-c.writeSem }()
	if err := ctx.Err(); err != nil {
		return 0, nil, err
	}

	c.mu.Lock()
	conn := c.conn
	if conn == nil || c.gen != gen {
		c.mu.Unlock()
		return 0, nil, ErrDisconnected
	}
	c.nextID++
	id := c.nextID
	if onID != nil && !onID(id, gen) {
		c.mu.Unlock()
		return 0, nil, errSkipped
	}
	ch := make(chan message, 1)
	c.pending[id] = ch
	c.mu.Unlock()

	data, err := encodeCommand(id, cmd)
	if err != nil {
		c.forget(id)
		return 0, nil, fmt.Errorf("%w: %s: %w", ErrNotEncodable, cmd.Type, err)
	}
	// Not the caller's ctx: cancelling a write closes the connection.
	wctx, cancel := context.WithTimeout(context.Background(), writeTimeout)
	defer cancel()
	if err := conn.Write(wctx, websocket.MessageText, data); err != nil {
		// Part of the frame may have gone out.
		c.forget(id)
		return 0, nil, fmt.Errorf("%w: %w: %w", ErrOutcomeUnknown, ErrDisconnected, err)
	}
	return id, ch, nil
}

func (c *Client) forget(id int64) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.pending, id)
}
