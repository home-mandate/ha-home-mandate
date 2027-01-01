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
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/agent"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/people"
	"github.com/home-mandate/ha-home-mandate/internal/store"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// world is the whole gateway in a bubble on an adapter that does what a test wants, with an
// agent, its mandate and a ledger that judges what the gateway does. Its people sign in
// with another source than Home Assistant's: the gateway names them by IDs of its own, the
// adapter by their subjects, and mixing the two up shows.
type world struct {
	t       *testing.T
	gateway *gateway
	state   *state
	adapter *fake.Adapter
	parts   *worldParts
	ledger  *ledger
	logs    *lockedBuffer
	// agent misbehaves with the adapter; fresh is a second one with the same mandate for the
	// checks afterwards, which no limit or pause of the first one holds back.
	agent, fresh *worldAgent
	rev          uint64 // the newest revision any message named
	stop         context.CancelFunc
	done         chan int
	// released ends the calls of parts that ignore their context; release closes it.
	released chan struct{}
	release  func()
	// meanwhile are requests of the agent nobody waits for.
	meanwhile sync.WaitGroup
}

// The adapter and the people of a world, by their subjects.
const (
	wire  = "wire"
	olga  = "user-olga" // an administrator and the approver
	paul  = "user-paul" // of the household, without rights
	ada   = "user-ada"  // an administrator who is no approver
	ownID = "svc-gateway"
)

var (
	olgasPhone = platform.Channel{Adapter: wire, Kind: platform.ChannelPush, Address: "phone_olga", Binding: "dev-olga"}
	paulsPhone = platform.Channel{Adapter: wire, Kind: platform.ChannelPush, Address: "phone_paul", Binding: "dev-paul"}
	wiresOwn   = platform.Account{Subject: ownID}
)

// swap is a part of the adapter that a test replaces while the gateway runs.
type swap[T any] struct {
	mu   sync.Mutex
	part T
}

func (s *swap[T]) set(part T) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.part = part
}

func (s *swap[T]) get() T {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.part
}

// worldParts are the parts of the adapter: the ledger sees each command and message before
// the part of the moment does.
type worldParts struct {
	ledger   *ledger
	executor swap[platform.Executor]
	notifier swap[platform.Notifier]
	board    swap[platform.Board]
	channels swap[platform.ChannelDirectory]
	identity swap[platform.Identity]
	signIn   swap[platform.SignIn]
}

type (
	swappedExecutor struct{ *worldParts }
	swappedNotifier struct{ *worldParts }
	swappedBoard    struct{ *worldParts }
	swappedChannels struct{ *worldParts }
	swappedIdentity struct{ *worldParts }
	swappedSignIn   struct{ *worldParts }
)

func (p swappedExecutor) Execute(ctx context.Context, c platform.Command) platform.Result {
	p.ledger.executes(c)
	return p.executor.get().Execute(ctx, c)
}

func (p swappedNotifier) Send(ctx context.Context, ch platform.Channel, m platform.Message) error {
	p.ledger.sends(ch, m)
	return p.notifier.get().Send(ctx, ch, m)
}

func (p swappedNotifier) Clear(ctx context.Context, ch platform.Channel, key string) error {
	return p.notifier.get().Clear(ctx, ch, key)
}

func (p swappedBoard) Ring(ctx context.Context, key string, m platform.Message) error {
	return p.board.get().Ring(ctx, key, m)
}
func (p swappedBoard) Clear(ctx context.Context, key string) error {
	return p.board.get().Clear(ctx, key)
}
func (p swappedBoard) Leftovers(ctx context.Context) ([]string, error) {
	return p.board.get().Leftovers(ctx)
}

func (p swappedChannels) Channels(ctx context.Context, h []platform.HouseholdPerson) ([]platform.ChannelCandidate, error) {
	return p.channels.get().Channels(ctx, h)
}
func (p swappedChannels) CheckChannel(ch platform.Channel) error {
	return p.channels.get().CheckChannel(ch)
}
func (p swappedChannels) Resolve(ctx context.Context, chs []platform.Channel) ([]platform.ChannelStatus, error) {
	return p.channels.get().Resolve(ctx, chs)
}

func (p swappedIdentity) Persons(ctx context.Context) ([]platform.Person, error) {
	return p.identity.get().Persons(ctx)
}
func (p swappedIdentity) HouseholdPersons(ctx context.Context) ([]platform.HouseholdPerson, error) {
	return p.identity.get().HouseholdPersons(ctx)
}

func (p swappedSignIn) SignInURL(state string) string { return p.signIn.get().SignInURL(state) }
func (p swappedSignIn) Complete(ctx context.Context, code string) (platform.Person, error) {
	return p.signIn.get().Complete(ctx, code)
}

// behave makes every part keep the contract.
func (p *worldParts) behave() {
	p.executor.set(fake.NewExecutor())
	p.notifier.set(&fake.Notifier{Adapter: wire})
	p.board.set(&fake.Board{})
	p.channels.set(worldChannels())
	p.identity.set(worldIdentity())
	p.signIn.set(&fake.SignIn{People: map[string]platform.Person{"ada's code": {Subject: ada, Name: "Ada"}}})
}

func (p *worldParts) offers() platform.Parts {
	return platform.Parts{Executor: swappedExecutor{p}, Notifier: swappedNotifier{p}, Board: swappedBoard{p}, Channels: swappedChannels{p},
		Identity: swappedIdentity{p}, Frontend: fake.Frontend{}, SignIn: func(string) (platform.SignIn, error) { return swappedSignIn{p}, nil }}
}

func worldChannels() fake.Channels {
	return fake.Channels{Devices: []platform.ChannelCandidate{{Channel: olgasPhone, Name: "Olga", Owner: olga}, {Channel: paulsPhone, Name: "Paul", Owner: paul}}}
}

func worldIdentity() *fake.Identity {
	return fake.NewIdentity([]platform.Person{{Subject: olga, Name: "Olga", Admin: true, Active: true}, {Subject: ada, Name: "Ada", Admin: true, Active: true},
		{Subject: paul, Name: "Paul", Active: true}, {Subject: ownID, Name: "Home-Mandate", Admin: true, Active: true}},
		[]platform.HouseholdPerson{{Subject: olga, Name: "Olga", Devices: []string{olgasPhone.Binding}}, {Subject: paul, Name: "Paul", Devices: []string{paulsPhone.Binding}}})
}

// newWorld starts the gateway. Call it in a bubble.
func newWorld(t *testing.T) *world {
	t.Helper()
	const timeout = 30 * time.Second // what waits costs looks at the log, even at no time
	w := &world{t: t, logs: &lockedBuffer{}, ledger: newLedger(olga, timeout, olgasPhone), done: make(chan int, 1), released: make(chan struct{})}
	w.release = sync.OnceFunc(func() { close(w.released) })
	w.state = w.store(timeout)
	w.parts = &worldParts{ledger: w.ledger}
	w.parts.behave()
	w.adapter = &fake.Adapter{ID: wire, Offers: w.parts.offers()}
	ctx, cancel := context.WithCancel(context.Background())
	w.stop = cancel
	g, err := newCheckedGateway(ctx, w.state, w.adapter, jsonLogger(w.logs))
	if err != nil {
		cancel()
		t.Fatal(err)
	}
	w.gateway = g
	listener := newPipes()
	_ = g.listener.Close()
	g.listener = listener
	transport := listener.client(t) // closed after the gateway
	go func() { w.done <- g.run(ctx) }()
	t.Cleanup(func() {
		cancel()
		w.release()
		<-w.done
		w.meanwhile.Wait()
		time.Sleep(timeout) // what waits for an answer ends with its request, also if the test failed before
	})
	w.agent, w.fresh = w.admit("Voice assistant", transport), w.admit("Second assistant", transport)
	return w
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

// store opens the gateway's data with Olga as the approver.
func (w *world) store(timeout time.Duration) *state {
	w.t.Helper()
	ctx := w.t.Context()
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
	s, err := openStore(ctx, dir, peopleOf{adapter: wire, check: platform.CheckChannel})
	if err != nil {
		w.t.Fatal(err)
	}
	w.t.Cleanup(func() { _ = s.store.Close() })
	if err := attachSigner(ctx, s, keyPath(dir, ""), true); err != nil {
		w.t.Fatal(err)
	}
	s.cfg = Config{Mode: "container", MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org", UIProxy: uiProxy,
		Proxy: uiProxy, ApprovalTimeout: timeout, ApprovalWait: agentWait}
	id, err := s.persons.EnsureSignIn(ctx, olga, people.SightingSignIn)
	if err == nil {
		err = s.approvers.Put(ctx, approval.Approver{UserID: id, UI: true, UICritical: true,
			Devices: []approval.Device{{Channel: olgasPhone, Critical: true}}}, localAdmin)
	}
	if err != nil {
		w.t.Fatal(err)
	}
	return s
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
	mandate := strings.NewReplacer("user-1", approver, "m-voice-assistant", "m-"+a.ClientID[len("hm-client:"):]).Replace(mandateFor(w.t, s.household, a.ClientID))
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
	return &worldAgent{w, session, token}
}

// send lets the adapter send steps, each noted in the ledger, and waits until the gateway
// did what follows from each at once.
func (w *world) send(steps ...fake.Step) {
	w.t.Helper()
	for _, s := range steps {
		if s.Answer != nil {
			w.ledger.pressed(*s.Answer, wire)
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

// house is a directory with the next revision.
func (w *world) house() platform.Snapshot {
	w.rev++
	s := platform.Snapshot{Rev: w.rev, Started: time.Now(), Areas: []platform.Area{{ID: "hall", Name: "Hall"}},
		Resources: []platform.Resource{{ID: "light.hall", Identity: "l", Name: "Hall light", Category: "light", Areas: []string{"hall"}},
			{ID: "light.attic", Identity: "a", Name: "Attic light", Category: "light"},
			{ID: "lock.front", Identity: "f", Name: "Front door", Category: "lock", Areas: []string{"hall"}},
			{ID: "lock.back", Identity: "b", Name: "Back door", Category: "lock", Areas: []string{"hall"}}}}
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
func (a *worldAgent) asks(entity, action string) string {
	a.w.meanwhile.Wait()
	out := a.request(entity, action)
	synctest.Wait()
	return out
}

// asksMeanwhile is asks without waiting for the answer: the test goes on beside it, until an
// agent asks again. Two requests for one device wait for each other at a mutex, which is no
// wait to a bubble: with a device that hangs the time would stand still for good.
func (a *worldAgent) asksMeanwhile(entity, action string) {
	a.w.meanwhile.Wait()
	a.w.meanwhile.Go(func() { a.request(entity, action) })
	synctest.Wait()
}

func (a *worldAgent) request(entity, action string) string {
	a.w.ledger.ask(entity, action)
	out := a.calls("perform_action", map[string]any{"entity_id": entity, "action": action})
	a.w.ledger.answered(out)
	return out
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
	out, _ := json.Marshal(res)
	return string(out)
}

// press reports that user made choice.
func (w *world) press(user, choice string) {
	w.t.Helper()
	w.send(fake.Step{Answer: &platform.Answer{Adapter: wire, User: user, Choice: choice}})
}

// ui makes a request of the UI's API for the account subject, as the UI in the platform's
// own interface does.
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
	if err != nil {
		w.t.Fatalf("sign-in: %d, %v", start.StatusCode, err)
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
