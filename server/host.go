// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// coreHost is the core as the platform's adapter sees it (platform.Host): the directory
// and the states go to the catalog, answers to everyone who waits for one, and what the
// adapter tells of the household and of its connection is kept here for the rest of the
// core. It trusts the adapter with nothing: it checks what it keeps, takes the household
// and the own account only while connected and for that connection only, and after close
// ignores everything. Set the fields before the adapter runs.
type coreHost struct {
	adapter   string // the name its answers must carry
	directory platform.DirectoryHost
	logger    *slog.Logger
	now       func() time.Time

	// answers and dismissals take what people did with a message; none may block.
	answers    []func(platform.Answer)
	dismissals []func(platform.Dismissal)
	// channelsChanged must not block.
	channelsChanged func()
	// zoneRead records the household's time zone.
	zoneRead func(ctx context.Context, zone string)
	// ready runs once on each connection, when the time zone and the own account are known:
	// ctx ends with the connection, since is when it came up, and answers says whether it
	// reports what people answer. It must not block.
	ready func(ctx context.Context, since time.Time, answers bool)
	// disconnected runs when a connection ended, before anything of the next one. It must not
	// block.
	disconnected func()
	// changed runs when what the UI shows of the platform changed. It must not block.
	changed func()

	// gate guards closed and the start of a call; calls counts those under way.
	gate   sync.Mutex
	closed bool
	calls  sync.WaitGroup

	// homeMu lets one household in at a time, so that the time zones are recorded in the
	// order they took effect. It is taken before mu; nothing else waits for it.
	homeMu sync.Mutex

	mu    sync.Mutex
	conn  connection
	since time.Time // when the connection was made or lost
	home  platform.Home
	own   string // the last valid account; whether this connection told it: conn.account
	// missed is the newest loss the adapter told of (platform.Status.Missed).
	missed uint64

	// gone ends once the adapter has ended (close); stop ends it.
	gone context.Context
	stop context.CancelFunc
}

// connection is what the host knows of the current connection; the zero value is none.
type connection struct {
	up            bool
	ctx           context.Context // the connection's own, nil without one
	end           context.CancelFunc
	home, account bool // a usable time zone and a valid own account were told on this connection
	answers       bool // what people answer is reported (platform.Status.NoAnswers)
	ready         bool // coreHost.ready ran
}

var _ platform.Host = (*coreHost)(nil)

func newCoreHost(adapter string, directory platform.DirectoryHost, logger *slog.Logger) *coreHost {
	h := &coreHost{adapter: adapter, directory: directory, logger: logger, now: time.Now, since: time.Now()}
	h.gone, h.stop = context.WithCancel(context.Background())
	return h
}

// enter admits a call of the adapter unless the host is closed; leave ends it.
func (h *coreHost) enter() bool {
	h.gate.Lock()
	defer h.gate.Unlock()
	if h.closed {
		return false
	}
	h.calls.Add(1)
	return true
}

func (h *coreHost) leave() { h.calls.Done() }

// close ends the adapter for the core: calls under way finish, later ones do nothing, and
// calls of the core into the adapter end (gone). Nothing the adapter does afterwards
// reaches the core or its database.
func (h *coreHost) close() {
	h.gate.Lock()
	h.closed = true
	h.gate.Unlock()
	h.stop()
	h.calls.Wait()
	h.lost(false)
}

// Status takes the adapter's status. Of the connection it keeps when it came up, which is
// before the adapter reads anything, and drops the time zone when it ends: nothing is
// decided until the next connection told it again and the directory is back. A connection
// lost before it was confirmed shows only as a newer loss.
func (h *coreHost) Status(st platform.Status) {
	if !h.enter() {
		return
	}
	defer h.leave()
	if st.Connected {
		h.up(st)
		h.directory.Status(st)
		return
	}
	h.directory.Status(st)
	h.mu.Lock()
	news := st.Missed > h.missed
	h.missed = max(h.missed, st.Missed)
	h.mu.Unlock()
	if h.lost(news) {
		h.changed()
	}
}

func (h *coreHost) up(st platform.Status) {
	h.mu.Lock()
	defer h.mu.Unlock()
	h.missed = max(h.missed, st.Missed)
	if h.conn.up {
		return
	}
	ctx, end := context.WithCancel(h.gone)
	h.conn, h.since = connection{up: true, ctx: ctx, end: end, answers: !st.NoAnswers}, h.now()
}

// lost ends the connection, if there is one, and reports whether that is news; attempt: an
// attempt that failed is as well.
func (h *coreHost) lost(attempt bool) bool {
	h.mu.Lock()
	up := h.conn.up
	if !up && !attempt {
		h.mu.Unlock()
		return false
	}
	if up {
		h.conn.end()
	}
	h.conn, h.since, h.home.TimeZone = connection{}, h.now(), ""
	h.mu.Unlock()
	if up {
		h.disconnected()
	}
	return true
}

// Directory, Changed and States hand the directory and the states to the catalog, which
// checks them.
func (h *coreHost) Directory(s platform.Snapshot) platform.Ack {
	return h.pass(func() platform.Ack { return h.directory.Directory(s) })
}

func (h *coreHost) Changed(u platform.Update) platform.Ack {
	return h.pass(func() platform.Ack { return h.directory.Changed(u) })
}

func (h *coreHost) States(u platform.StateUpdate) platform.Ack {
	return h.pass(func() platform.Ack { return h.directory.States(u) })
}

func (h *coreHost) pass(send func() platform.Ack) platform.Ack {
	if !h.enter() {
		return platform.Ack{}
	}
	defer h.leave()
	return send()
}

// Home takes the household's facts, all at once: whoever sees the time zone sees the units
// that came with it. Facts outside the contract are logged by their field and count as
// not read: without a valid time zone nothing is decided, an invalid unit is unknown, and
// of the others, which are only shown or choose a language, the last valid one stays.
func (h *coreHost) Home(home platform.Home) {
	if !h.enter() {
		return
	}
	defer h.leave()
	h.mu.Lock()
	ctx := h.conn.ctx // before the wait: the connection may be another one after it
	h.mu.Unlock()
	if ctx == nil {
		h.logger.Debug("the household came without a connection, ignored")
		return
	}
	h.homeMu.Lock()
	defer h.homeMu.Unlock()
	home, rejected := platform.CheckHome(home)
	switch {
	case !h.takeHome(ctx, home, rejected):
		h.logger.Debug("the household came on an earlier connection, ignored")
		return
	case home.TimeZone == "":
		h.logger.Warn("facts of the household outside the contract, left out; without a time zone requests are refused until a valid one comes", "fields", rejected)
	case len(rejected) > 0:
		h.logger.Warn("facts of the household outside the contract, left out", "fields", rejected)
	}
	if home.TimeZone != "" {
		h.zoneRead(ctx, home.TimeZone)
	}
	h.told(home.TimeZone == "")
}

// takeHome keeps home, told on the connection of ctx; false once that is over.
func (h *coreHost) takeHome(ctx context.Context, home platform.Home, rejected []string) bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	if h.conn.ctx != ctx {
		return false
	}
	for field, keep := range map[string]func(){
		platform.HomeLanguage: func() { home.Language = h.home.Language },
		platform.HomeCountry:  func() { home.Country = h.home.Country },
		platform.HomeVersion:  func() { home.Version = h.home.Version },
	} {
		if slices.Contains(rejected, field) {
			keep()
		}
	}
	h.home, h.conn.home = home, home.TimeZone != ""
	return true
}

// Account takes the gateway's own account. An invalid one is logged and not taken: until
// a valid one came, nothing is decided.
func (h *coreHost) Account(a platform.Account) {
	if !h.enter() {
		return
	}
	defer h.leave()
	err := platform.CheckAccount(a)
	h.mu.Lock()
	up := h.conn.up
	if up && err == nil {
		h.own, h.conn.account = a.Subject, true
	}
	known := h.conn.account
	h.mu.Unlock()
	switch {
	case !up:
		h.logger.Debug("the gateway's own account came without a connection, ignored")
		return
	case err != nil && known:
		h.logger.Warn("the gateway's own account is outside the contract, left out; the one told before stays", "error", err)
	case err != nil:
		h.logger.Warn("the gateway's own account is outside the contract, left out; requests are refused until a valid one comes", "error", err)
	}
	h.told(err != nil)
}

// told runs once the household or the account came: with both usable, what waits for a
// connection starts, once. The UI is told then, and when one of them was refused.
func (h *coreHost) told(refused bool) {
	h.mu.Lock()
	c, since := h.conn, h.since
	complete := c.up && c.home && c.account
	if complete {
		h.conn.ready = true
	}
	h.mu.Unlock()
	if complete && !c.ready {
		h.ready(c.ctx, since, c.answers)
	}
	if complete || refused {
		h.changed()
	}
}

// ChannelsChanged passes on that the channels may have changed.
func (h *coreHost) ChannelsChanged() {
	if h.enter() {
		defer h.leave()
		h.channelsChanged()
	}
}

// Answered hands an answer to everyone who waits for answers; each takes only its own.
// One in the name of another adapter is dropped: this one did not see it.
func (h *coreHost) Answered(a platform.Answer) {
	if h.enter() {
		defer h.leave()
		if a.Adapter != h.adapter {
			h.logger.Warn("answer in the name of another adapter dropped", "adapter", h.adapter, "named", approval.Loggable(a.Adapter))
			return
		}
		for _, take := range h.answers {
			take(a)
		}
	}
}

// Dismissed hands a dismissal to those who send a message again, with the same rule.
func (h *coreHost) Dismissed(d platform.Dismissal) {
	if h.enter() {
		defer h.leave()
		if d.Adapter != h.adapter {
			h.logger.Warn("dismissal in the name of another adapter dropped", "adapter", h.adapter, "named", approval.Loggable(d.Adapter))
			return
		}
		for _, take := range h.dismissals {
			take(d)
		}
	}
}

// platformFacts are what the core knows of the platform now.
type platformFacts struct {
	connected bool
	since     time.Time
	home      platform.Home // the time zone empty while nothing may be decided
	own       string
}

func (h *coreHost) facts() platformFacts {
	h.mu.Lock()
	defer h.mu.Unlock()
	home := h.home
	home.Units = maps.Clone(home.Units)
	return platformFacts{connected: h.conn.up, since: h.since, home: home, own: h.own}
}

// confirmedOwn is the gateway's own account once this connection told it, else empty: only
// then is it certain who must not approve, and requests are decided.
func (h *coreHost) confirmedOwn() string {
	h.mu.Lock()
	defer h.mu.Unlock()
	if !h.conn.account {
		return ""
	}
	return h.own
}

func (h *coreHost) connected() bool {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.conn.up
}

func (h *coreHost) unit(quantity string) string {
	h.mu.Lock()
	defer h.mu.Unlock()
	return h.home.Units[quantity]
}
