// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"net/http"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/platform"
)

// afterSaving answers the candidates once, for the checks before a change is stored; from
// the second time on with then.
type afterSaving struct {
	platform.ChannelDirectory
	asked int
	then  func(context.Context) error
}

func (a *afterSaving) Channels(ctx context.Context, household []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	a.asked++
	if a.asked > 1 {
		return nil, a.then(ctx)
	}
	return a.ChannelDirectory.Channels(ctx, household)
}

// saveWhile changes anna's approver while the adapter answers its second question with then.
func saveWhile(t *testing.T, then func(context.Context) error) (*harness, result) {
	t.Helper()
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: annaID, Devices: []approval.Device{{Channel: phone("mobile_app_pixel_9")}}})
	version, err := h.approvers.Version(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h.channels = &afterSaving{ChannelDirectory: h.channels, then: then}
	h.build()
	body := putBody([]map[string]any{dev("mobile_app_pixel_9", false)}, false, false, "de")
	body["base_version"] = version
	return h, h.do(http.MethodPut, "/api/approvers/"+annaID, body)
}

func (h *harness) wantSaved(r result) {
	h.t.Helper()
	if r.code != http.StatusNoContent || len(r.body) != 0 {
		h.t.Errorf("stored change answered with %d %s", r.code, r.body)
	}
	got, err := h.approvers.List(context.Background())
	if err != nil || len(got) != 1 || got[0].Language != "de" {
		h.t.Errorf("stored = %+v, %v", got, err)
	}
}

// A stored change is never answered as a failure because the list cannot be read after it
// (#314): success without the list, and the log says why.
func TestAStoredChangeWhoseListCannotBeReadIsNoFailure(t *testing.T) {
	h, r := saveWhile(t, func(context.Context) error { return errPlatform })
	h.wantSaved(r)
	if logs := h.logs.String(); !strings.Contains(logs, "approvers not read after a change") {
		t.Errorf("log = %s", logs)
	}
}

// An adapter that hangs after the change does not hold the answer until the browser gives
// up, which would read as not saved as well.
func TestAStoredChangeDoesNotWaitForAnAdapterThatHangs(t *testing.T) {
	var left time.Duration
	h, r := saveWhile(t, func(ctx context.Context) error {
		if until, ok := ctx.Deadline(); ok {
			left = time.Until(until)
		}
		return context.DeadlineExceeded
	})
	h.wantSaved(r)
	if left <= 0 || left > listAfterChangeTimeout {
		t.Errorf("time for the adapter = %v", left)
	}
}

// The announcement of the new status may ask the platform as well: the answer does not wait
// for it.
func TestAStoredChangeDoesNotWaitForTheAnnouncement(t *testing.T) {
	h := newHarness(t)
	release, busy := make(chan struct{}), make(chan struct{})
	h.srv.later(func() { close(busy); <-release }) // what is announced before it takes long
	<-busy
	var asked atomic.Int32
	status := h.srv.cfg.Status
	h.srv.cfg.Status = func() Status { asked.Add(1); return status() }
	h.ok(http.MethodPut, "/api/approvers/"+annaID, putBody(nil, true, false, nil), nil)
	answered := asked.Load()
	announced := make(chan struct{})
	h.srv.later(func() { close(announced) })
	close(release)
	<-announced
	// One more question than until the answer: the announcement came after it.
	if asked.Load() <= answered {
		t.Errorf("status asked %d times until the answer and never after it", answered)
	}
}
