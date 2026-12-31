// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"log/slog"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// Notices owed to the approvers after a restart, as in the notice column.
const (
	noticeInterrupted = "interrupted"
	noticeUnknown     = "outcome_unknown"
)

const (
	// noticeTimeout bounds what one notice may take, so that a device that does not answer
	// leaves time for the others.
	noticeTimeout = 10 * time.Second
	// markTimeout bounds marking a notice as sent, which the end of an attempt does not stop.
	markTimeout = 2 * time.Second
)

// noticeLog is what this process knows of the notices beyond the journal's rows.
type noticeLog struct {
	mu     sync.Mutex      // held by Announce: one attempt at a time
	failed map[string]bool // reached nobody and were logged, by the request's ID
	sent   map[string]bool // reached a device, but could not be marked
}

// owedNotice is a row whose notice is owed.
type owedNotice struct{ id, tag, notified, decision, notice string }

// Announce tries the notices owed: it replaces the notifications of requests a restart
// ended, on every device they went to, by one without buttons and with the same tag: the
// request ended and nothing was executed, or for an execution under way that its outcome is
// unknown and the device should be checked. It returns how many notices reached somebody. A
// notice that reached at least one device is not sent again; one that reached none is owed
// still, and the next call tries it again. What goes wrong is a warning at a notice's first
// failure in this process and a debug line afterwards. If ctx ends, the notices not sent
// yet stay owed, without a warning. With approvers, a device of a row without a binding
// (0.1.x) takes the one its approver's device has now (Approvers.BindNotified).
func (j *Journal) Announce(ctx context.Context, n Notifier, approvers *Approvers) (int, error) {
	j.notices.mu.Lock()
	defer j.notices.mu.Unlock()
	list, err := j.owed(ctx)
	if err != nil {
		return 0, err
	}
	told := 0
	for _, o := range list {
		if ctx.Err() != nil {
			break
		}
		settled := j.notices.sent[o.id]
		if !settled {
			var reached bool
			if reached, settled = j.tell(ctx, n, approvers, o); reached {
				told++
			}
		}
		if !settled {
			continue
		}
		if err := j.mark(ctx, o.id); err != nil {
			return told, err
		}
	}
	return told, nil
}

// owed lists the notices owed, the oldest first.
func (j *Journal) owed(ctx context.Context) ([]owedNotice, error) {
	rs, err := j.db.QueryContext(ctx, `SELECT id, tag, notified, decision, notice FROM approval_journal WHERE notice <> '' ORDER BY created_at, id`)
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	defer rs.Close()
	var list []owedNotice
	for rs.Next() {
		var o owedNotice
		if err := rs.Scan(&o.id, &o.tag, &o.notified, &o.decision, &o.notice); err != nil {
			return nil, fmt.Errorf("%w: %w", ErrJournal, err)
		}
		list = append(list, o)
	}
	if err := rs.Err(); err != nil {
		return nil, fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return list, nil
}

// tell sends the notice o to its devices and reports whether it reached one, and whether it
// is settled: also with nobody readable to tell, as the error logged is the only trace then
// and the notice is not kept for ever.
func (j *Journal) tell(ctx context.Context, n Notifier, approvers *Approvers, o owedNotice) (reached, settled bool) {
	attempt := ctx
	ctx, cancel := context.WithTimeout(ctx, noticeTimeout)
	defer cancel()
	again := j.notices.failed[o.id]
	log := func(level slog.Level, msg string, args ...any) {
		if again || attempt.Err() != nil { // an attempt called off is no failure
			level = slog.LevelDebug
		}
		j.logger.Log(ctx, level, msg, args...)
	}
	devices, err := decodeNotified([]byte(o.notified))
	if err != nil {
		log(slog.LevelError, "notice after a restart: journal devices unreadable, those that can be read are told", "id", o.id, "error", err)
	}
	if len(devices) == 0 {
		return false, true
	}
	if approvers != nil {
		if devices, err = approvers.BindNotified(ctx, devices); err != nil {
			log(slog.LevelWarn, "notice after a restart: approvers not read, devices without a phone get none", "id", o.id, "error", err)
		}
		if again {
			devices = approvers.reached(ctx, devices)
		}
	}
	var d decision
	if err := json.Unmarshal([]byte(o.decision), &d); err != nil {
		log(slog.LevelError, "notice after a restart: journal decision unreadable, the notice names no agent or device", "id", o.id, "error", err)
	}
	for _, dev := range devices {
		if err := n.Send(ctx, dev.Channel, buildNotice(i18n.Pick(dev.Lang), o.notice, d, o.tag)); err != nil {
			log(slog.LevelWarn, "notice after a restart not delivered", "approver", dev.UserID, "notify_service", dev.Address, "error", err)
			continue
		}
		reached = true
	}
	if !reached && attempt.Err() == nil {
		j.notices.failed = with(j.notices.failed, o.id)
	}
	return reached, reached
}

// mark notes in the row that the notice of id is settled, also when ctx has ended: else the
// next start would send it again. If it cannot, this process remembers it.
func (j *Journal) mark(ctx context.Context, id string) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	if _, err := j.db.ExecContext(ctx, `UPDATE approval_journal SET notice = '' WHERE id = ?`, id); err != nil {
		j.notices.sent = with(j.notices.sent, id)
		return fmt.Errorf("%w: %w", ErrJournal, err)
	}
	return nil
}

// with is set with id in it.
func with(set map[string]bool, id string) map[string]bool {
	if set == nil {
		set = map[string]bool{}
	}
	set[id] = true
	return set
}

// buildNotice is the message that replaces a request's after a restart.
func buildNotice(lang i18n.Lang, notice string, d decision, tag string) platform.Message {
	agentName, device, action := "", "", ""
	if d.Agent != nil {
		agentName = sanitize(d.Agent.DisplayName, maxName)
	}
	if d.Request != nil {
		device, action = sanitize(cmp.Or(d.Device, d.Request.Resource.EntityID), maxName), i18n.ActionName(lang, d.Request.Action)
	}
	args := i18n.Args{"agent": agentName, "device": device, "action": action}
	if notice == noticeUnknown {
		return platform.Message{Title: i18n.T(lang, i18n.ApprovalUnknownTitle, args), Body: i18n.T(lang, i18n.ApprovalUnknownMessage, args), Key: tag}
	}
	return platform.Message{Title: i18n.T(lang, i18n.ApprovalInterruptedTitle, args), Body: i18n.T(lang, i18n.ApprovalInterruptedMessage, args), Key: tag}
}
