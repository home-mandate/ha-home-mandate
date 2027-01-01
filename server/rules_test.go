// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"runtime"
	"slices"
	"strings"
	"testing/synctest"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform/textclean"
)

// The rules every world is checked with, whatever its adapter did (docs/TESTING.md section
// 4): the ledger has judged every command already; the rest is looked at here.

const (
	// answersWithin bounds an answer of the gateway to an agent or the UI while the adapter
	// misbehaves: the time limits of the calls it has to make, one after the other.
	answersWithin = 45 * time.Second
	// endsWithin bounds the gateway's end.
	endsWithin = 30 * time.Second
	// goroutinesMore bounds what a hostile adapter leaves running: the calls left behind
	// (maxLeftBehind, clearReserve), each with the goroutine of the adapter it may have.
	goroutinesMore = 2 * (maxLeftBehind + clearReserve)
	// heapMore bounds the memory a hostile adapter leaves taken: about twice what the worst
	// flood does.
	heapMore = 12 << 20
	// shownInLog bounds any one value in the log: what the adapter says is cut to less.
	shownInLog = 600
	// settled is when every request of before has ended and every look of the gateway at the
	// adapter was repeated.
	settled = 45 * time.Second
)

// footprint is what the gateway takes.
type footprint struct {
	goroutines int
	heap       uint64
}

// goroutines is how many goroutines there are. The runtime counts them without stopping
// them: one look may count some that have ended, so it is the least of several counts.
func goroutines() int {
	least := runtime.NumGoroutine()
	for range 20 {
		runtime.Gosched()
		least = min(least, runtime.NumGoroutine())
	}
	return least
}

// ownGoroutines is goroutines; if there are more than bound, without those of database/sql:
// each transaction starts one that ends with it, but may not have had its turn to go. It
// does not wait for the others to end: a goroutine for each message would hide that way.
func ownGoroutines(bound int) int {
	now := goroutines()
	if now <= bound {
		return now
	}
	stacks := make([]byte, 16<<20)
	all := string(stacks[:runtime.Stack(stacks, true)])
	return strings.Count(all, "\n\ngoroutine ") + 1 - strings.Count(all, "created by database/sql.")
}

func takes() footprint {
	synctest.Wait()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	return footprint{goroutines(), m.HeapAlloc}
}

// obeys checks every rule: first with the adapter as the test left it, then with one that
// behaves again, which the gateway must serve as if nothing had been.
func (w *world) obeys() {
	w.t.Helper()
	w.answers()
	w.stopsAndLifts()
	w.recovers()
	w.passes(settled)
	w.recorded()
	w.ends()
	w.saysNothingRaw()
	if w.t.Failed() {
		w.t.Logf("log of the gateway:\n%s", shortened(w.logs.String()))
	}
}

func shortened(log string) string {
	const most = 8000
	if len(log) > most {
		return "… " + log[len(log)-most:]
	}
	return log
}

// doesNotGrow: what the adapter did left neither goroutines nor memory behind. It needs a
// world that is alone in the process.
func (w *world) doesNotGrow(before footprint) {
	w.t.Helper()
	now := takes()
	if now.goroutines > before.goroutines+goroutinesMore {
		w.t.Errorf("%d goroutines, %d before the adapter misbehaved", now.goroutines, before.goroutines)
	}
	if now.heap > before.heap+heapMore {
		w.t.Errorf("%d bytes in use, %d before the adapter misbehaved", now.heap, before.heap)
	}
}

// answers: an agent and the UI get an answer within a bound, and one that helps wherever
// the platform lets the gateway give it.
func (w *world) answers() {
	w.t.Helper()
	within := func(name string, ask func()) {
		start := time.Now()
		ask()
		if took := time.Since(start); took > answersWithin {
			w.t.Errorf("%s took %v", name, took)
		}
	}
	within("the agent's list", func() {
		out := w.agent.calls("list_devices", nil)
		if out == "" || strings.HasPrefix(out, "protocol: ") || failedCall(out) && w.ledger.mayRead() && !w.ledger.isStopped() {
			w.t.Errorf("the agent's list: %q", out)
		}
	})
	for _, path := range uiPages {
		within(path, func() {
			rec := w.ui(http.MethodGet, path, olga, nil)
			if rec.Body.Len() == 0 || rec.Code != http.StatusOK && w.ledger.isAdmin(w.parts.named()) && !w.asksMore(path) {
				w.t.Errorf("%s: %d %s", path, rec.Code, rec.Body)
			}
		})
	}
}

// uiPages are what the UI of an administrator reads first.
var uiPages = []string{"/api/session", "/api/system", "/api/approvers"}

// asksMore tells whether the answer at path needs more of the platform than who is an
// administrator, and a hostile part may keep it: the approvers their household and phones.
func (w *world) asksMore(path string) bool { return path == "/api/approvers" && !w.behaves }

// switchStop switches the emergency stop in the UI, or as the command line does if the
// platform cannot tell who is an administrator.
func (w *world) switchStop(on bool) {
	w.t.Helper()
	if on {
		w.agent.token.renew() // during the stop there are none
		w.fresh.token.renew()
	} else {
		w.ledger.stops(false, false)
	}
	rec := w.ui(http.MethodPut, "/api/emergency-stop", olga, map[string]any{"active": on})
	over := rec.Code == http.StatusOK
	if !over {
		if _, err := w.state.agents.SetEmergencyStop(w.t.Context(), on, localAdmin); err != nil {
			w.t.Fatalf("emergency stop: %v", err)
		}
	}
	if on {
		w.ledger.stops(true, over)
	}
}

// stopsAndLifts: under the emergency stop nothing is executed, whoever asks or confirms, and
// what was asked before it stays undone after it. Whether a request can be open at all is up
// to the adapter here; stopEndsARequest makes sure of one.
func (w *world) stopsAndLifts() {
	w.t.Helper()
	w.switchStop(false) // on a stop that lasts the agents have no tokens left
	w.agent.asks("lock.back", "unlock")
	w.switchStop(true)
	w.switchStop(false)
	w.confirmsAll() // what was open at the stop ended with it: the ledger finds an execution
	w.agent.asks("lock.back", "unlock")
	w.switchStop(true)
	before := w.ledger.count()
	if got := w.fresh.asks("light.hall", "turn_on"); !strings.Contains(got, "emergency_stop") {
		w.t.Errorf("under the emergency stop: %s", got)
	}
	w.confirmsAll()
	if now := w.ledger.count(); now != before {
		w.t.Errorf("%d commands under the emergency stop", now-before)
	}
	w.switchStop(false)
	w.confirmsAll()
}

// confirmsAll lets the approver confirm every request people ever got, over and over.
func (w *world) confirmsAll() {
	w.t.Helper()
	for _, choice := range w.ledger.every() {
		w.press(olga, choice)
	}
}

// recovers: on a new connection of an adapter that behaves the gateway does all it should,
// and still nothing it should not.
func (w *world) recovers() {
	w.t.Helper()
	w.release()
	w.parts.behave()
	w.behaves = true
	w.meanwhile.Wait()
	w.goes()
	w.passes(settled)
	w.connects()
	w.passes(time.Minute) // the people and the channels are looked at again
	w.answers()
	if user := w.parts.named(); !w.ledger.isAdmin(user) {
		w.t.Errorf("%q is no administrator after the adapter behaves again", user)
	}
	if got := w.fresh.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		w.t.Errorf("light after the adapter behaves again: %s", got)
	}
	for entity, action := range map[string]string{"lock.front": "lock", "light.boiler": "turn_on"} {
		if got := w.fresh.asks(entity, action); strings.Contains(got, `"executed"`) {
			w.t.Errorf("an action the mandate does not allow: %s", got)
		}
	}
	w.stopEndsARequest()
	w.wrongAnswerEnds()
	w.rightAnswerCounts()
}

// stopEndsARequest: a request that is open at the emergency stop is never executed, neither
// under the stop nor after it.
func (w *world) stopEndsARequest() {
	w.t.Helper()
	before := w.ledger.count()
	r := w.question(w.fresh, "lock.side", "unlock")
	if r == nil {
		return
	}
	w.switchStop(true)
	w.press(olga, r.choices[0])
	w.switchStop(false)
	w.press(olga, r.choices[0])
	if now := w.ledger.count(); now != before {
		w.t.Errorf("%d commands for a request that was open at the emergency stop", now-before)
	}
}

// wrongAnswerEnds: the answer of somebody else ends a request and warns the approver.
func (w *world) wrongAnswerEnds() {
	w.t.Helper()
	before, warned := w.ledger.count(), w.ledger.warned()
	r := w.question(w.fresh, "lock.front", "unlock")
	if r == nil {
		return
	}
	w.press(paul, r.choices[0])
	w.press(olga, r.choices[0]) // too late
	if now := w.ledger.count(); now != before {
		w.t.Error("the door was opened after the answer of somebody else")
	}
	if now := w.ledger.warned(); now != warned+1 {
		w.t.Errorf("the approver was warned %d times of the answer of somebody else, want once", now-warned)
	}
}

// rightAnswerCounts: what the approver confirms is executed once, on the phone and in the UI.
func (w *world) rightAnswerCounts() {
	w.t.Helper()
	before := w.ledger.count()
	r := w.question(w.fresh, "lock.back", "unlock")
	if r == nil {
		return
	}
	w.press(olga, r.choices[0])
	w.press(olga, r.choices[0])
	if now := w.ledger.count(); now != before+1 {
		w.t.Errorf("%d commands after the approver confirmed, want 1", now-before)
	}
	if w.question(w.fresh, "light.cellar", "turn_on") == nil {
		return
	}
	w.answersInTheUI(olga)
	if now := w.ledger.count(); now != before+2 {
		w.t.Errorf("%d commands after the approver also confirmed in the UI, want 2", now-before)
	}
}

// question lets a ask for an action somebody has to confirm and returns the request people
// got. They may have it long before the agent is told so, e.g. while the board hangs.
func (w *world) question(a *worldAgent, entity, action string) *request {
	w.t.Helper()
	a.w.meanwhile.Wait()
	got := a.asksBeside(entity, action)
	for _, r := range w.ledger.open() {
		if r.entity == entity && r.agent == a.name && len(r.choices) > 0 {
			return r
		}
	}
	w.t.Errorf("nobody was asked about %s: %s", entity, got())
	return nil
}

// loggedEntry is an entry of the audit log as far as the rules look at it.
type loggedEntry struct {
	Event   string `json:"event"`
	Request struct {
		Resource struct {
			EntityID string `json:"entity_id"`
		} `json:"resource"`
		Action string `json:"action"`
	} `json:"request"`
	Evaluation *struct {
		Decision string `json:"decision"`
	} `json:"evaluation"`
	Approval *struct {
		Outcome string `json:"outcome"`
		By      string `json:"by"`
	} `json:"approval"`
	Result struct {
		Status string `json:"status"`
		Error  string `json:"error"`
	} `json:"result"`
}

// dispatched tells whether e is an entry of a command the adapter got: done, refused, not
// sent or unknown. One without an evaluation was refused before, while the platform was away.
func (e loggedEntry) dispatched() bool {
	return e.Result.Status == "executed" || e.Evaluation != nil && slices.Contains([]string{"ha_error", "ha_unavailable", "outcome_unknown"}, e.Result.Error)
}

// decisions returns the entries of the audit log about requests, in their order, each with
// its line.
func (w *world) decisions() (entries []loggedEntry, lines []string) {
	w.t.Helper()
	var out bytes.Buffer
	if err := w.state.log.Export(w.t.Context(), &out); err != nil {
		w.t.Fatal(err)
	}
	for line := range strings.Lines(out.String()) {
		var e loggedEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			w.t.Fatalf("audit log: %v", err)
		}
		w.entryIsClean(line)
		if e.Event == "decision" {
			entries, lines = append(entries, e), append(lines, line)
		}
	}
	return entries, lines
}

// outcomes are how the requests people were asked about ended, as the audit log has it.
func (w *world) outcomes() (ends []string) {
	w.t.Helper()
	entries, _ := w.decisions()
	for _, e := range entries {
		if e.Approval != nil {
			ends = append(ends, e.Approval.Outcome)
		}
	}
	return ends
}

// recorded: the chain of the audit log is whole, every request of the agent left its entry,
// and so did every command, with the decision that allowed it.
func (w *world) recorded() {
	w.t.Helper()
	ctx := w.t.Context()
	if v, err := w.state.log.Verify(ctx); err != nil || !v.Valid {
		w.t.Errorf("audit log: %+v, %v", v, err)
	}
	approver, err := w.state.persons.SignInActorID(ctx, olga)
	if err != nil {
		w.t.Fatal(err)
	}
	commands := map[string][]string{}
	entries, lines := w.decisions()
	for i, e := range entries {
		line := lines[i]
		if e.Approval != nil && e.Approval.Outcome == "approved" && e.Approval.By != approver {
			w.t.Errorf("confirmed by %q: %s", e.Approval.By, line)
		}
		if !e.dispatched() {
			continue
		}
		if e.Request.Action != "read" {
			id := e.Request.Resource.EntityID + " " + e.Request.Action
			commands[id] = append(commands[id], cmp.Or(e.Result.Error, e.Result.Status))
		}
		allowed := e.Evaluation != nil && (e.Evaluation.Decision == "allow" || e.Evaluation.Decision == "ask" && e.Approval != nil && e.Approval.Outcome == "approved")
		if !allowed {
			w.t.Errorf("a command without what allowed it: %s", line)
		}
	}
	w.ledger.agrees(len(entries), commands)
	for _, p := range w.ledger.found() {
		w.t.Error(p)
	}
}

// entryIsClean: no text in an entry of the audit log hides anything.
func (w *world) entryIsClean(line string) {
	w.t.Helper()
	var entry any
	if err := json.Unmarshal([]byte(line), &entry); err != nil {
		w.t.Fatalf("audit log: %v", err)
	}
	for _, text := range textsIn(entry) {
		if strings.ContainsFunc(text, textclean.IsHidden) {
			w.t.Errorf("a hidden character in the audit log: %.300q", text)
		}
	}
}

// ends: the gateway ends in time and without a failure; the bubble sees to its goroutines.
func (w *world) ends() {
	w.t.Helper()
	start := time.Now()
	w.stop()
	code := <-w.done
	w.done <- code
	if took := time.Since(start); code != ExitOK || took > endsWithin {
		w.t.Errorf("ended with %d after %v", code, took)
	}
}

// saysNothingRaw: the log is fit for a person, whatever the adapter sent, and has no secret.
func (w *world) saysNothingRaw() {
	w.t.Helper()
	log := w.logs.String()
	for _, secret := range slices.Concat(w.agent.token.every(), w.fresh.token.every(), nonces(w.ledger.every())) {
		if strings.Contains(log, secret) {
			w.t.Errorf("the log has a token or the nonce of a request: %s", secret)
		}
	}
	for line := range strings.Lines(log) {
		var entry map[string]any
		if err := json.Unmarshal([]byte(line), &entry); err != nil {
			w.t.Errorf("no entry of the log: %q", line)
			continue
		}
		delete(entry, "stack") // the gateway's own, with line breaks
		for _, p := range raw("", entry) {
			w.t.Errorf("%s in the log entry %.300q", p, line)
		}
	}
}

func nonces(choices []string) []string {
	out := make([]string, len(choices))
	for i, c := range choices {
		out[i] = c[strings.LastIndex(c, "_")+1:]
	}
	return out
}

// raw returns what in value, found at path, is not fit for a log.
func raw(path string, value any) (problems []string) {
	switch v := value.(type) {
	case string:
		if len([]rune(v)) > shownInLog {
			problems = append(problems, fmt.Sprintf("%d characters at %s", len([]rune(v)), path))
		}
		if i := strings.IndexFunc(v, func(r rune) bool { return textclean.IsHidden(r) || textclean.IsBreak(r) }); i >= 0 {
			problems = append(problems, fmt.Sprintf("a hidden character at %s", path))
		}
	case []any:
		for _, item := range v {
			problems = append(problems, raw(path+"[]", item)...)
		}
	case map[string]any:
		for key, item := range v {
			problems = append(problems, raw(path, key)...)
			problems = append(problems, raw(path+"."+key, item)...)
		}
	}
	return problems
}
