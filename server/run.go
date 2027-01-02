// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync"
	"sync/atomic"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// connected starts what waited for a connection (coreHost.ready): once per process the hints
// a crash left are removed, and on every connection the requests still open ask again and
// the approvers are told what the restart ended, if they are owed that still.
func (g *gateway) connected(ctx context.Context, since time.Time, answers bool) {
	g.bellClean.Do(func() { go g.clearBells() })
	g.background.Go(func() { g.askAgain(ctx, since, answers) })
}

// askAgain lets open requests ask again (approval.Service.Reconnected) once an answer can
// be acted on: until the catalog is back, a confirmed request would fail as unavailable.
// If the connection ends first, the next one asks. since is when this one came up:
// requests made since then, while this waits, do not ask again. Without answers on this
// connection none asks: the next connection that has them does. The notices owed come after
// that: Reconnected returns once it tried each open request, and tries what failed later.
func (g *gateway) askAgain(ctx context.Context, since time.Time, answers bool) {
	for !g.catalog.Ready() {
		select {
		case <-ctx.Done():
			return
		case <-time.After(catalogPoll):
		}
	}
	g.approvals.Reconnected(ctx, since, answers)
	g.notices.connected(ctx)
}

// lookAtPhones lists the approvers after the phones changed (phoneWatch): the devices
// are resolved, bound at their first resolution, and each that turned bad is warned of.
// The UI is told if that differs from the look before. Only a look tells it, never a list:
// the UI reads the list when it is told. It reports false if it could not look: what the
// last look saw stays, and phoneWatch looks again.
func (g *gateway) lookAtPhones(ctx context.Context) bool {
	ctx, cancel := context.WithTimeout(ctx, phoneLookTimeout)
	defer cancel()
	list, err := g.state.approvers.List(ctx)
	if err != nil {
		failed(ctx, g.logger, slog.LevelWarn, "approvers not looked at after a change of the phones", "error", err)
		return false
	}
	var offered map[string]string
	if g.parts.Channels != nil && mayChoose(list) {
		if offered, err = offeredPhones(ctx, g.parts.Channels); err != nil {
			failed(ctx, g.logger, slog.LevelWarn, "phones that can be chosen not looked at", "error", err)
			return false
		}
	}
	if g.phonesSeen.differs(list, offered) {
		g.api.ApproversChanged()
	}
	return true
}

// clearBells removes hints of approval requests a crash left on the platform's board;
// requests do not survive a restart. The end of the adapter calls it off.
func (g *gateway) clearBells() {
	ctx, cancel := context.WithTimeout(g.host.gone, bellCleanup)
	defer cancel()
	bell := g.parts.Board
	if bell == nil {
		return
	}
	ids, err := bell.Leftovers(ctx)
	if err != nil {
		failed(ctx, g.logger, slog.LevelWarn, "cannot list approval hints left on the platform", "adapter", g.adapter.Name(), "error", err)
		return
	}
	for _, id := range ids {
		if err := bell.Clear(ctx, id); err != nil {
			failed(ctx, g.logger, slog.LevelWarn, "approval hint left on the platform not removed", "adapter", g.adapter.Name(), "error", err)
		}
	}
}

// run serves until ctx ends, the adapter does, or a listener fails. The order of the stop
// matters: what agents and people started settles while the platform is there, then the
// adapter ends, then the servers, then everything that uses the database.
func (g *gateway) run(ctx context.Context) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel()
	var wg sync.WaitGroup
	var serveFailed atomic.Bool
	g.startWork(ctx, &wg)
	serveOn := func(name string, srv *http.Server, ln net.Listener) {
		if err := srv.Serve(ln); err != nil && !errors.Is(err, http.ErrServerClosed) {
			g.logger.Error(name+" stopped", "error", err)
			serveFailed.Store(true)
			cancel()
		}
	}
	wg.Go(func() { serveOn("MCP endpoint", g.server, g.listener) })
	if g.ingress != nil {
		wg.Go(func() { serveOn("UI listener", g.ingress, g.ingressL) })
	}
	g.logger.Info("home-mandate started", "version", g.state.program.Version, "mode", g.state.cfg.Mode, "household", g.state.household)

	deadline, err := g.runAdapter(ctx)
	cancel()
	g.host.close() // calls into the adapter end, and it reaches nothing of the core any more
	g.mcp.Close(0) // nothing is settled once the adapter is gone (no-op after a stop)
	// What was being settled fails now and is recorded, beside the servers: a client that
	// does not end its request takes no time from it.
	var last sync.WaitGroup
	last.Go(func() { g.settle(time.Until(deadline)) })
	last.Go(func() { g.stopServers(deadline) }) // after it no request of an agent or the UI is under way
	last.Wait()
	wg.Wait()           // nothing may use the database after this returns
	g.background.Wait() // the host is closed, no message of the adapter starts more
	g.api.Close()       // the announcements these made for the UI read the database as well
	switch {
	case errors.Is(err, platform.ErrCredentialsRefused):
		g.logger.Error("the platform refused the gateway's credentials", "adapter", g.adapter.Name())
		return ExitFailure
	case errors.Is(err, errAdapterEnded):
		g.logger.Error("the platform's adapter ended, stopping", "adapter", g.adapter.Name(), "error", shownFailure(err))
		return ExitFailure
	case serveFailed.Load():
		return ExitFailure
	}
	return ExitOK
}

// errAdapterEnded: the adapter returned though nobody stopped it.
var errAdapterEnded = errors.New("ended by itself")

// failed logs at level that something beside the servers failed with ctx, unless ctx was
// ended: then the gateway stops, or the connection it was about is over, and that is all
// that failed. A time limit of its own that ran out is a failure as any other.
func failed(ctx context.Context, logger *slog.Logger, level slog.Level, msg string, args ...any) {
	if !errors.Is(ctx.Err(), context.Canceled) {
		logger.Log(ctx, level, msg, args...)
	}
}

// startWork starts what runs beside the servers until ctx ends. What fails there is logged
// with failed.
func (g *gateway) startWork(ctx context.Context, wg *sync.WaitGroup) {
	wg.Go(func() { g.retention(ctx) })
	wg.Go(func() { g.expireProposals(ctx) })
	// Checkpoints anchor the audit log; once a day their position goes to the approvers.
	wg.Go(func() {
		checkpointer{log: g.state.log, settings: g.state.store, now: time.Now, logger: g.logger,
			anchor: approverAnchor{approvers: g.state.approvers, notify: g.notifier.Send, language: g.householdLanguage}}.run(ctx)
	})
	wg.Go(func() { g.phones.run(ctx) })
	wg.Go(func() { g.notices.run(ctx) })
	wg.Go(func() { g.api.RunTail(ctx) })
	wg.Go(func() { g.api.RunVerifier(ctx) })
	if g.ct != nil {
		wg.Go(func() { g.ct.Run(ctx) })
	}
}

// adapterStop is how long the stop waits for the adapter's Run to return. Short: a command
// it never answered is recorded only after that.
const adapterStop = time.Second

// runAdapter runs the adapter until ctx ends and what is under way has settled, or until
// it ends by itself, which is a failure. It does not wait for an adapter that does not
// stop: nothing it does afterwards reaches the core (coreHost.close). Everything after the
// end of the adapter, the wait for it included, shares shutdownTimeout: it has to be done
// by deadline.
func (g *gateway) runAdapter(ctx context.Context) (deadline time.Time, err error) {
	// The adapter runs a little longer than the rest on a stop: notifications of approval
	// requests that ended are still removed (bounded by clearDrain).
	adapterCtx, stopAdapter := context.WithCancel(context.WithoutCancel(ctx))
	defer stopAdapter()
	done := make(chan error, 1)
	go func() { done <- g.adapter.Run(adapterCtx, g.host) }()
	select {
	case err := <-done:
		deadline = time.Now().Add(shutdownTimeout)
		switch {
		case ctx.Err() != nil:
			return deadline, g.atTheStop(err)
		case err == nil:
			return deadline, errAdapterEnded
		}
		return deadline, fmt.Errorf("%w: %w", errAdapterEnded, err)
	case <-ctx.Done():
	}
	// Executions of confirmed actions under way finish while the platform is there;
	// requests that end from now on are left to the next start (recovery).
	g.settle(shutdownTimeout)
	if !g.approvals.Drain(clearDrain) {
		g.logger.Warn("notifications of ended approval requests not all removed before the stop")
	}
	deadline = time.Now().Add(shutdownTimeout)
	stopAdapter()
	select {
	case err := <-done:
		return deadline, g.atTheStop(err)
	case <-time.After(adapterStop):
		g.logger.Warn("the platform's adapter did not end with the gateway", "adapter", g.adapter.Name())
		return deadline, nil
	}
}

// settle waits at most timeout until everything a person confirmed is settled and lets
// nothing new begin. If something is left, the log says so, once for the whole stop.
func (g *gateway) settle(timeout time.Duration) {
	if !g.mcp.Close(timeout) {
		g.unsettled.Do(func() {
			g.logger.Warn("approval requests still being settled at the stop; the next start records them")
		})
	}
}

// atTheStop returns the error Run returned while the gateway stops, and logs one that says
// more than that it was stopped; run reports refused credentials itself.
func (g *gateway) atTheStop(err error) error {
	if err != nil && !errors.Is(err, context.Canceled) && !errors.Is(err, platform.ErrCredentialsRefused) {
		g.logger.Warn("the platform's adapter ended with an error at the stop", "adapter", g.adapter.Name(), "error", shownFailure(err))
	}
	return err
}

// stopServers ends the listeners and waits for the requests under way until deadline.
func (g *gateway) stopServers(deadline time.Time) {
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	_ = g.server.Shutdown(ctx)
	if g.ingress != nil {
		_ = g.ingress.Shutdown(ctx)
		_ = g.ingress.Close() // event streams are hijacked connections; Shutdown does not wait for them
	}
}
