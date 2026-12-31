// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// What runs beside the servers fails with the context of the gateway once that ended. That
// is the stop and no failure: the log has an error or a warning only for what failed while
// the gateway ran.

// turnLog is a log that can be begun anew and ends the turn of a loop at its last text.
type turnLog struct {
	lockedBuffer
	last endsOn // the zero value ends nothing
}

func (l *turnLog) Write(line []byte) (int, error) {
	if l.last.end != nil {
		_, _ = l.last.Write(line)
	}
	return l.lockedBuffer.Write(line)
}

func (l *turnLog) begin(last endsOn) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.buf.Reset()
	l.last = last
}

// idleGateway is a gateway that does not run, on a database of its own, and its log.
func idleGateway(t *testing.T, a platform.Adapter) (*gateway, *turnLog) {
	t.Helper()
	logs := &turnLog{}
	g, err := bareGatewayLogging(t, Config{}, a, slog.New(slog.NewJSONHandler(logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	if err := attachSigner(t.Context(), g.state, keyPath(dataDirFor(t), ""), true); err != nil {
		t.Fatal(err)
	}
	logs.begin(endsOn{})
	return g, logs
}

// complaints are the errors and warnings of a log.
func complaints(log string) []string {
	return slices.DeleteFunc(strings.Split(log, "\n"), func(line string) bool {
		return !strings.Contains(line, `"level":"ERROR"`) && !strings.Contains(line, `"level":"WARN"`)
	})
}

type loop struct {
	run  func(ctx context.Context)
	says []string
}

// loops are the parts of the gateway that use the database beside the servers, with what
// they log when it fails, in this order.
func loops(g *gateway) map[string]loop {
	return map[string]loop{
		"retention": {g.retention, []string{"audit log retention failed", "removing revoked agents and mandates failed", "deleting ended approval requests failed",
			"deleting expired idempotency keys failed", "deleting expired tokens failed"}},
		"proposals": {g.expireProposals, []string{"ending expired audit mode proposals failed"}},
		"checkpoints": {checkpointer{log: g.state.log, settings: g.state.store, now: time.Now, logger: g.logger}.run,
			[]string{"audit log checkpoint failed"}},
		"phones":    {func(ctx context.Context) { g.lookAtPhones(ctx) }, []string{"approvers not looked at after a change of the phones"}},
		"notices":   {g.announceRecovered, []string{"approvers not told about requests the restart ended"}},
		"tail":      {g.api.RunTail, []string{"reading the audit log failed, retrying"}},
		"verifier":  {g.api.RunVerifier, []string{"verifying the audit log failed"}},
		"time zone": {func(ctx context.Context) { g.recordTimeZone(ctx, "Europe/Berlin") }, []string{"cannot record a change of the time zone in the audit log"}},
	}
}

func TestAStoppedLoopHasNothingToReport(t *testing.T) {
	g, logs := idleGateway(t, household(nil))
	ctx, stop := context.WithCancel(t.Context())
	stop()
	for name, l := range loops(g) {
		logs.begin(endsOn{})
		l.run(ctx)
		if said := complaints(logs.String()); len(said) > 0 {
			t.Errorf("%s: %s", name, said)
		}
	}
}

func TestALoopReportsWhatFailsWhileTheGatewayRuns(t *testing.T) {
	g, logs := idleGateway(t, household(nil))
	if err := g.state.store.Close(); err != nil {
		t.Fatal(err)
	}
	for name, l := range loops(g) {
		ctx, stop := context.WithTimeout(t.Context(), testwait.Long)
		logs.begin(endsOn{l.says[len(l.says)-1], stop})
		l.run(ctx)
		stop()
		for _, text := range l.says {
			if !strings.Contains(logs.String(), text) {
				t.Errorf("%s: %q not said: %s", name, text, logs)
			}
		}
	}
}

// A time limit of its own that ran out is a failure as any other.
func TestALookAtThePhonesOutOfTimeIsReported(t *testing.T) {
	g, logs := idleGateway(t, household(nil))
	ctx, cancel := context.WithDeadline(t.Context(), time.Unix(0, 0))
	defer cancel()
	if g.lookAtPhones(ctx) || len(complaints(logs.String())) != 1 {
		t.Errorf("log %s", logs)
	}
}

// stops ends a context at one of its calls, which fails with it if fails is set.
type stops struct {
	at    string
	fails bool
	end   context.CancelFunc
}

func (s stops) call(name string, ctx context.Context) error {
	if name != s.at {
		return nil
	}
	s.end()
	if s.fails {
		return ctx.Err()
	}
	return nil
}

type stoppedSettings struct {
	settings
	stops
}

func (s stoppedSettings) Setting(ctx context.Context, key string) (string, bool, error) {
	if err := s.call("read", ctx); err != nil {
		return "", false, err
	}
	return s.settings.Setting(ctx, key)
}

func (s stoppedSettings) SetSetting(ctx context.Context, key, value string) error {
	if err := s.call("store", ctx); err != nil {
		return err
	}
	return s.settings.SetSetting(ctx, key, value)
}

func (s stoppedSettings) Publish(ctx context.Context, _ audit.Position) error {
	if s.call("send", ctx) != nil {
		return errNoApprover // what the approvers' anchor says of a send that was called off
	}
	return nil
}

// A stop in the middle of a checkpoint is none either, and what fails at the same place
// without a stop is reported.
func TestAStopDuringACheckpoint(t *testing.T) {
	for _, tc := range []stops{{at: "read", fails: true}, {at: "send", fails: true}, {at: "send"}, {at: "store", fails: true}} {
		g, logs := idleGateway(t, household(nil))
		if _, err := g.state.log.Append(t.Context(), decisionEntry()); err != nil {
			t.Fatal(err)
		}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		tc.end = stop
		s := stoppedSettings{g.state.store, tc}
		checkpointer{log: g.state.log, settings: s, anchor: s, now: time.Now, logger: g.logger}.once(ctx)
		if said := complaints(logs.String()); len(said) > 0 || ctx.Err() == nil {
			t.Errorf("%+v, stopped %v: %s", tc.at, ctx.Err(), said)
		}
	}
	for at, says := range map[string]string{"read": "cannot read when the audit log was last anchored", "send": "audit log position not sent outside the device",
		"store": "cannot store when the audit log was anchored"} {
		g, logs := idleGateway(t, household(nil))
		if _, err := g.state.log.Append(t.Context(), decisionEntry()); err != nil {
			t.Fatal(err)
		}
		s := brokenSettings{g.state.store, at}
		checkpointer{log: g.state.log, settings: s, anchor: s, now: time.Now, logger: g.logger}.once(t.Context())
		if said := complaints(logs.String()); len(said) != 1 || !strings.Contains(said[0], says) {
			t.Errorf("%s: %s", at, said)
		}
	}
}

// brokenSettings fail at one of their calls.
type brokenSettings struct {
	settings
	at string
}

func (s brokenSettings) call(name string) error {
	if name == s.at {
		return errors.New("disk full")
	}
	return nil
}

func (s brokenSettings) Setting(context.Context, string) (string, bool, error) {
	return "", false, s.call("read")
}
func (s brokenSettings) SetSetting(context.Context, string, string) error { return s.call("store") }
func (s brokenSettings) Publish(context.Context, audit.Position) error    { return s.call("send") }

// stoppedChannels end the look at the phones when it asks for the phones to choose.
type stoppedChannels struct {
	platform.ChannelDirectory
	stop func()
	err  error
}

func (c stoppedChannels) Resolve(_ context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	out := make([]platform.ChannelStatus, len(chs))
	for i, ch := range chs {
		out[i] = platform.ChannelStatus{Channel: ch, State: platform.ChannelMissing}
	}
	return out, nil
}

func (c stoppedChannels) Channels(context.Context, []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	c.stop()
	return nil, c.err
}

func TestAStopDuringALookAtThePhones(t *testing.T) {
	const says = "phones that can be chosen not looked at"
	for _, stopped := range []bool{true, false} {
		a := household(nil)
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		c := stoppedChannels{ChannelDirectory: a.Offers.Channels, stop: func() {}, err: errors.New("registry unreadable")}
		if stopped {
			c.stop, c.err = stop, context.Canceled
		}
		a.Offers.Channels = c
		g, logs := idleGateway(t, a)
		if err := g.state.approvers.Put(t.Context(), approval.Approver{UserID: ownerID, Devices: []approval.Device{{Channel: ownersPhone, Critical: true}}}, localAdmin); err != nil {
			t.Fatal(err)
		}
		if g.lookAtPhones(ctx) {
			t.Error("the look worked")
		}
		if said := strings.Contains(logs.String(), says); said == stopped {
			t.Errorf("stopped %v: %s", stopped, logs)
		}
	}
}

// The directory's changes: a rename that cannot be stored any more is stored by the next
// start, which reads the directory again.
func TestAStopDuringAChangeOfTheDirectory(t *testing.T) {
	renames := []catalog.Rename{{Old: "lock.a", New: "lock.b"}}
	for _, stopped := range []bool{true, false} {
		logs := &lockedBuffer{}
		ctx, stop := context.WithCancel(t.Context())
		defer stop()
		if stopped {
			stop()
		}
		flood := &floodNotice{now: time.Now, tell: func(context.Context, int) error { return errNoApprover }}
		directoryChanged(ctx, jsonLogger(logs), &fakeCarrier{err: errors.New("interrupted")},
			fakeStorer{err: errors.New("interrupted"), edges: renames, recent: catalog.RenameFloodThreshold + 1}, flood, func() {}, nil)
		for _, text := range []string{"renames not stored", "critical mark not carried", "administrators not told"} {
			if strings.Contains(logs.String(), text) == stopped {
				t.Errorf("stopped %v: %q in the log is %v", stopped, text, !stopped)
			}
		}
	}
}

// leftBoard cannot list what a crash left on it.
type leftBoard struct {
	platform.Board
	asked func()
	left  []string
}

func (b leftBoard) Leftovers(context.Context) ([]string, error) {
	b.asked()
	if b.left == nil {
		return nil, errors.New("not reachable")
	}
	return b.left, nil
}
func (leftBoard) Clear(context.Context, string) error { return errors.New("not reachable") }

// The hints a crash left are removed while the adapter is there; its end calls that off.
func TestAStopWhileTheBellIsCleared(t *testing.T) {
	for says, left := range map[string][]string{"cannot list approval hints left": nil, "approval hint left in Home Assistant not removed": {"a"}} {
		for _, stopped := range []bool{true, false} {
			g, logs := idleGateway(t, household(nil))
			g.parts.Board = leftBoard{asked: func() {
				if stopped {
					g.host.close()
				}
			}, left: left}
			g.clearBells()
			if strings.Contains(logs.String(), says) == stopped {
				t.Errorf("stopped %v: %s", stopped, logs)
			}
		}
	}
}
