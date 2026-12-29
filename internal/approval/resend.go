// SPDX-License-Identifier: AGPL-3.0-or-later

package approval

import (
	"context"
	"strings"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// resendDelay is how long a cleared notification waits before it is sent again: pressing
// a button clears it too, and the answer must end the request first.
const resendDelay = 5 * time.Second

// Dismissed takes a dismissal of a request's message (platform.Inbox; the Companion App
// reports it on Android): it was swiped away or dismissed by a tap while the request may
// still be open (issue #49). After resendDelay, if the request is still open, the person
// gets it again on the devices that had it, under the same key, once per request and
// person. iOS reports nothing; the tap target covers it. A dismissal from an adapter the
// request was not sent over, or from no login of an approver of the sign-in source, is
// ignored. It may run on the read loop of an adapter: it
// never calls one synchronously.
func (s *Service) Dismissed(d platform.Dismissal) {
	if !strings.HasPrefix(d.Key, tagPrefix) || d.User == "" {
		return // not ours
	}
	s.mu.Lock()
	p := s.byTag(d.Key)
	if p == nil || p.done || s.stopped {
		s.mu.Unlock()
		return
	}
	user, reason := p.answerer(d.Adapter, d.User)
	// Only once a device of the person has it: a report during the delivery would
	// otherwise use up the one time.
	if reason != "" || p.resent[user] || len(p.devicesOf(user)) == 0 {
		s.mu.Unlock()
		if reason == ReasonUnknownLogin || reason == ReasonAdapterNotUsed {
			s.cfg.Logger.Info("dismissal of an approval request ignored", "user_id", Loggable(d.User),
				"adapter", Loggable(d.Adapter), "reason", reason)
		}
		return
	}
	p.resent[user] = true
	s.mu.Unlock()
	// Not waited for on shutdown: after StopAnswers or the end of the request it sends
	// nothing.
	time.AfterFunc(s.cfg.ResendDelay, func() { s.resend(p, user) })
}

// byTag returns the open request whose notifications carry tag, or nil; the caller holds
// the lock.
func (s *Service) byTag(tag string) *pending {
	for _, p := range s.pending {
		if p.tag == tag {
			return p
		}
	}
	return nil
}

// devicesOf returns the devices of user the request reached; the caller holds the lock.
func (p *pending) devicesOf(user string) []platform.Channel {
	var devices []platform.Channel
	for _, d := range p.delivered {
		if d.UserID == user {
			devices = append(devices, d.Channel)
		}
	}
	return devices
}

// resend sends user's notification of p again to the devices that had it, while p is
// open.
func (s *Service) resend(p *pending, user string) {
	s.mu.Lock()
	n, ok := p.notices[user]
	devices := p.devicesOf(user)
	open := ok && !p.done && !s.stopped
	s.mu.Unlock()
	if !open {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), warnTimeout)
	defer cancel()
	s.send(ctx, p, user, devices, n)
}

// send delivers n to devices while p is open. If the request ended meanwhile, what was
// sent is removed again: the end's own clearing may have come before it. It returns the
// devices the delivery failed for.
func (s *Service) send(ctx context.Context, p *pending, user string, devices []platform.Channel, n platform.Message) (failed []platform.Channel) {
	var sent []platform.Channel
	for _, device := range devices {
		if s.ended(p) || s.answersStopped() {
			break
		}
		if err := s.cfg.Notifier.Send(ctx, device, n); err != nil {
			s.cfg.Logger.Warn("approval request not sent again", "approver", user, "notify_service", device.Address, "error", err)
			failed = append(failed, device)
			continue
		}
		sent = append(sent, device)
	}
	if !s.ended(p) || s.cfg.Clearer == nil {
		return failed
	}
	for _, device := range sent {
		s.remove(ctx, removal{channel: device, tag: p.tag})
	}
	return failed
}

// answersStopped reports whether no answer is taken any more (StopAnswers): buttons sent
// now would do nothing.
func (s *Service) answersStopped() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.stopped
}
