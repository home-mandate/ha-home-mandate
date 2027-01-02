// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"context"
	"log/slog"
	"strconv"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/untrusted"
	"github.com/home-mandate/ha-home-mandate/platform"
)

const (
	// maxIssuerShown and maxNamesShown bound what of a certificate a notification shows;
	// both come from a public log and may have been chosen by an attacker.
	maxIssuerShown = 120
	maxNamesShown  = 200
	dateFormat     = "2006-01-02"
)

// shownNames are the names of a certificate for a human: cleaned, cut, comma-separated.
func shownNames(names []string) string {
	return untrusted.ForNotification(strings.Join(names, ", "), maxNamesShown)
}

func shownIssuer(issuer string) string {
	if s := untrusted.ForNotification(issuer, maxIssuerShown); s != "" {
		return s
	}
	return "?"
}

// certArgs are the placeholders every message about one certificate fills.
func certArgs(name string, c Stored) i18n.Args {
	return i18n.Args{"name": name, "issuer": shownIssuer(c.Issuer), "names": shownNames(c.Names),
		"not_before": c.NotBefore.UTC().Format(dateFormat), "not_after": c.NotAfter.UTC().Format(dateFormat)}
}

// alarmNotice is the message about certificates the household was not told of yet: on the
// first round of a name one inventory, otherwise the first certificate in detail and how
// many more there are.
func (w *Watcher) alarmNotice(lang i18n.Lang, news []decided, first bool, now time.Time) platform.Message {
	head := news[0]
	args := certArgs(w.cfg.Name, head.Stored)
	if first {
		args["count"] = strconv.Itoa(len(news))
		return platform.Message{Title: i18n.T(lang, i18n.CTInventoryTitle, args), Body: i18n.T(lang, i18n.CTInventoryMessage, args)}
	}
	title, message := i18n.CTAlarmTitle, i18n.CTAlarmMessage
	if head.Result == PastExposure {
		title, message = i18n.CTPastTitle, i18n.CTPastMessage
	}
	text := i18n.T(lang, message, args)
	if head.NotBefore.After(now) {
		text += " " + i18n.T(lang, i18n.CTAlarmNotYet, nil)
	}
	if len(news) > 1 {
		text += " " + i18n.T(lang, i18n.CTAlarmMore, i18n.Args{"count": strconv.Itoa(len(news) - 1)})
	}
	return platform.Message{Title: i18n.T(lang, title, args), Body: text}
}

// tellAlarm sends the notice to every device of every approver. Alarms come first in the
// notice, then past exposures. It tells whether the notice is done with: delivered, or
// there was nobody to deliver it to.
func (w *Watcher) tellAlarm(ctx context.Context, news []decided, first bool) bool {
	ordered := make([]decided, 0, len(news))
	for _, r := range []Result{Alarm, PastExposure} {
		for _, d := range news {
			if d.Result == r {
				ordered = append(ordered, d)
			}
		}
	}
	now := w.cfg.Now()
	return w.tellApprovers(ctx, func(lang i18n.Lang) platform.Message { return w.alarmNotice(lang, ordered, first, now) })
}

// tellApprovers sends a notice to every device of every approver, each in their
// language; failures are logged. It tells whether the notice reached a device or there
// was none to try; false means it should be sent again. On a platform without
// notifications there is nothing to try again: the log says that nobody was told.
func (w *Watcher) tellApprovers(ctx context.Context, notice func(i18n.Lang) platform.Message) bool {
	if w.cfg.Approvers == nil {
		return true
	}
	if w.cfg.Notifier == nil {
		w.cfg.Logger.Warn("certificate monitoring: the platform has no notifications, no approver told; the UI shows it")
		return true
	}
	approvers, err := w.cfg.Approvers.List(ctx)
	if err != nil {
		w.failed(ctx, slog.LevelError, "certificate monitoring: approvers unreadable, nobody told", "error", err)
		return false
	}
	link := w.link()
	reached, tried, unclear := 0, 0, false
	for _, a := range approvers {
		if own, err := w.ownAccount(ctx, a.UserID); own || err != nil {
			unclear = unclear || err != nil // told once it can be said who they are
			continue
		}
		n := notice(w.language(a))
		n.Link = link
		for _, d := range a.Devices {
			tried++
			if err := w.cfg.Notifier.Send(ctx, d.Channel, n); err != nil {
				w.failed(ctx, slog.LevelWarn, "certificate monitoring: notification not delivered", "approver", a.UserID, "notify_service", d.Channel.Address, "error", err)
				continue
			}
			reached++
		}
	}
	if reached == 0 {
		w.failed(ctx, slog.LevelWarn, "certificate monitoring: no approver's device reached; the hint on the platform and the UI show it")
	}
	return reached > 0 || tried == 0 && !unclear
}

func (w *Watcher) language(a approval.Approver) i18n.Lang {
	if l, ok := i18n.Parse(a.Language); ok {
		return l
	}
	return w.cfg.Language()
}

// isOwnAccount tells whether person is Home-Mandate's own account on the platform, which is
// never told and never confirms. Someone of whom that cannot be told is taken for it (fail
// closed).
func (w *Watcher) isOwnAccount(ctx context.Context, person string) bool {
	own, err := w.ownAccount(ctx, person)
	return own || err != nil
}

// ownAccount is isOwnAccount with the error, logged, that it cannot be told.
func (w *Watcher) ownAccount(ctx context.Context, person string) (bool, error) {
	if w.cfg.ServiceUser == nil {
		return false, nil
	}
	own, err := w.cfg.Approvers.HoldsLogin(ctx, person, w.cfg.ServiceUser())
	if err != nil {
		w.failed(ctx, slog.LevelError, "certificate monitoring: not known whether an approver is Home-Mandate's own account, taken as it",
			"user_id", person, "error", err)
	}
	return own, err
}

func (w *Watcher) link() string {
	if w.cfg.Link == nil {
		return ""
	}
	link := w.cfg.Link()
	if !platform.ValidLink(link) {
		return ""
	}
	return link
}

// ringAlarm keeps Home Assistant's bell in step with the alarms: shown with their count
// while there is one, taken back when there is none; nothing is sent while the count
// stays, so a bell someone dismissed comes back only with a change.
func (w *Watcher) ringAlarm(ctx context.Context, alarms int) {
	if w.cfg.Bell == nil {
		return
	}
	w.mu.Lock()
	shown := w.bellAlarms
	w.mu.Unlock()
	if shown == alarms {
		return
	}
	var err error
	if alarms > 0 {
		lang := w.cfg.Language()
		args := i18n.Args{"name": w.cfg.Name, "count": strconv.Itoa(alarms)}
		err = w.cfg.Bell.Ring(ctx, bellAlarm, platform.Message{Title: i18n.T(lang, i18n.CTBellTitle, nil), Body: i18n.T(lang, i18n.CTBellMessage, args)})
	} else {
		err = w.cfg.Bell.Clear(ctx, bellAlarm)
	}
	if err != nil {
		w.failed(ctx, slog.LevelWarn, "certificate monitoring: hint on the platform not updated", "error", err)
		return
	}
	w.mu.Lock()
	w.bellAlarms = alarms
	w.mu.Unlock()
}
