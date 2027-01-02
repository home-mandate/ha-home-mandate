// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
	"github.com/home-mandate/ha-home-mandate/platform/textclean"
)

// world is the whole gateway in a bubble on an adapter that does what a test wants, with an
// agent, its mandate and a ledger that judges what the gateway does. Its people sign in
// with another source than Home Assistant's: the gateway names them by IDs of its own, the
// adapter by their subjects, and mixing the two up shows.
type world struct {
	t       *testing.T
	dir     string // of the gateway's data
	gateway *gateway
	state   *state
	adapter *fake.Adapter
	parts   *worldParts
	ledger  *ledger
	logs    *lockedBuffer
	// agent misbehaves with the adapter; fresh is a second one with the same mandate for the
	// checks afterwards, which no limit or pause of the first one holds back.
	agent, fresh *worldAgent
	transport    http.RoundTripper
	rev          uint64 // the newest revision any message named
	stop         context.CancelFunc
	done         chan int
	// released ends the calls of parts that ignore their context; release closes it.
	released chan struct{}
	release  func()
	behaves  bool // the parts keep the contract again, for good
	// meanwhile are requests of the agent nobody waits for.
	meanwhile sync.WaitGroup
}

// The adapter and the people of a world, by their subjects.
const (
	wire  = "wire"
	olga  = "user-olga" // an administrator and the approver
	paul  = "user-paul" // of the household, without rights
	ada   = "user-ada"  // an administrator and an approver, but of none of these mandates
	ownID = "svc-gateway"
)

// Lights the household decided something about, by their identities: whatever they are
// called, the mark and the rules stay with them until a person resolves the rename.
const (
	markedLight = "c" // light.cellar, marked as critical
	deniedLight = "w" // light.boiler, which a rule of the mandates denies
	askedLight  = "p" // light.porch, which somebody has to confirm turning on
)

var (
	olgasPhone = platform.Channel{Adapter: wire, Kind: platform.ChannelPush, Address: "phone_olga", Binding: "dev-olga"}
	adasPhone  = platform.Channel{Adapter: wire, Kind: platform.ChannelPush, Address: "phone_ada", Binding: "dev-ada"}
	paulsPhone = platform.Channel{Adapter: wire, Kind: platform.ChannelPush, Address: "phone_paul", Binding: "dev-paul"}
	wiresOwn   = platform.Account{Subject: ownID}
)

// worldTimeout is how long a request of a world waits: looking at the log for what waits
// costs something, even at no time.
const worldTimeout = 30 * time.Second

// newWorld starts the gateway, with the parts of the adapter that before made hostile if it
// is not nil. Call it in a bubble.
func newWorld(t *testing.T, before func(w *world)) *world {
	t.Helper()
	w := &world{t: t, logs: &lockedBuffer{}, ledger: newLedger(worldTimeout), released: make(chan struct{})}
	w.release = sync.OnceFunc(func() { close(w.released) })
	w.parts = &worldParts{ledger: w.ledger}
	w.parts.behave()
	w.dir = w.data()
	w.state = w.opens()
	w.decides()
	if before != nil {
		before(w)
	}
	w.starts()
	t.Cleanup(func() {
		w.release()
		w.stop()
		<-w.done
		w.meanwhile.Wait()
		time.Sleep(worldTimeout) // what waits for an answer ends with its request, also if the test failed before
	})
	w.agent, w.fresh = w.admit(firstAgent, w.transport), w.admit(secondAgent, w.transport)
	return w
}

// The names of the agents, which messages to people show.
const (
	firstAgent  = "Voice assistant"
	secondAgent = "Second assistant"
)

// starts runs the gateway on the data of w, with an adapter that did not connect yet.
func (w *world) starts() {
	w.t.Helper()
	w.adapter = &fake.Adapter{ID: wire, Offers: w.parts.offers()}
	ctx, cancel := context.WithCancel(context.Background())
	g, err := newCheckedGateway(ctx, w.state, w.adapter, jsonLogger(w.logs))
	if err != nil {
		cancel()
		w.t.Fatal(err)
	}
	listener := newPipes()
	_ = g.listener.Close()
	g.listener = listener
	w.transport = listener.client(w.t) // closed after the gateway
	done := make(chan int, 1)
	w.gateway, w.stop, w.done = g, cancel, done
	go func() { done <- g.run(ctx) }()
}

// startsAgain ends the gateway and starts it again on the same data, as serve does. Its
// agents are gone: admit others.
func (w *world) startsAgain() {
	w.t.Helper()
	w.ends()
	if err := w.state.store.Close(); err != nil {
		w.t.Fatal(err)
	}
	w.ledger.restarts()
	w.state = w.opens()
	if code, ok := w.state.takeUp(w.t.Context(), jsonLogger(w.logs)); !ok {
		w.t.Fatalf("the next start is over with %d: %s", code, shortened(w.logs.String()))
	}
	w.starts()
}

// emptyStore is a database as the gateway makes it at its first start: every world copies
// it, as making it takes longer than most of what the worlds do.
var emptyStore = sync.OnceValues(func() ([]byte, error) {
	dir, err := os.MkdirTemp("", "store")
	if err != nil {
		return nil, err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, databaseFile)
	s, err := store.Open(context.Background(), path)
	if err != nil {
		return nil, err
	}
	if err := s.Close(); err != nil {
		return nil, err
	}
	return os.ReadFile(path)
})

// data makes the directory of a gateway that starts for the first time.
func (w *world) data() string {
	w.t.Helper()
	dir, err := os.MkdirTemp("", "world") // the directory of a seed of a fuzz target is no path of a database
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = os.RemoveAll(dir) })
	empty, err := emptyStore()
	if err == nil {
		err = os.WriteFile(filepath.Join(dir, databaseFile), empty, 0o600)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return dir
}

// opens opens the data of w as serve does.
func (w *world) opens() *state {
	w.t.Helper()
	ctx := w.t.Context()
	check := guardedChannels{swappedChannels{w.parts}, newGuard(ctx, jsonLogger(w.logs))}.CheckChannel
	s, err := openStore(ctx, w.dir, peopleOf{adapter: wire, check: check})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = s.store.Close() })
	if err := attachSigner(ctx, s, keyPath(w.dir, ""), true); err != nil {
		w.t.Fatal(err)
	}
	s.cfg = Config{Mode: "container", MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org", UIProxy: uiProxy,
		Proxy: uiProxy, ApprovalTimeout: worldTimeout, ApprovalWait: agentWait}
	return s
}

// decides stores what the household decided: Olga and Ada are approvers, a light is
// critical, and the board shows hints.
func (w *world) decides() {
	w.t.Helper()
	ctx, s := w.t.Context(), w.state
	for subject, phone := range map[string]platform.Channel{olga: olgasPhone, ada: adasPhone} {
		id, err := s.persons.EnsureSignIn(ctx, subject, people.SightingSignIn)
		if err == nil {
			err = s.approvers.Put(ctx, approval.Approver{UserID: id, UI: true, UICritical: true,
				Devices: []approval.Device{{Channel: phone, Critical: true}}}, localAdmin)
		}
		if err != nil {
			w.t.Fatal(err)
		}
	}
	marks, err := catalog.LoadMarks(ctx, s.store.DB())
	if err == nil {
		err = marks.Set(ctx, "light.cellar", true, localAdmin.ID)
	}
	if err == nil {
		err = s.store.SetSetting(ctx, "approval_bell", "on")
	}
	if err != nil {
		w.t.Fatal(err)
	}
}

// freshToken is a transport that signs requests with a token of the agent that did not
// expire, as an agent that refreshes its tokens.
type freshToken struct {
	http.RoundTripper
	issue func() (agent.TokenPair, error)

	mu     sync.Mutex
	token  string
	until  time.Time // when it is renewed
	ends   time.Time // when it expires
	tokens []string
}

func (f *freshToken) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+f.now())
	return f.RoundTripper.RoundTrip(r)
}

// now returns the token, a new one if it expires soon; while none can be issued, e.g. during
// the emergency stop, the last.
func (f *freshToken) now() string {
	f.mu.Lock()
	old := time.Now().After(f.until)
	f.mu.Unlock()
	if old {
		f.renew()
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.token
}

// renew gets a new token if there is one to be had.
func (f *freshToken) renew() {
	f.mu.Lock()
	defer f.mu.Unlock()
	if pair, err := f.issue(); err == nil {
		f.token, f.until, f.ends = pair.AccessToken, time.Now().Add(5*time.Minute), pair.ExpiresAt
		f.tokens = append(f.tokens, pair.AccessToken)
	}
}

// holds reports whether the agent has a token, or gets one.
func (f *freshToken) holds() bool {
	f.now()
	f.mu.Lock()
	defer f.mu.Unlock()
	return time.Now().Before(f.ends)
}

// every returns all tokens so far.
func (f *freshToken) every() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.tokens...)
}

// worldAgent is an agent connected to the gateway.
type worldAgent struct {
	w       *world
	name    string
	id      string // its client_id
	session *sdk.ClientSession
	token   *freshToken
}

// admit registers an agent with its mandate and connects it.
func (w *world) admit(name string, transport http.RoundTripper) *worldAgent {
	w.t.Helper()
	ctx, s := w.t.Context(), w.state
	a, err := s.agents.Register(ctx, name, localAdmin)
	if err != nil {
		w.t.Fatal(err)
	}
	approver, err := s.persons.EnsureSignIn(ctx, olga, people.SightingSignIn)
	if err != nil {
		w.t.Fatal(err)
	}
	mandate := strings.NewReplacer("user-1", approver, "m-voice-assistant", mandateOf(a.ClientID), `"rules":[`, `"rules":[`+rulesForLights+`,`).
		Replace(mandateFor(w.t, s.household, a.ClientID))
	if _, err := s.mandates.Put(ctx, []byte(mandate), localAdmin); err != nil {
		w.t.Fatal(err)
	}
	token := &freshToken{RoundTripper: transport, issue: func() (agent.TokenPair, error) {
		return s.agents.IssueTokens(context.Background(), a.ClientID, fakeResource)
	}}
	session, err := sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(context.Background(),
		&sdk.StreamableClientTransport{Endpoint: "http://gateway.invalid/mcp", HTTPClient: &http.Client{Transport: token}, MaxRetries: -1}, nil)
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = session.Close() })
	return &worldAgent{w, name, a.ClientID, session, token}
}

// rulesForLights name two lights by their IDs, so they hold for any category.
const rulesForLights = `{"id":"r-boiler","resource":{"entity_id":"light.boiler"},"actions":["*"],"decision":"deny"},
	{"id":"r-porch-on","resource":{"entity_id":"light.porch"},"actions":["turn_on"],"decision":"ask"},
	{"id":"r-porch-off","resource":{"entity_id":"light.porch"},"actions":["turn_off"],"decision":"allow"}`

func mandateOf(clientID string) string { return "m-" + clientID[len("hm-client:"):] }

// send lets the adapter send steps, each noted in the ledger, and waits until the gateway
// did what follows from each at once.
func (w *world) send(steps ...fake.Step) {
	w.t.Helper()
	for _, s := range steps {
		if s.Answer != nil {
			w.ledger.pressed(*s.Answer, wire)
		}
		if s.Dismissal != nil {
			w.ledger.wipedAway(s)
		}
		before := len(w.adapter.Acks())
		if err := w.adapter.Send(w.t.Context(), s); err != nil {
			w.t.Fatal(err)
		}
		w.ledger.told(s, w.adapter.Acks()[before:])
		w.rev = max(w.rev, named(s))
		synctest.Wait()
	}
}

// named is the newest revision s names.
func named(s fake.Step) uint64 {
	switch {
	case s.Status != nil:
		return max(s.Status.Behind, s.Status.Missed)
	case s.Snapshot != nil:
		return s.Snapshot.Rev
	case s.Update != nil:
		return max(s.Update.From, s.Update.To)
	}
	return 0
}

// sendsAll sends the steps of a script; after those of refused, by their place, and after no
// others the core needs a snapshot.
func (w *world) sendsAll(steps []fake.Step, refused ...int) {
	w.t.Helper()
	for i, s := range steps {
		w.send(s)
		if got, want := w.ledger.needsSnapshot(), slices.Contains(refused, i); got != want {
			w.t.Errorf("after step %d of the script the directory needs a snapshot: %v, want %v", i, got, want)
		}
	}
}

// house is a directory with the next revision.
func (w *world) house() platform.Snapshot {
	w.rev++
	s := platform.Snapshot{Rev: w.rev, Started: time.Now(), Areas: []platform.Area{{ID: "hall", Name: "Hall"}},
		Resources: []platform.Resource{{ID: "light.hall", Identity: "l", Name: "Hall light", Category: "light", Areas: []string{"hall"}},
			{ID: "light.attic", Identity: "a", Name: "Attic light", Category: "light"},
			{ID: "light.cellar", Identity: markedLight, Name: "Cellar light", Category: "light"},
			{ID: "light.boiler", Identity: deniedLight, Name: "Boiler lamp", Category: "light"},
			{ID: "light.porch", Identity: askedLight, Name: "Porch light", Category: "light"},
			{ID: "lock.front", Identity: "f", Name: "Front door", Category: "lock", Areas: []string{"hall"}},
			{ID: "lock.back", Identity: "b", Name: "Back door", Category: "lock", Areas: []string{"hall"}},
			{ID: "lock.side", Identity: "s", Name: "Side door", Category: "lock"}}} // no script asks for it: a check afterwards may
	for _, r := range s.Resources {
		s.States = append(s.States, platform.State{ID: r.ID, Available: true})
	}
	return s
}

// connects brings a connection up that tells everything.
func (w *world) connects() {
	w.t.Helper()
	w.send(fake.Connects(w.house(), berlin, wiresOwn)...)
	w.passes(catalogPoll)
}

func (w *world) goes() {
	w.t.Helper()
	w.send(fake.Goes(w.rev + 1))
}

// passes lets time pass, and waits until the gateway did what follows.
func (w *world) passes(d time.Duration) {
	time.Sleep(d)
	synctest.Wait()
}

// asks lets the agent ask for an action; it returns what the tool answered.
func (a *worldAgent) asks(entity, action string) string { return a.asksWith(entity, action, nil) }

// asksWith is asks with parameters of the action, whole numbers.
func (a *worldAgent) asksWith(entity, action string, params map[string]any) string {
	a.w.meanwhile.Wait()
	out := a.request(entity, action, params)
	synctest.Wait()
	return out
}

// asksMeanwhile is asks without waiting for the answer: the test goes on beside it, until an
// agent asks again. Two requests of one agent for one device wait for each other at a mutex,
// which is no wait to a bubble: with a device that hangs the time would stand still for good.
func (a *worldAgent) asksMeanwhile(entity, action string) {
	a.w.meanwhile.Wait()
	a.asksBeside(entity, action)
}

// asksBeside is asksMeanwhile also while another agent waits. The function it returns waits
// for the answer.
func (a *worldAgent) asksBeside(entity, action string) (answer func() string) {
	out := make(chan string, 1)
	a.w.meanwhile.Go(func() { out <- a.request(entity, action, nil) })
	synctest.Wait()
	return func() string { return <-out }
}

func (a *worldAgent) request(entity, action string, params map[string]any) string {
	asking := a.w.ledger.ask(a.name, entity, action, params)
	args := map[string]any{"entity_id": entity, "action": action}
	if params != nil {
		args["params"] = params
	}
	out := a.calls("perform_action", args)
	a.w.ledger.answered(asking, out)
	return out
}

// reads lets the agent list the devices and read entity: it may be told of them only while
// the directory can be read.
func (a *worldAgent) reads(entity string) {
	a.w.t.Helper()
	for tool, args := range map[string]map[string]any{"list_devices": nil, "get_state": {"entity_id": entity}} {
		if out := a.calls(tool, args); !failedCall(out) && !a.w.ledger.mayRead() {
			a.w.t.Errorf("%s answered without a directory that may be read: %.300s", tool, out)
		}
	}
}

// failedCall tells whether out is no answer of a tool but why there is none.
func failedCall(out string) bool {
	return out == withoutToken || strings.HasPrefix(out, "protocol: ") || strings.Contains(out, `"isError":true`)
}

// withoutToken stands for the answer to an agent whose token expired during the emergency
// stop: it has to wait, its requests would be refused before anybody looks at them.
const withoutToken = "no token during the emergency stop"

func (a *worldAgent) calls(tool string, args map[string]any) string {
	if !a.token.holds() {
		return withoutToken
	}
	res, err := a.session.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return "protocol: " + err.Error()
	}
	for _, text := range textsOf(res) {
		if strings.ContainsFunc(text, textclean.IsHidden) {
			a.w.t.Errorf("a hidden character in the answer of %s: %.300q", tool, text)
		}
	}
	out, _ := json.Marshal(res)
	return string(out)
}

// textsOf returns every text an agent gets with res, what is JSON in it as the texts in
// there.
func textsOf(res *sdk.CallToolResult) (out []string) {
	out = textsIn(res.StructuredContent)
	for _, c := range res.Content {
		t, ok := c.(*sdk.TextContent)
		if !ok {
			continue
		}
		var value any
		if json.Unmarshal([]byte(t.Text), &value) == nil {
			out = append(out, textsIn(value)...)
		} else {
			out = append(out, t.Text)
		}
	}
	return out
}

// textsIn returns every text in value, a decoded JSON value, the names of members too.
func textsIn(value any) (out []string) {
	switch v := value.(type) {
	case string:
		return []string{v}
	case []any:
		for _, item := range v {
			out = append(out, textsIn(item)...)
		}
	case map[string]any:
		for key, item := range v {
			out = append(append(out, key), textsIn(item)...)
		}
	}
	return out
}

// press reports that user made choice.
func (w *world) press(user, choice string) {
	w.t.Helper()
	w.send(fake.Step{Answer: &platform.Answer{Adapter: wire, User: user, Choice: choice}})
}

// ui makes a request of the UI's API for the account subject, as the UI in the platform's
// own interface does. Only an administrator gets an answer, and only if the platform says so
// now.
func (w *world) ui(method, path, subject string, body any) *httptest.ResponseRecorder {
	w.t.Helper()
	var data []byte
	if body != nil {
		data, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(data))
	req.RemoteAddr = netip.AddrPortFrom(uiProxy, 1234).String()
	req.Header.Set(fake.FrontendHeader, subject)
	if method != http.MethodGet {
		var session struct {
			CSRFToken string `json:"csrf_token"`
		}
		_ = json.Unmarshal(w.ui(http.MethodGet, "/api/session", subject, nil).Body.Bytes(), &session)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Sec-Fetch-Site", "same-origin")
		req.Header.Set("X-HM-CSRF", session.CSRFToken)
	}
	rec := httptest.NewRecorder()
	w.gateway.api.Handler().ServeHTTP(rec, req)
	synctest.Wait()
	if user := w.parts.named(); rec.Code < http.StatusMultipleChoices && !w.ledger.isAdmin(user) {
		w.t.Errorf("%s %s answered %q, who is no administrator, with %d", method, path, user, rec.Code)
	}
	return rec
}

// signsIn signs in to the UI with code as a browser does, and returns whose session it got,
// "" for none.
func (w *world) signsIn(code string) string {
	w.t.Helper()
	get := func(path string, cookies []*http.Cookie) *http.Response {
		req := httptest.NewRequest(http.MethodGet, "https://hm.example.org"+path, nil)
		req.RemoteAddr = netip.AddrPortFrom(uiProxy, 1234).String()
		for _, c := range cookies {
			req.AddCookie(c)
		}
		rec := httptest.NewRecorder()
		w.gateway.server.Handler.ServeHTTP(rec, req)
		return rec.Result()
	}
	start := get("/ui/signin", nil)
	loc, err := start.Location()
	if err != nil || loc.Host != "platform.invalid" { // the platform has no page to sign in on
		if start.StatusCode >= http.StatusInternalServerError && start.StatusCode != http.StatusBadGateway {
			w.t.Errorf("sign-in: %d", start.StatusCode)
		}
		return ""
	}
	q := loc.Query()
	q.Set("code", code)
	back := get("/ui/signin/callback?"+q.Encode(), start.Cookies())
	var session struct {
		User struct {
			Name string `json:"name"`
		} `json:"user"`
	}
	res := get("/ui/api/session", back.Cookies())
	if res.StatusCode != http.StatusOK {
		return ""
	}
	if err := json.NewDecoder(res.Body).Decode(&session); err != nil {
		w.t.Fatal(err)
	}
	return session.User.Name
}
