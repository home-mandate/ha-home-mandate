// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"context"
	"errors"
	"log/slog"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/audit"
	"github.com/home-mandate/ha-home-mandate/internal/intent"
)

// tokenKeepMargin is how long beyond the approval timeout an expired access token is kept.
const tokenKeepMargin = 15 * time.Minute

// tokenPurgeCutoff is before when expired tokens are deleted: an access token that made
// an approval request is checked again when the answer comes (agent.Store.StillAuthorized),
// up to the approval timeout later, so it is kept that long and a margin.
func tokenPurgeCutoff(now time.Time, approvalTimeout time.Duration) time.Time {
	return now.Add(-approvalTimeout - tokenKeepMargin)
}

// expireLog truncates the audit log to 30 days, counted so that a wrong clock cannot
// wipe it (audit.Log.Expire).
func expireLog(ctx context.Context, log *audit.Log, logger *slog.Logger) {
	n, err := log.Expire(ctx, retention, audit.Actor{Kind: audit.ActorSystem, ID: "retention"})
	switch {
	case errors.Is(err, audit.ErrClockBehind):
		logger.Warn("audit log retention postponed: the clock lies behind the newest entry")
	case err != nil:
		failed(ctx, logger, slog.LevelError, "audit log retention failed", "error", err)
	case n > 0:
		logger.Info("audit log truncated", "entries", n)
	}
}

// expireRemovals runs after the log retention: it deletes the data of removed agents and
// mandates no audit entry refers to any more and removes, as the system, revoked ones no
// entry refers to (removal.Service.Expire).
func expireRemovals(ctx context.Context, s *state, logger *slog.Logger) {
	res, err := s.removal().Expire(ctx)
	if n := len(res.Removed.Agents) + len(res.Removed.Mandates); n > 0 {
		logger.Info("revoked agents and mandates removed", "agents", len(res.Removed.Agents), "mandates", len(res.Removed.Mandates))
	}
	if n := len(res.Purged.Agents) + len(res.Purged.Mandates); n > 0 {
		logger.Info("data of removed agents and mandates deleted", "agents", len(res.Purged.Agents), "mandates", len(res.Purged.Mandates))
	}
	if err != nil {
		failed(ctx, logger, slog.LevelError, "removing revoked agents and mandates failed", "error", err)
	}
}

// expireKeys deletes the idempotency keys of direct actions that are a day old at now
// (intent.Store.ExpireKeys); a lookup ignores them already.
func expireKeys(ctx context.Context, intents *intent.Store, now time.Time, logger *slog.Logger) {
	if _, err := intents.ExpireKeys(ctx, now); err != nil {
		failed(ctx, logger, slog.LevelError, "deleting expired idempotency keys failed", "error", err)
	}
}

// retention truncates the audit log, removes what no entry refers to any more and
// deletes expired tokens, approval requests that ended a day ago and idempotency keys of
// direct actions a day old, at start and then daily.
func (g *gateway) retention(ctx context.Context) {
	for {
		expireLog(ctx, g.state.log, g.logger)
		expireRemovals(ctx, g.state, g.logger)
		if _, err := g.state.journal.Expire(ctx); err != nil {
			failed(ctx, g.logger, slog.LevelError, "deleting ended approval requests failed", "error", err)
		}
		expireKeys(ctx, g.state.intents, time.Now(), g.logger)
		if n, err := g.state.agents.PurgeExpiredTokens(ctx, tokenPurgeCutoff(time.Now(), g.state.cfg.ApprovalTimeout)); err != nil {
			failed(ctx, g.logger, slog.LevelError, "deleting expired tokens failed", "error", err)
		} else if n > 0 {
			g.logger.Info("expired tokens deleted", "tokens", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(retentionEvery):
		}
	}
}

// proposalsEvery is how often proposals of audit mode are checked for their end, so that
// one that expired is recorded close to its end even when nobody opens the UI.
const proposalsEvery = 5 * time.Minute

// expireProposals ends proposals of audit mode that waited 24 hours (mandate.ProposalLifetime),
// at start and then every proposalsEvery.
func (g *gateway) expireProposals(ctx context.Context) {
	for {
		if n, err := g.state.mandates.ExpireProposals(ctx, time.Now()); err != nil {
			failed(ctx, g.logger, slog.LevelError, "ending expired audit mode proposals failed", "error", err)
		} else if n > 0 {
			g.logger.Info("audit mode proposals expired", "proposals", n)
		}
		select {
		case <-ctx.Done():
			return
		case <-time.After(proposalsEvery):
		}
	}
}
