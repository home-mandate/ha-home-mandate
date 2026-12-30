// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/config"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
	"github.com/home-mandate/ha-home-mandate/internal/pdp"
	"github.com/home-mandate/spec/ratelimit"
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
		logger.Warn("cannot restore the rate limits from the audit log", "error", err)
		return limiter
	}
	for key, times := range requests {
		limiter.Restore(key, times, maxActionsPerHour)
	}
	return limiter
}

// serve runs the gateway until ctx ends. It refuses to start with a broken audit log
// and ends with exitFailure when Home Assistant rejects the access token.
func serve(ctx context.Context, e env) int {
	ctx, cancel := context.WithCancel(ctx)
	defer cancel() // also stops what a failed start-up already started
	uid, gid := os.Getuid(), os.Getgid()
	// Until the configuration names the log level, errors that stop the start are logged
	// by a bootstrap logger in the same JSON format as everything after (issue #32).
	boot := slog.New(slog.NewJSONHandler(e.stderr, &slog.HandlerOptions{Level: slog.LevelInfo}))
	cfg, err := config.Load(config.Env{Getenv: e.getenv, ReadFile: e.readFile, Stat: e.stat, Unsetenv: e.unsetenv})
	if err != nil {
		boot.Error("invalid configuration", "error", config.Reason(permissionHint(err, uid, gid)))
		return exitFailure
	}
	if cfg, err = appHomeAssistant(ctx, cfg, coreInfo); err != nil {
		if errors.Is(err, config.ErrInvalid) {
			boot.Error("invalid configuration", "error", config.Reason(err))
		} else {
			boot.Error("cannot ask the Supervisor how Home Assistant is reached", "error", err)
		}
		return exitFailure
	}
	s, err := openStore(ctx, cfg.DataDir)
	if ctx.Err() != nil {
		return exitOK // stopped during start-up
	}
	if err != nil {
		boot.Error("cannot open the data store", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	defer s.store.Close()
	s.cfg = cfg
	if err := attachSigner(ctx, s, cfg.DataDir, e.getenv, true); err != nil {
		boot.Error("cannot open the audit checkpoint key", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	logger := slog.New(slog.NewJSONHandler(e.stderr, &slog.HandlerOptions{Level: s.cfg.LogLevel}))
	s.admission.SetLogger(logger)
	if warning := rootWarning(cfg.Mode, uid); warning != "" {
		logger.Warn(warning)
	}

	// A log an earlier version wrote no longer verifies once the audit schema changed
	// (sets of areas): it is archived unchanged next to the database and truncated.
	var archive string
	archived, err := s.log.ArchiveLegacy(ctx, func() (io.WriteCloser, error) {
		w, name, err := newArchive(cfg.DataDir, time.Now())
		archive = name
		return w, err
	}, audit.Actor{Kind: audit.ActorSystem, ID: "upgrade"})
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot archive the audit log of an earlier version", "error", err)
	} else if archived > 0 {
		logger.Warn("audit log of an earlier version archived and truncated", "entries", archived, "archive", archive)
	}
	// A stop signal during start-up cancels ctx and makes the step in progress fail; that
	// is a clean stop, not a failed start.
	r, err := s.log.Verify(ctx)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil || !r.Valid && r.Truncation != audit.TruncationUnanchored {
		logger.Error("audit log is broken, not starting", "broken_at", r.BrokenAt, "truncation", r.Truncation, "error", err)
		return exitFailure
	}
	recordSettings(ctx, s.log, cfg, s.signer, logger)
	if r.Truncation == audit.TruncationUnanchored {
		// Without any checkpoint it cannot be told from a truncation of an old version; the
		// UI shows it as a broken chain.
		logger.Error("audit log beginning deleted without a verified checkpoint", "first_seq", r.FirstSeq)
	}
	n, err := s.log.IndexSearch(ctx)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot index the audit log for the search", "error", err)
		return exitFailure
	}
	if n > 0 {
		logger.Info("audit log indexed for the search", "entries", n)
	}
	// Approval requests a previous process left end before any agent can call.
	s.journal = approval.NewJournal(s.store.DB(), logger)
	err = recoverApprovals(ctx, s.journal, s.log, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot end the approval requests of the previous run, not starting", "error", err)
		return exitFailure
	}
	// Executions a previous process started without recording their end (SPEC-v0
	// section 9): recorded as outcome_unknown before any agent can call.
	s.intents = intent.New(s.store.DB(), logger)
	err = recoverIntents(ctx, s.intents, s.log, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot record the executions of the previous run, not starting", "error", err)
		return exitFailure
	}
	s.cfg.IngressProxy = trustedProxy(ctx, s.cfg, lookupHost, logger)
	g, err := newGatewayForHomeAssistant(ctx, s, logger)
	if ctx.Err() != nil {
		return exitOK
	}
	if err != nil {
		logger.Error("cannot start", "error", permissionHint(err, uid, gid))
		return exitFailure
	}
	return g.run(ctx)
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
	if _, err := journal.Expire(ctx); err != nil {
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
