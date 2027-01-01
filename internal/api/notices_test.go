// SPDX-License-Identifier: AGPL-3.0-or-later

package api

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/ctwatch"
	"github.com/home-mandate/ha-home-mandate/internal/i18n"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
)

// The announcements to the UI and the log lines for the operator say what happened, and
// only that: an announcement for a list that did not change makes every open page reload,
// a log line about something that did not happen misleads whoever reads it.

// listen subscribes to the announcements like an open event stream; the function it
// returns gives those sent since, as "type" or "type:id".
func (h *harness) listen() func() []string {
	h.t.Helper()
	c, ok := h.srv.hub.add("listener", "")
	if !ok {
		h.t.Fatal("no room for a listener")
	}
	return func() []string {
		var out []string
		for {
			select {
			case data := <-c.send:
				var e event
				_ = json.Unmarshal(data, &e)
				if e.ID != "" {
					e.Type += ":" + e.ID
				}
				out = append(out, e.Type)
			default:
				return out
			}
		}
	}
}

// logLines records the messages of a slog.Logger.
type logLines struct {
	mu       sync.Mutex
	messages []string
}

func (l *logLines) Enabled(context.Context, slog.Level) bool { return true }
func (l *logLines) WithAttrs([]slog.Attr) slog.Handler       { return l }
func (l *logLines) WithGroup(string) slog.Handler            { return l }
func (l *logLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.messages = append(l.messages, r.Message)
	return nil
}

func (l *logLines) count(msg string) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, m := range l.messages {
		if m == msg {
			n++
		}
	}
	return n
}

// recordLog sends the server's log lines to a recorder.
func (h *harness) recordLog() *logLines {
	l := &logLines{}
	h.srv.cfg.Logger = slog.New(l)
	return l
}

const (
	logRevokedEnded = "open approval requests of a revoked agent ended"
	logStopEnded    = "open approval requests ended by the emergency stop"
)

// Ending open approval requests is logged when there were some, never for none: by a
// revoke, a revoke with removal and the emergency stop.
func TestEndedRequestsAreLoggedOnlyWhenThereWereSome(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	first, second := h.admit("First"), h.admit("Second")
	h.ok(http.MethodPost, "/api/agents/revoke", map[string]any{"client_id": first.ClientID}, nil)
	h.ok(http.MethodPost, "/api/agents/remove", map[string]any{"client_id": second.ClientID, "revoke": true}, nil)
	h.ok(http.MethodPut, "/api/emergency-stop", map[string]any{"active": true}, nil)
	h.ok(http.MethodPut, "/api/emergency-stop", map[string]any{"active": false}, nil)
	if n, m := log.count(logRevokedEnded), log.count(logStopEnded); n != 0 || m != 0 {
		t.Errorf("without open requests: logged %d and %d times", n, m)
	}

	h.putApprover(approval.Approver{UserID: adminID, UI: true})
	third := h.admit("Third")
	req := lightRequest(adminID)
	req.ClientID = third.ClientID
	_, done := h.ask(req)
	h.ok(http.MethodPost, "/api/agents/revoke", map[string]any{"client_id": third.ClientID}, nil)
	<-done
	_, done = h.ask(lightRequest(adminID))
	h.ok(http.MethodPut, "/api/emergency-stop", map[string]any{"active": true}, nil)
	<-done
	if n, m := log.count(logRevokedEnded), log.count(logStopEnded); n != 1 || m != 1 {
		t.Errorf("with an open request: logged %d and %d times", n, m)
	}
}

// Withdrawing every token is logged as a warning for the operator.
func TestWithdrawingAllTokensIsLogged(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	h.ok(http.MethodPut, "/api/emergency-stop", map[string]any{"active": true, "revoke_tokens": true}, nil)
	if n := log.count("all agent tokens withdrawn"); n != 1 {
		t.Errorf("logged %d times", n)
	}
}

// Removing an agent announces the mandates only if it touched them; removing everything
// revoked announces the lists only if something was removed, also when only mandates
// were.
func TestRemovalAnnouncesOnlyWhatChanged(t *testing.T) {
	h := newHarness(t)
	listen := h.listen()
	gone := h.admit("Gone")
	h.ok(http.MethodPost, "/api/agents/revoke", map[string]any{"client_id": gone.ClientID}, nil)
	listen()
	h.ok(http.MethodPost, "/api/agents/remove", map[string]any{"client_id": gone.ClientID}, nil)
	if got := listen(); !slices.Equal(got, []string{"agents.changed"}) {
		t.Errorf("removing an agent alone announced %v", got)
	}

	h.ok(http.MethodPost, "/api/revoked/remove", nil, nil) // the revoked mandate of Gone
	listen()
	h.ok(http.MethodPost, "/api/revoked/remove", nil, nil)
	if got := listen(); len(got) != 0 {
		t.Errorf("removing nothing announced %v", got)
	}

	active := h.admit("Active")
	h.ok(http.MethodPost, "/api/mandates/"+h.mandateOf(active.ClientID).ID+"/revoke", nil, nil)
	listen()
	var out wireRemoved
	h.ok(http.MethodPost, "/api/revoked/remove", nil, &out)
	if got := listen(); out.Agents != 0 || out.Mandates != 1 || !slices.Contains(got, "agents.changed") || !slices.Contains(got, "mandates.changed") {
		t.Errorf("removing a mandate alone (%+v) announced %v", out, got)
	}
}

// Hiding a template announces the change of the templates.
func TestHidingATemplateIsAnnounced(t *testing.T) {
	h := newHarness(t)
	listen := h.listen()
	h.ok(http.MethodPut, "/api/templates/hm-read-only/hidden", map[string]any{"hidden": true}, nil)
	if got := listen(); !slices.Equal(got, []string{"templates.changed"}) {
		t.Errorf("announced %v", got)
	}
}

// Applying a template announces each mandate it updated, and no other.
func TestRolloutAnnouncesOnlyUpdatedMandates(t *testing.T) {
	h := newHarness(t)
	a, b := h.admit("Anna"), h.admit("Bob")
	digest := h.saveTemplate(limitTo(7), false)
	ma, mb := h.mandateOf(a.ClientID), h.mandateOf(b.ClientID)
	h.ok(http.MethodPost, "/api/mandates/"+mb.ID+"/revoke", nil, nil)
	listen := h.listen()
	h.ok(http.MethodPost, "/api/templates/voice-assistant/apply", map[string]any{"template_digest": digest, "targets": []any{
		map[string]any{"mandate_id": ma.ID, "base_digest": ma.Digest},
		map[string]any{"mandate_id": mb.ID, "base_digest": mb.Digest},
		map[string]any{"mandate_id": "m-nobody", "base_digest": ma.Digest},
	}}, nil)
	if got := listen(); !slices.Equal(got, []string{"mandates.changed:" + ma.ID}) {
		t.Errorf("announced %v", got)
	}
}

// The audit mode notice names who proposed it by their Home Assistant name, or by their
// ID if Home Assistant has none; a notice that reached a device is not logged as
// unreached, one that reached none is.
func TestAuditModeNoticeNamesTheProposerAndLogsUnreached(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	h.putApprover(approval.Approver{UserID: annaID, Language: "en", Devices: []approval.Device{{Channel: phone("mobile_app_pixel_9")}}})
	voice := h.admit("Voice")
	info, err := h.srv.cfg.Mandates.Get(context.Background(), h.mandateOf(voice.ClientID).ID)
	if err != nil {
		t.Fatal(err)
	}
	doc := []byte(`{"approval":{"approvers":["` + annaID + `"]}}`)
	h.srv.tellApprovers(context.Background(), info, doc, i18n.AuditModeProposedTitle, i18n.AuditModeProposedMessage, adminID)
	h.srv.tellApprovers(context.Background(), info, doc, i18n.AuditModeProposedTitle, i18n.AuditModeProposedMessage, "u-unknown")
	sent := h.home.sent()
	if len(sent) != 2 || !strings.Contains(sent[0], "Markus wants to switch") || !strings.Contains(sent[1], "u-unknown wants to switch") {
		t.Errorf("notifications = %v", sent)
	}
	const unreached = "no approver device reached for the audit mode notice"
	if n := log.count(unreached); n != 0 || log.count("approvers not read for the audit mode notice") != 0 {
		t.Errorf("reached, yet logged: %v", log.messages)
	}
	h.home.set(func(f *testHome) { f.notifyErr = map[string]error{"mobile_app_pixel_9": errPlatform} })
	h.srv.tellApprovers(context.Background(), info, doc, i18n.AuditModeProposedTitle, i18n.AuditModeProposedMessage, adminID)
	if n := log.count(unreached); n != 1 {
		t.Errorf("unreached logged %d times", n)
	}
}

// The deadline of a rollout leaves exactly rolloutReserve: a mandate is still started
// with that much time left, not with less.
func TestNearDeadlineAtTheReserve(t *testing.T) {
	deadline := time.Now().Add(time.Hour)
	ctx, cancel := context.WithDeadline(context.Background(), deadline)
	defer cancel()
	restore := rolloutNow
	t.Cleanup(func() { rolloutNow = restore })
	rolloutNow = func() time.Time { return deadline.Add(-rolloutReserve) }
	if nearDeadline(ctx) {
		t.Error("near the deadline with exactly the reserve left")
	}
	rolloutNow = func() time.Time { return deadline.Add(-rolloutReserve + time.Nanosecond) }
	if !nearDeadline(ctx) {
		t.Error("not near the deadline with less than the reserve left")
	}
}

// A dismissed rename announces the change of the devices; a dismissal that is not
// stored is no success.
func TestDismissedRenameIsAnnounced(t *testing.T) {
	h := newHarness(t)
	voice := h.admit("Voice")
	m := h.mandateOf(voice.ClientID)
	d := rulesDraft(t, rule("r-kitchen", map[string]any{"entity_id": "light.old_kitchen"}, "deny", "turn_on"))
	h.ok(http.MethodPut, "/api/mandates/"+m.ID, update("Voice", d, m.Digest, true), nil)
	h.renames.Hold(catalog.Rename{Old: "light.old_kitchen", New: "light.kitchen"})
	listen := h.listen()
	h.ok(http.MethodPost, "/api/renames/dismiss", map[string]any{"entity_id": "light.kitchen", "formers": []string{"light.old_kitchen"}, "confirm": true}, nil)
	if got := listen(); !slices.Contains(got, "devices.changed") {
		t.Errorf("announced %v", got)
	}
}

// An approval request announced to the UI with readable approvers is not logged as
// announced without them.
func TestAnnouncedRequestIsNotLoggedWhenApproversAreRead(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: adminID, UI: true})
	id, _ := h.ask(lightRequest(adminID))
	log := h.recordLog()
	listen := h.listen()
	for _, o := range h.approvals.Open() {
		if o.ID == id {
			h.srv.announceOpened(o)
		}
	}
	if got := listen(); !slices.Contains(got, "approval.opened") {
		t.Fatalf("announced %v", got)
	}
	if n := log.count("approvers unreadable, request announced without answer in the UI"); n != 0 {
		t.Errorf("logged %d times", n)
	}
}

// The tail of the audit log reports a log it cannot read while it runs, and keeps quiet
// once it was told to stop.
func TestTailReportsAnUnreadableLogOnlyWhileRunning(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	_ = h.st.Close()
	stopped, cancel := context.WithCancel(context.Background())
	cancel()
	h.srv.tail(stopped)
	h.srv.RunTail(stopped)
	if n, m := log.count("reading new audit entries failed"), log.count("reading the audit log failed, retrying"); n != 0 || m != 0 {
		t.Errorf("after the stop: logged %d and %d times", n, m)
	}
	h.srv.tail(context.Background())
	if n := log.count("reading new audit entries failed"); n != 1 {
		t.Errorf("while running: tail logged %d times", n)
	}
	ctx, stop := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() { h.srv.RunTail(ctx); close(done) }()
	deadline := time.Now().Add(testwait.Long)
	for log.count("reading the audit log failed, retrying") == 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	stop()
	<-done
	if log.count("reading the audit log failed, retrying") == 0 {
		t.Error("while running: the start was not reported")
	}
}

// An agent answered after a change whose activity cannot be read keeps its redirect URIs,
// and one without gets an empty list, never null.
func TestAgentAnsweredWithoutActivityKeepsItsRedirectURIs(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	_ = h.st.Close() // activity and mandate cannot be read
	ctx := context.Background()
	with := h.srv.presentAgent(ctx, agent.Agent{ClientID: "hm-client:a", CreatedAt: testStart, RedirectURIs: []string{"https://app.example.org/cb"}})
	without := h.srv.presentAgent(ctx, agent.Agent{ClientID: "hm-client:b", CreatedAt: testStart})
	if !slices.Equal(with.RedirectURIs, []string{"https://app.example.org/cb"}) || without.RedirectURIs == nil || len(without.RedirectURIs) != 0 {
		t.Errorf("redirect URIs = %#v and %#v", with.RedirectURIs, without.RedirectURIs)
	}
	if n := log.count("agent answered without activity and mandate"); n != 2 {
		t.Errorf("answered without activity %d times, want 2", n)
	}
}

// The status that is announced to the UI is reported if it cannot be read, but not once
// whoever asked for it is gone, as the verifier at a stop of the gateway.
func TestAStatusNobodyWaitsForIsNoFailure(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	h.srv.cfg.CT = &fakeCT{statusErr: errors.New("interrupted")}
	const status, monitoring = "system status not announced", "certificate monitoring status unreadable"
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	h.srv.publishSystem(gone)
	h.srv.ct(gone)
	if n, m := log.count(status), log.count(monitoring); n != 0 || m != 0 {
		t.Errorf("nobody waits: logged %d and %d times", n, m)
	}
	late, cancel := context.WithDeadline(context.Background(), time.Unix(0, 0))
	defer cancel()
	h.srv.publishSystem(late)
	h.srv.ct(late)
	if n, m := log.count(status), log.count(monitoring); n != 1 || m != 1 {
		t.Errorf("out of time: logged %d and %d times", n, m)
	}
}

// leftCT is certificate monitoring whose status is read just as the browser goes away.
type leftCT struct {
	*fakeCT
	leave func()
}

func (c leftCT) Status(ctx context.Context) (ctwatch.Status, error) {
	c.leave()
	return ctwatch.Status{}, ctx.Err()
}

// awaitHooks returns once the hook worker has done what was queued before (Server.later).
func (h *harness) awaitHooks() {
	h.t.Helper()
	done := make(chan struct{})
	h.srv.later(func() { close(done) })
	select {
	case <-done:
	case <-time.After(testwait.Long):
		h.t.Fatal("the hook worker does not get to its queue")
	}
}

// A change is announced to every open page as it is, also if the browser that made it went
// away meanwhile.
func TestAChangeIsAnnouncedAfterItsBrowserWentAway(t *testing.T) {
	h := newHarness(t)
	h.putApprover(approval.Approver{UserID: annaID, Language: "en", Devices: []approval.Device{{Channel: phone("mobile_app_pixel_9")}}})
	c, ok := h.srv.hub.add("listener", "")
	if !ok {
		t.Fatal("no room for a listener")
	}
	for _, req := range []struct {
		method, path string
		body         any
	}{
		{http.MethodPut, "/api/emergency-stop", map[string]any{"active": true}},
		{http.MethodPut, "/api/approvers/" + annaID, putBody(nil, true, false, nil)},
		{http.MethodDelete, "/api/approvers/" + annaID, nil},
	} {
		ctx, leave := context.WithCancel(context.Background())
		h.srv.cfg.CT = leftCT{&fakeCT{}, leave}
		h.do(req.method, req.path, req.body, func(r *http.Request) { *r = *r.WithContext(ctx) })
		h.awaitHooks() // an approver's change is announced after its answer
		if ctx.Err() == nil {
			t.Errorf("%s %s read no status", req.method, req.path)
		}
		leave()
		announced := 0
		for len(c.send) > 0 {
			var e event
			_ = json.Unmarshal(<-c.send, &e)
			if e.Type != "system" {
				continue
			}
			announced++
			if e.System == nil || e.System.CT.State != ctActive {
				t.Errorf("%s %s announced %+v", req.method, req.path, e.System)
			}
		}
		if announced != 1 {
			t.Errorf("%s %s announced %d times", req.method, req.path, announced)
		}
	}
}

// The approvers are told of audit mode also if the browser that proposed or confirmed it
// went away; a device that is not reached is logged, also if another one is.
func TestAuditModeIsToldAfterItsBrowserWentAway(t *testing.T) {
	h := newHarness(t)
	log := h.recordLog()
	h.putApprover(approval.Approver{UserID: annaID, Language: "en", Devices: []approval.Device{
		{Channel: phone("mobile_app_pixel_9")}, {Channel: phone("mobile_app_old_phone")}}})
	m := h.mandateOf(h.admit("Voice").ClientID)
	trial := draft(t)
	trial["approval"] = map[string]any{"timeout": "PT2M", "approvers": []any{annaID}}
	trial["enforce"] = false
	var detail wireMandateDetail
	h.ok(http.MethodPut, "/api/mandates/"+m.ID, update("Voice", trial, m.Digest, true), &detail)
	before := len(h.home.sent())
	gone, cancel := context.WithCancel(context.Background())
	cancel()
	h.srv.proposed(gone, m.ID, adminID)
	if n := len(h.home.sent()) - before; n != 2 {
		t.Errorf("proposed: %d devices told, want 2", n)
	}
	h.ok(http.MethodPost, "/api/mandates/"+m.ID+"/audit-mode/confirm", map[string]any{"digest": detail.Pending.Digest}, nil, as(annaID))
	info, err := h.srv.cfg.Mandates.Get(context.Background(), m.ID)
	if err != nil {
		t.Fatal(err)
	}
	h.home.set(func(f *testHome) { f.notifyErr = map[string]error{"mobile_app_old_phone": errPlatform} })
	before = len(h.home.sent())
	h.srv.confirmed(gone, info, annaID)
	if n := len(h.home.sent()) - before; n != 1 {
		t.Errorf("confirmed: %d devices told, want the one that is reached", n)
	}
	if n := log.count("audit mode notice not delivered"); n != 1 {
		t.Errorf("a device not reached: logged %d times", n)
	}
	// A notice that cannot even be made is logged.
	h.srv.proposed(context.Background(), "no-such", adminID)
	h.srv.confirmed(context.Background(), mandate.Info{ID: "no-such"}, adminID)
	if n := log.count("audit mode notice not sent"); n != 2 {
		t.Errorf("a notice without its mandate: logged %d times", n)
	}
}
