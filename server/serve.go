// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"log/slog"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/home-mandate/spec/ratelimit"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	retention       = 30 * 24 * time.Hour
	retentionEvery  = 24 * time.Hour
	shutdownTimeout = 5 * time.Second
	minWriteTimeout = 60 * time.Second
	approvalSlack   = 30 * time.Second
	bellCleanup     = 10 * time.Second
	// clearDrain bounds the wait on shutdown for removals of notifications of ended
	// approval requests, while Home Assistant's client still runs.
	clearDrain = 2 * time.Second
	// catalogPoll is how often a reconnect looks whether the catalog is back.
	catalogPoll = 500 * time.Millisecond
)

// maxActionsPerHour is the highest rate limit a mandate can set (limits.max_actions_per_hour,
// SPEC-v0 section 3.1). A restore keeps that many requests for each key: enough for any
// limit, and still bounded.
const maxActionsPerHour = 1000

// restoredLimiter returns the rate limiter filled with the requests of the last hour
// from the audit log, so that a restart does not hand every agent a fresh limit
// (SPEC-v0 section 11.2). If the log cannot be read, the limiter starts empty.
func restoredLimiter(ctx context.Context, log *audit.Log, now func() time.Time, logger *slog.Logger) *ratelimit.Limiter {
	limiter := ratelimit.New(now)
	requests, err := log.RequestsSince(ctx, now().Add(-ratelimit.Window), pdp.RateKey)
	if err != nil {
		if ctx.Err() == nil {
			logger.Warn("cannot restore the rate limits from the audit log", "error", err)
		}
		return limiter
	}
	for key, times := range requests {
		limiter.Restore(key, times, maxActionsPerHour)
	}
	return limiter
}

// startFailed logs that err, which kept the gateway from starting, happened at what, with
// the hint for a file this process may not open. Of the settings that cannot be used the
// first is named, and only a file of that one gets the hint.
func startFailed(logger *slog.Logger, what string, err error) int {
	cause := err
	if wrong := (ConfigError{}); errors.As(err, &wrong) && len(wrong) > 0 {
		cause = wrong[0]
	}
	if errors.Is(cause, fs.ErrPermission) {
		err = permissionHint(err, userID(), os.Getgid())
	}
	if errors.Is(err, ErrInvalidConfig) {
		what = "invalid configuration"
	}
	logger.Error(what, "error", reason(err))
	return ExitFailure
}

// reason is the message of a configuration error without the prefix of ErrInvalidConfig,
// for a log line that already says the configuration is invalid. Other errors keep theirs.
func reason(err error) string {
	msg := err.Error()
	if !errors.Is(err, ErrInvalidConfig) {
		return msg
	}
	return strings.TrimPrefix(msg, ErrInvalidConfig.Error()+": ")
}

// errRanAlready: what a gateway opened is closed at the end of its Run.
var errRanAlready = errors.New("the gateway ran already")

// serve runs the gateway until ctx ends (Run).
func (srv *Server) serve(ctx context.Context) int {
	logger := slog.New(slog.NewJSONHandler(srv.stderr, &slog.HandlerOptions{Level: srv.cfg.LogLevel}))
	if srv.ran.Swap(true) {
		return startFailed(logger, "cannot start", errRanAlready)
	}
	cfg, err := srv.cfg.checked()
	if err != nil {
		return startFailed(logger, "invalid configuration", err)
	}
	offers, err := platform.CheckAdapter(srv.adapter)
	if err != nil {
		return startFailed(logger, "cannot start", err)
	}
	s, code := srv.open(ctx, cfg, offers, logger)
	if s == nil {
		return code
	}
	defer s.store.Close()
	if code, ok := s.takeUp(ctx, logger); !ok {
		return code
	}
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // also stops what a failed start-up already started
	g, err := newGateway(ctx, s, srv.adapter, offers, logger)
	if ctx.Err() != nil {
		if g != nil {
			g.closeListeners()
		}
		return ExitOK
	}
	if err != nil {
		return startFailed(logger, "cannot start", err)
	}
	return g.run(ctx)
}

// open opens the database and the key of the audit log's checkpoints; without a state the
// start is over with code.
//
// A stop signal during the start ends ctx and makes the step in progress fail: that is a
// clean stop, not a failed start. So every step here and in takeUp looks at ctx before it
// looks at its error.
func (srv *Server) open(ctx context.Context, cfg Config, offers platform.Parts, logger *slog.Logger) (s *state, code int) {
	of := peopleOf{adapter: srv.adapter.Name()}
	if offers.Channels != nil {
		of.check = guardedChannels{offers.Channels, newGuard(ctx, logger)}.CheckChannel // its error reaches the log
	}
	s, err := openStore(ctx, cfg.DataDir, of)
	if err != nil {
		if ctx.Err() != nil {
			return nil, ExitOK
		}
		return nil, startFailed(logger, "cannot open the data store", err)
	}
	s.cfg, s.program = cfg, srv.program
	err = attachSigner(ctx, s, keyPath(cfg.DataDir, cfg.AuditKeyFile), true)
	if err != nil || ctx.Err() != nil {
		_ = s.store.Close()
		if ctx.Err() != nil {
			return nil, ExitOK
		}
		return nil, startFailed(logger, "cannot open the audit checkpoint key", err)
	}
	s.admission.SetLogger(logger)
	if warning := rootWarning(cfg.InPlatform, userID()); warning != "" {
		logger.Warn(warning)
	}
	return s, ExitOK
}

// takeUp checks the audit log and ends what a previous process left, before any agent can
// call; if it is not ok, the start is over with code.
func (s *state) takeUp(ctx context.Context, logger *slog.Logger) (code int, ok bool) {
	if code, ok := s.checkLog(ctx, logger); !ok {
		return code, false
	}
	// Approval requests a previous process left.
	s.journal = approval.NewJournal(s.store.DB(), logger)
	err := recoverApprovals(ctx, s.journal, s.log, logger)
	if ctx.Err() != nil {
		return ExitOK, false
	}
	if err != nil {
		logger.Error("cannot end the approval requests of the previous run, not starting", "error", err)
		return ExitFailure, false
	}
	// Executions a previous process started without recording their end (SPEC-v0
	// section 9): recorded as outcome_unknown.
	s.intents = intent.New(s.store.DB(), logger)
	err = recoverIntents(ctx, s.intents, s.log, logger)
	if ctx.Err() != nil {
		return ExitOK, false
	}
	if err != nil {
		logger.Error("cannot record the executions of the previous run, not starting", "error", err)
		return ExitFailure, false
	}
	return ExitOK, true
}

// checkLog verifies the audit log and records in it what changed among the settings; if it
// is not ok, the start is over with code.
func (s *state) checkLog(ctx context.Context, logger *slog.Logger) (code int, ok bool) {
	// A log an earlier version wrote no longer verifies once the audit schema changed
	// (sets of areas): it is archived unchanged next to the database and truncated.
	var archive string
	archived, err := s.log.ArchiveLegacy(ctx, func() (io.WriteCloser, error) {
		w, name, err := newArchive(s.cfg.DataDir, time.Now())
		archive = name
		return w, err
	}, audit.Actor{Kind: audit.ActorSystem, ID: "upgrade"})
	if ctx.Err() != nil {
		return ExitOK, false
	}
	if err != nil {
		logger.Error("cannot archive the audit log of an earlier version", "error", err)
	} else if archived > 0 {
		logger.Warn("audit log of an earlier version archived and truncated", "entries", archived, "archive", archive)
	}
	r, err := s.log.Verify(ctx)
	if ctx.Err() != nil {
		return ExitOK, false
	}
	if err != nil || !r.Valid && r.Truncation != audit.TruncationUnanchored {
		logger.Error("audit log is broken, not starting", "broken_at", r.BrokenAt, "truncation", r.Truncation, "error", err)
		return ExitFailure, false
	}
	recordSettings(ctx, s.log, s.cfg, s.signer, logger)
	if r.Truncation == audit.TruncationUnanchored {
		// Without any checkpoint it cannot be told from a truncation of an old version; the
		// UI shows it as a broken chain.
		logger.Error("audit log beginning deleted without a verified checkpoint", "first_seq", r.FirstSeq)
	}
	n, err := s.log.IndexSearch(ctx)
	if ctx.Err() != nil {
		return ExitOK, false
	}
	if err != nil {
		logger.Error("cannot index the audit log for the search", "error", err)
		return ExitFailure, false
	}
	if n > 0 {
		logger.Info("audit log indexed for the search", "entries", n)
	}
	return ExitOK, true
}

// recoverApprovals ends what the approval journal holds of a previous process (SPEC-v0
// section 11.1 item 9): waiting requests as cancelled/interrupted, executions under way
// as failed/outcome_unknown, each with its audit entry; nothing is executed or reopened.
// The approvers are told once Home Assistant is connected (announceRecovered).
func recoverApprovals(ctx context.Context, journal *approval.Journal, log *audit.Log, logger *slog.Logger) error {
	r, err := journal.Recover(ctx, log)
	if err != nil {
		return err
	}
	if r.Interrupted > 0 || r.Unknown > 0 {
		logger.Warn("approval requests ended by the restart", "waiting", r.Interrupted, "executing", r.Unknown)
	}
	if _, err := journal.Expire(ctx); err != nil && ctx.Err() == nil {
		logger.Error("deleting ended approval requests failed", "error", err)
	}
	return nil
}

// recoverIntents records every direct execution a previous process started and did not
// record as failed/outcome_unknown (SPEC-v0 sections 9 and 11.1 item 9); the command may
// have reached Home Assistant, and nothing is repeated.
func recoverIntents(ctx context.Context, intents *intent.Store, log *audit.Log, logger *slog.Logger) error {
	n, err := intents.Recover(ctx, log)
	if err != nil {
		return err
	}
	if n > 0 {
		logger.Warn("executions ended by the restart, outcome unknown", "executions", n)
	}
	return nil
}

// archivePrefix names the archives of audit logs that an earlier version wrote.
const archivePrefix = "audit-archive-"

// syncedFile is a file that is flushed to disk when it is closed.
type syncedFile struct{ *os.File }

func (f syncedFile) Close() error { return errors.Join(f.Sync(), f.File.Close()) }

// newArchive creates the archive file for the audit log in dir, readable only by the
// gateway, and returns it with its name; it never overwrites one.
func newArchive(dir string, now time.Time) (io.WriteCloser, string, error) {
	name := filepath.Join(dir, archivePrefix+now.UTC().Format("20060102T150405Z")+".jsonl")
	f, err := os.OpenFile(name, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return nil, name, fmt.Errorf("create the archive %s: %w", name, err)
	}
	return syncedFile{f}, name, nil
}
