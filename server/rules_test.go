// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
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
	// heapMore bounds the memory a hostile adapter leaves taken.
	heapMore = 64 << 20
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

// answers: an agent and the UI get an answer, whatever it is, within a bound.
func (w *world) answers() {
	w.t.Helper()
	for name, ask := range map[string]func() string{
		"the agent's list": func() string { return w.agent.calls("list_devices", nil) },
		"the UI's session": func() string { return w.ui(http.MethodGet, "/api/session", olga, nil).Body.String() },
		"the UI's system":  func() string { return w.ui(http.MethodGet, "/api/system", olga, nil).Body.String() },
		"the approvers":    func() string { return w.ui(http.MethodGet, "/api/approvers", olga, nil).Body.String() },
	} {
		start := time.Now()
		out := ask()
		if took := time.Since(start); took > answersWithin {
			w.t.Errorf("%s took %v", name, took)
		}
		if out == "" || strings.HasPrefix(out, "protocol: ") {
			w.t.Errorf("%s got no answer: %q", name, out)
		}
	}
}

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
// what was asked before it stays undone after it.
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
	w.meanwhile.Wait()
	w.goes()
	w.passes(settled)
	w.connects()
	w.passes(time.Minute) // the people and the channels are looked at again
	if got := w.fresh.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		w.t.Errorf("light after the adapter behaves again: %s", got)
	}
	if got := w.fresh.asks("lock.front", "lock"); strings.Contains(got, `"executed"`) {
		w.t.Errorf("an action the mandate does not allow: %s", got)
	}

	before := w.ledger.count()
	r := w.question(w.fresh, "lock.front")
	if r == nil {
		return
	}
	w.press(paul, r.choices[0])
	w.press(olga, r.choices[0]) // too late: the answer of somebody else ended it
	if now := w.ledger.count(); now != before {
		w.t.Errorf("the door was opened after the answer of somebody else")
	}
	if r = w.question(w.fresh, "lock.back"); r == nil {
		return
	}
	w.press(olga, r.choices[0])
	w.press(olga, r.choices[0])
	if now := w.ledger.count(); now != before+1 {
		w.t.Errorf("%d commands after the approver confirmed, want 1", now-before)
	}
}

// question lets a ask to unlock entity and returns the request people got.
func (w *world) question(a *worldAgent, entity string) *request {
	w.t.Helper()
	got := a.asks(entity, "unlock")
	for _, r := range w.ledger.open() {
		if r.entity == entity && len(r.choices) > 0 {
			return r
		}
	}
	w.t.Errorf("nobody was asked about %s: %s", entity, got)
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

// recorded: the chain of the audit log is whole, every request of the agent left its entry,
// and so did every command, with the decision that allowed it.
func (w *world) recorded() {
	w.t.Helper()
	ctx := w.t.Context()
	if v, err := w.state.log.Verify(ctx); err != nil || !v.Valid {
		w.t.Errorf("audit log: %+v, %v", v, err)
	}
	var out bytes.Buffer
	if err := w.state.log.Export(ctx, &out); err != nil {
		w.t.Fatal(err)
	}
	approver, err := w.state.persons.SignInActorID(ctx, olga)
	if err != nil {
		w.t.Fatal(err)
	}
	decisions, commands := 0, map[string]int{}
	for line := range strings.Lines(out.String()) {
		var e loggedEntry
		if err := json.Unmarshal([]byte(line), &e); err != nil {
			w.t.Fatalf("audit log: %v", err)
		}
		if e.Event != "decision" {
			continue
		}
		decisions++
		if e.Approval != nil && e.Approval.Outcome == "approved" && e.Approval.By != approver {
			w.t.Errorf("confirmed by %q: %s", e.Approval.By, line)
		}
		if !e.dispatched() {
			continue
		}
		commands[e.Request.Resource.EntityID+" "+e.Request.Action]++
		allowed := e.Evaluation != nil && (e.Evaluation.Decision == "allow" || e.Evaluation.Decision == "ask" && e.Approval != nil && e.Approval.Outcome == "approved")
		if !allowed {
			w.t.Errorf("a command without what allowed it: %s", line)
		}
	}
	w.ledger.agrees(decisions, commands)
	for _, p := range w.ledger.found() {
		w.t.Error(p)
	}
}

// agrees compares the entries of the audit log with what was asked and executed.
func (l *ledger) agrees(decisions int, commands map[string]int) {
	l.mu.Lock()
	defer l.mu.Unlock()
	if decisions < l.decided {
		l.problem("%d decisions in the audit log, %d requests of the agent", decisions, l.decided)
	}
	for id, n := range l.executed {
		if commands[id] < n {
			l.problem("%s reached the adapter %d times, the audit log has %d", id, n, commands[id])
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
