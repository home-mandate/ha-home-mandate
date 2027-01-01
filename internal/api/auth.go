// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/base64"
	"encoding/binary"
	"errors"
	"net"
	"net/http"
	"net/netip"
	"sync"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// fromProxy tells whether the request comes from the Supervisor (or the configured
// proxy). Only the peer address counts: X-Forwarded-For and Forwarded can be set by
// anyone. Without a valid proxy address nobody is served.
func fromProxy(r *http.Request, proxy netip.Addr) bool {
	host, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil || !proxy.IsValid() {
		return false
	}
	ip, err := netip.ParseAddr(host)
	return err == nil && ip.Unmap() == proxy
}

// requestUser returns the user the platform's frontend named for r (Config.Frontend), only
// in the contract's form (platform.ValidSubject), whatever the adapter says.
func (s *Server) requestUser(r *http.Request) (string, bool) {
	if s.cfg.Frontend == nil {
		return "", false
	}
	user, ok := s.cfg.Frontend.RequestUser(r)
	if !ok || !platform.ValidSubject(user) {
		return "", false
	}
	return user, true
}

// IsAdmin tells whether the person id is an administrator now, for internal/approval as
// well. Whoever is no person is none.
func (s *Server) IsAdmin(ctx context.Context, id string) (bool, error) {
	subject, err := s.subjectOf(ctx, id)
	if errors.Is(err, people.ErrUnknownPerson) {
		return false, nil
	}
	if err != nil {
		return false, err
	}
	return s.people.IsAdmin(ctx, subject)
}

// otherAdmin tells whether there is an administrator besides the person id.
func (s *Server) otherAdmin(ctx context.Context, id string) (bool, error) {
	subject, err := s.subjectOf(ctx, id)
	if err != nil {
		return false, err
	}
	return s.people.OtherAdmin(ctx, subject)
}

// userName returns the name of the person id, nil if unknown or not available.
func (s *Server) userName(ctx context.Context, id string) *string {
	subject, err := s.subjectOf(ctx, id)
	if err != nil {
		if !errors.Is(err, people.ErrUnknownPerson) {
			s.cfg.Logger.Warn("name of a person not read", "user_id", id, "error", err)
		}
		return nil
	}
	return s.accountName(ctx, subject)
}

// accountName returns the name of the platform's account subject, as userName.
func (s *Server) accountName(ctx context.Context, subject string) *string {
	if name, ok := s.people.Name(ctx, subject); ok {
		return &name
	}
	return nil
}

// CSRF tokens (decision U4): HMAC-SHA256 under a key that lives only in this process,
// over the user and a 12-hour period. A token is valid in its period and the next, so
// that it lasts 12 to 24 hours; a restart invalidates all (the UI fetches a new session
// and repeats the write once).
const csrfPeriod = 12 * time.Hour

func (s *Server) csrfToken(user string, at time.Time) string {
	return base64.RawURLEncoding.EncodeToString(s.csrfMAC(user, at.Unix()/int64(csrfPeriod/time.Second)))
}

func (s *Server) csrfMAC(user string, period int64) []byte {
	mac := hmac.New(sha256.New, s.csrfKey)
	var p [8]byte
	binary.BigEndian.PutUint64(p[:], uint64(period))
	mac.Write([]byte("hm-csrf\x00"))
	mac.Write(p[:])
	mac.Write([]byte(user))
	return mac.Sum(nil)
}

// validCSRF compares in constant time with the token of the current and the previous
// period.
func (s *Server) validCSRF(user, token string) bool {
	got, err := base64.RawURLEncoding.DecodeString(token)
	if err != nil || len(got) != sha256.Size {
		return false
	}
	period := s.now().Unix() / int64(csrfPeriod/time.Second)
	ok := subtle.ConstantTimeCompare(got, s.csrfMAC(user, period))
	ok |= subtle.ConstantTimeCompare(got, s.csrfMAC(user, period-1))
	return ok == 1
}

// limits are fixed-window counters per key, e.g. per user and kind of request. They
// bound what one session can cause; the windows are short, so the memory is too.
type limits struct {
	now func() time.Time

	mu      sync.Mutex
	windows map[string]*window
}

type window struct {
	start time.Time
	count int
}

func newLimits(now func() time.Time) *limits {
	return &limits{now: now, windows: map[string]*window{}}
}

// allow counts one request under key and reports whether it is within n per period;
// otherwise it returns the seconds until the window ends.
// room tells whether key's window has room for one more, without counting it.
func (l *limits) room(key string, n int, period time.Duration) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	w, ok := l.windows[key]
	return !ok || now.Sub(w.start) >= period || now.Before(w.start) || w.count < n
}

func (l *limits) allow(key string, n int, period time.Duration) (bool, int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := l.now()
	if len(l.windows) > 10000 { // forget old windows rather than grow without bound
		for k, w := range l.windows {
			if now.Sub(w.start) > time.Hour || now.Before(w.start) {
				delete(l.windows, k)
			}
		}
	}
	w, ok := l.windows[key]
	if !ok || now.Sub(w.start) >= period || now.Before(w.start) {
		w = &window{start: now}
		l.windows[key] = w
	}
	if w.count >= n {
		return false, int((period - now.Sub(w.start) + time.Second - 1) / time.Second)
	}
	w.count++
	return true, 0
}
