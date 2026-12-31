// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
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
	// noticeTimeout bounds sending a notice to one device, so that one that does not answer
	// leaves time for the others.
	noticeTimeout = 10 * time.Second
	// markTimeout bounds marking a notice as sent, which the end of an attempt does not stop.
	markTimeout = 2 * time.Second
)

// ErrNoticeUnmarked means a notice arrived, but its row could not be marked: this process
// does not send it again, the next one does.
var ErrNoticeUnmarked = errors.New("approval: a notice that arrived could not be marked")

// noticeLog is what this process knows of the notices beyond the journal's rows.
type noticeLog struct {
	attempt sync.Mutex      // held by Announce: one attempt at a time
	failed  map[string]bool // reached nobody and were logged, by the request's ID; guarded by attempt

	mu   sync.Mutex
	sent map[string]bool // reached a device, but could not be marked
}

// arrived tells whether the notice of id is one that could not be marked.
func (l *noticeLog) arrived(id string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.sent[id]
}

func (l *noticeLog) unmarked(id string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.sent = with(l.sent, id)
}

// owedNotice is a row whose notice is owed.
type owedNotice struct{ id, tag, notified, decision, notice string }

// Announce tries the notices owed: it replaces the notifications of requests a restart
// ended, on every device they went to, by one without buttons and with the same tag: the
// request ended and nothing was executed, or for an execution under way that its outcome is
// unknown and the device should be checked. It goes to the devices the request reached,
// also if their approver was removed since: it replaces a notification whose buttons do
// nothing any more, and names nothing that one did not.
//
// It returns how many notices reached somebody. A notice that reached at least one device
// is not sent again; one that reached none is owed still, for a day after its request
// ended, and the next call tries it again. What goes wrong is a warning at a notice's first
// failure in this process and a debug line afterwards. If ctx ends, the notices not sent
// yet stay owed, without a warning. A notice that arrived and could not be marked is an
// error wrapping ErrNoticeUnmarked; the others are tried nevertheless. With approvers, a
// device of a row without a binding (0.1.x) takes the one its approver's device has now
// (Approvers.BindNotified).
func (j *Journal) Announce(ctx context.Context, n Notifier, approvers *Approvers) (int, error) {
	j.notices.attempt.Lock()
	defer j.notices.attempt.Unlock()
	list, err := j.owed(ctx)
	if err != nil {
		return 0, err
	}
	told := 0
	var unmarked error
	for _, o := range list {
		if ctx.Err() != nil {
			break
		}
		reached := j.notices.arrived(o.id)
		settled := reached
		if !settled {
			if reached, settled = j.tell(ctx, n, approvers, o); reached {
				told++
			}
		}
		if settled {
			unmarked = errors.Join(unmarked, j.mark(ctx, o.id, reached))
		}
	}
	return told, unmarked
}

// owed lists the notices owed, the oldest first. A row that is only not deleted yet
// (Expire) is none.
func (j *Journal) owed(ctx context.Context) ([]owedNotice, error) {
	rs, err := j.db.QueryContext(ctx, `SELECT id, tag, notified, decision, notice FROM approval_journal
		WHERE notice <> '' AND ended_at >= ? ORDER BY created_at, id`, keptSince(j.now()))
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
	again := j.notices.failed[o.id]
	log := func(level slog.Level, msg string, args ...any) {
		if again || ctx.Err() != nil { // an attempt called off is no failure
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
			devices = approvers.reached(ctx, devices, j.logger)
		}
	}
	var d decision
	if err := json.Unmarshal([]byte(o.decision), &d); err != nil {
		log(slog.LevelError, "notice after a restart: journal decision unreadable, the notice names no agent or device", "id", o.id, "error", err)
	}
	for _, dev := range devices {
		if err := j.send(ctx, n, dev, buildNotice(i18n.Pick(dev.Lang), o.notice, d, o.tag)); err != nil {
			log(slog.LevelWarn, "notice after a restart not delivered", "approver", dev.UserID, "notify_service", dev.Address, "error", err)
			continue
		}
		reached = true
	}
	if !reached && ctx.Err() == nil {
		j.notices.failed = with(j.notices.failed, o.id)
	}
	return reached, reached
}

// send sends m to dev within noticeTimeout.
func (j *Journal) send(ctx context.Context, n Notifier, dev Notified, m platform.Message) error {
	ctx, cancel := context.WithTimeout(ctx, j.noticeTimeout)
	defer cancel()
	return n.Send(ctx, dev.Channel, m)
}

// mark notes in the row that the notice of id is settled, also when ctx has ended: else the
// next start would send it again. If it cannot, this process remembers one that reached
// somebody; with nobody to tell, the next attempt finds that again, without a warning.
func (j *Journal) mark(ctx context.Context, id string, reached bool) error {
	ctx, cancel := context.WithTimeout(context.WithoutCancel(ctx), markTimeout)
	defer cancel()
	if _, err := j.db.ExecContext(ctx, `UPDATE approval_journal SET notice = '' WHERE id = ?`, id); err != nil {
		if !reached {
			j.notices.failed = with(j.notices.failed, id)
			return fmt.Errorf("%w: %w", ErrJournal, err)
		}
		j.notices.unmarked(id)
		return fmt.Errorf("%w: %w: %w", ErrNoticeUnmarked, ErrJournal, err)
	}
	return nil
}

// givenUp warns of the notices of ids, which were deleted while they were owed.
func (j *Journal) givenUp(ids []string) {
	n := 0
	for _, id := range ids {
		if !j.notices.arrived(id) {
			n++
		}
	}
	if n > 0 {
		j.logger.Warn("notices after a restart given up: they reached nobody within a day", "notices", n)
	}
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
