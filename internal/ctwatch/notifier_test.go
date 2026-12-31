// SPDX-License-Identifier: AGPL-3.0-or-later

package ctwatch

import (
	"strings"
	"testing"
	"time"
)

// On a platform without notifications an alarm is not told, and the log says so once; the
// alarm itself stays for the UI and the bell.
func TestAnAlarmWithoutNotificationsLeavesATrace(t *testing.T) {
	h := newHarness(t)
	h.w.cfg.Notifier = nil
	h.spotter.add(foreign("a", t0.Add(-24*time.Hour), t0.Add(60*24*time.Hour)))
	h.round()
	h.round()
	if n := strings.Count(h.logs.String(), "the platform has no notifications, no approver told"); n != 1 {
		t.Errorf("%d lines, log %s", n, h.logs)
	}
	if _, ok := h.ha.bellShows(bellAlarm); !ok {
		t.Error("the bell does not show the alarm")
	}
}
