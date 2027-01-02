// SPDX-License-Identifier: AGPL-3.0-or-later

package server

import (
	"bytes"
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"log/slog"
	"net/http"
	"net/netip"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/internal/api"
	"github.com/home-mandate/ha-home-mandate/internal/approval"
	"github.com/home-mandate/ha-home-mandate/internal/oauth"
	"github.com/home-mandate/ha-home-mandate/internal/testwait"
	"github.com/home-mandate/ha-home-mandate/platform"
	"github.com/home-mandate/ha-home-mandate/platform/fake"
)

// The whole gateway on an adapter that has no platform (platform/fake), every message
// between them through JSON: what the core needs of a platform is in the contract.

// fakePlatform is a gateway on a fake adapter with an agent that may switch the light and
// asks the owner, on their phone, to unlock the door.
type fakePlatform struct {
	t        *testing.T
	gateway  *gateway
	state    *state
	adapter  *fake.Adapter
	executor *fake.Executor
	notifier *fake.Notifier
	board    *fake.Board
	agent    *sdk.ClientSession
	logs     *lockedBuffer
	stop     context.CancelFunc
	done     chan int
	rev      uint64
	met      time.Time   // when the newest connection was told of
	over     atomic.Bool // the adapter's Run has returned
	approver string      // who the mandate names, ownerID if empty
	// before, if set, changes the gateway before it runs.
	before func(*gateway)
}

// watchedRun is the adapter of f; it tells f when Run returns.
type watchedRun struct {
	platform.Adapter
	over *atomic.Bool
}

func (w watchedRun) Run(ctx context.Context, h platform.Host) error {
	defer w.over.Store(true)
	return w.Adapter.Run(ctx, h)
}

const (
	fakeResource = "https://hm.example.org/mcp"
	// agentWait is short: a request for the door comes back to the agent as waiting.
	agentWait = 50 * time.Millisecond
)

var ownersPhone = platform.Channel{Adapter: adapterName, Kind: platform.ChannelPush, Address: "mobile_app_markus", Binding: "dev-markus"}

// newFakePlatform builds the gateway; edit changes the adapter before.
func newFakePlatform(t *testing.T, edit func(*fakePlatform)) *fakePlatform {
	t.Helper()
	dir := newCLI(t).envVars["HM_DATA_DIR"]
	s, err := openTestStore(context.Background(), dir)
	if err == nil {
		err = attachSigner(t.Context(), s, keyPath(dir, ""), true)
	}
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.store.Close() })
	s.cfg = Config{Mode: "container", MCPAddr: "127.0.0.1:0", PublicURL: "https://hm.example.org",
		UIProxy: uiProxy, ApprovalTimeout: 2 * time.Minute, ApprovalWait: agentWait}
	if err := s.approvers.Put(t.Context(), approval.Approver{UserID: ownerID,
		Devices: []approval.Device{{Channel: ownersPhone, Critical: true}}}, localAdmin); err != nil {
		t.Fatal(err)
	}
	f := &fakePlatform{t: t, state: s, logs: &lockedBuffer{}, executor: fake.NewExecutor(),
		notifier: &fake.Notifier{Adapter: adapterName}, board: &fake.Board{}, done: make(chan int, 1)}
	f.adapter = &fake.Adapter{ID: adapterName, Offers: platform.Parts{
		Executor: f.executor, Notifier: f.notifier, Board: f.board,
		Identity: fake.NewIdentity([]platform.Person{{Subject: ownerID, Name: "Markus", Admin: true, Active: true}, {Subject: "hm", Name: "Home-Mandate", Admin: true, Active: true}},
			[]platform.HouseholdPerson{{Subject: ownerID, Name: "Markus", Devices: []string{"dev-markus"}}}),
		Channels: fake.Channels{Devices: []platform.ChannelCandidate{{Channel: ownersPhone, Name: "Markus", Owner: ownerID}}},
	}}
	if edit != nil {
		edit(f)
	}
	ctx, cancel := context.WithCancel(context.Background())
	f.stop = cancel
	if f.gateway, err = newCheckedGateway(ctx, s, watchedRun{fake.AdapterJSON(t, f.adapter), &f.over}, jsonLogger(f.logs)); err != nil {
		cancel()
		t.Fatal(err)
	}
	if f.before != nil {
		f.before(f.gateway)
	}
	go func() { f.done <- f.gateway.run(ctx) }()
	t.Cleanup(func() { cancel(); f.ended() })
	return f
}

// ended waits for the gateway's end, asks for no stop, and returns its exit code.
func (f *fakePlatform) ended() int {
	f.t.Helper()
	select {
	case code := <-f.done:
		f.done <- code
		return code
	case <-time.After(testwait.Long):
		f.t.Fatal("the gateway did not end")
		return 0
	}
}

func (f *fakePlatform) send(steps ...fake.Step) {
	f.t.Helper()
	ctx, cancel := context.WithTimeout(f.t.Context(), testwait.Long)
	defer cancel()
	for _, step := range steps {
		switch {
		case step.Status != nil && step.Status.Connected:
			f.met = time.Now()
		case step.Snapshot != nil && step.Snapshot.Started.Before(f.met):
			read := *step.Snapshot // the steps were made before the connection, an adapter reads on it
			read.Started = time.Now()
			step.Snapshot = &read
		}
		if err := f.adapter.Send(ctx, step); err != nil {
			f.t.Fatal(err)
		}
	}
}

// house is the directory of the next connection.
func (f *fakePlatform) house() platform.Snapshot {
	f.rev++
	return platform.Snapshot{Rev: f.rev, Started: time.Now(), Areas: []platform.Area{{ID: "hall", Name: "Hall"}},
		Resources: []platform.Resource{{ID: "light.hall", Identity: "l", Name: "Hall light", Category: "light", Areas: []string{"hall"}},
			{ID: "lock.front", Identity: "d", Name: "Front door", Category: "lock", Areas: []string{"hall"}},
			{ID: "lock.back", Identity: "b", Name: "Back door", Category: "lock", Areas: []string{"hall"}}},
		States: []platform.State{{ID: "light.hall", Available: true}, {ID: "lock.front", Available: true}, {ID: "lock.back", Available: true}}}
}

// connects brings a connection up and waits until requests are decided.
func (f *fakePlatform) connects() {
	f.t.Helper()
	f.send(fake.Connects(f.house(), berlin, hm)...)
	waitUntil(f.t, func() bool { return f.gateway.catalog.Ready() && f.gateway.householdTimeZone() != "" })
}

func (f *fakePlatform) goes() {
	f.t.Helper()
	f.rev++
	f.send(fake.Goes(f.rev))
}

type bearer struct{ token string }

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return http.DefaultTransport.RoundTrip(r)
}

// admit registers the agent with its mandate and connects it.
func (f *fakePlatform) admit() {
	f.t.Helper()
	ctx := f.t.Context()
	a, err := f.state.agents.Register(ctx, "Voice assistant", localAdmin)
	if err != nil {
		f.t.Fatal(err)
	}
	doc := strings.ReplaceAll(mandateFor(f.t, f.state.household, a.ClientID), "user-1", cmp.Or(f.approver, ownerID))
	if _, err := f.state.mandates.Put(ctx, []byte(doc), localAdmin); err != nil {
		f.t.Fatal(err)
	}
	tokens, err := f.state.agents.IssueTokens(ctx, a.ClientID, fakeResource)
	if err != nil {
		f.t.Fatal(err)
	}
	f.agent, err = sdk.NewClient(&sdk.Implementation{Name: "test-agent", Version: "1"}, nil).Connect(context.Background(),
		&sdk.StreamableClientTransport{Endpoint: "http://" + f.gateway.listener.Addr().String() + "/mcp", HTTPClient: &http.Client{Transport: bearer{tokens.AccessToken}}, MaxRetries: -1}, nil)
	if err != nil {
		f.t.Fatal(err)
	}
	f.t.Cleanup(func() { _ = f.agent.Close() })
}

// asks lets the agent ask for action on a resource; it returns what the tool answered.
func (f *fakePlatform) asks(entity, action string) string {
	f.t.Helper()
	res, err := f.agent.CallTool(context.Background(), &sdk.CallToolParams{Name: "perform_action", Arguments: map[string]any{"entity_id": entity, "action": action}})
	if err != nil {
		return "protocol: " + err.Error()
	}
	out, _ := json.Marshal(res)
	return string(out)
}

// questions are the notifications with choices so far; the others tell of checkpoints.
func (f *fakePlatform) questions() []fake.Delivery {
	return slices.DeleteFunc(f.notifier.Sent(), func(d fake.Delivery) bool { return len(d.Message.Choices) == 0 })
}

// question waits for the nth notification with choices.
func (f *fakePlatform) question(n int) fake.Delivery {
	f.t.Helper()
	waitUntil(f.t, func() bool { return len(f.questions()) >= n })
	return f.questions()[n-1]
}

// press reports that the owner made the first choice of d, as the adapter does.
func (f *fakePlatform) press(d fake.Delivery) {
	f.send(fake.Step{Answer: &platform.Answer{Adapter: adapterName, User: ownerID, Choice: d.Message.Choices[0].ID}})
}

func (f *fakePlatform) audit() string {
	f.t.Helper()
	var b bytes.Buffer
	if err := f.state.log.Export(context.Background(), &b); err != nil {
		f.t.Fatal(err)
	}
	return b.String()
}

func (f *fakePlatform) sent() []string {
	out := []string{}
	for _, c := range f.executor.Sent() {
		out = append(out, c.Target.ID+" "+c.Action)
	}
	return out
}

// A decision, an approval and its answer, the platform gone and back, a stop: the core
// does all of it with an adapter that knows no Home Assistant.
func TestTheGatewayRunsOnAnAdapterWithoutHomeAssistant(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.admit()
	if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, "unavailable") {
		t.Errorf("before the first connection: %s", got)
	}
	f.connects()

	if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		t.Errorf("light: %s", got)
	}
	if got := f.asks("lock.front", "unlock"); !strings.Contains(got, "pending") {
		t.Errorf("door: %s", got)
	}
	f.press(f.question(1))
	waitUntil(t, func() bool { return slices.Equal(f.sent(), []string{"light.hall turn_on", "lock.front unlock"}) })
	waitUntil(t, func() bool { return strings.Contains(f.audit(), `"by":"`+ownerID+`"`) })

	f.goes()
	if st := f.gateway.status(); st.HAConnected || st.TimeZone != "" || st.HAVersion != berlin.Version {
		t.Errorf("status without the platform: %+v", st)
	}
	if got := f.asks("light.hall", "turn_off"); !strings.Contains(got, "unavailable") {
		t.Errorf("without the platform: %s", got)
	}
	f.connects()
	if got := f.asks("light.hall", "turn_off"); !strings.Contains(got, `"executed"`) {
		t.Errorf("back again: %s", got)
	}

	f.stop()
	if code := f.ended(); code != ExitOK {
		t.Errorf("exit code %d", code)
	}
	if got := f.sent(); len(got) != 3 {
		t.Errorf("sent %v", got)
	}
	if log := f.logs.String(); strings.Contains(log, `"level":"ERROR"`) {
		t.Errorf("log: %s", log)
	}
}

// Decisions wait for all three of a connection: the household, here the last to come, the
// own account and the directory.
func TestNothingIsDecidedBeforeTheNewConnectionToldTheHousehold(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.admit()
	f.connects()
	f.goes()
	house := f.house()
	f.send(fake.Step{Status: &platform.Status{Connected: true, Behind: house.Rev, Missed: house.Rev}}, fake.Step{Snapshot: &house}, account(hm))
	waitUntil(t, f.gateway.catalog.Ready)
	if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, "unavailable") {
		t.Errorf("without a time zone: %s", got)
	}
	f.send(at(berlin))
	if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
		t.Errorf("with it: %s", got)
	}
}

// A request that was open when the platform went asks again on the next connection; one
// made on it, while the directory is still missing, does not ask twice (#306).
func TestOpenRequestsAskAgainOnlyOnTheNextConnection(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	first := f.question(1)
	f.goes()
	house := f.house()
	steps := fake.Connects(house, berlin, hm)
	f.send(steps[:3]...) // the directory is not back yet
	startRequest(t, f.gateway)
	if n := len(f.questions()); n != 2 {
		t.Errorf("%d questions before the directory is back, want the first and the new one", n)
	}
	f.send(steps[3])
	if again := f.question(3); again.Message.Key != first.Message.Key {
		t.Errorf("asked again under %q, want %q", again.Message.Key, first.Message.Key)
	}
	f.send(at(berlin), account(hm)) // told again on the same connection
	time.Sleep(testwait.Never)
	if n := len(f.questions()); n != 3 {
		t.Errorf("%d questions, want 3", n)
	}
	f.press(f.question(3))
	waitUntil(t, func() bool { return slices.Equal(f.sent(), []string{"lock.front unlock"}) })
}

// A request made while the new connection is still being read asked over it already: what
// counts is when the connection came up, not when everything of it was told.
func TestARequestMadeWhileTheConnectionIsReadAsksOnce(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	first := f.question(1)
	f.goes()
	steps := fake.Connects(f.house(), berlin, hm)
	f.send(steps[0])
	startRequest(t, f.gateway)
	f.question(2)
	f.send(steps[1:]...)
	if again := f.question(3); again.Message.Key != first.Message.Key {
		t.Errorf("asked again under %q, want %q", again.Message.Key, first.Message.Key)
	}
	time.Sleep(testwait.Never)
	if n := len(f.questions()); n != 3 {
		t.Errorf("%d questions, want 3", n)
	}
}

// quietStore wants that nothing used the database after the gateway ended: the adapter
// still sends, and the store is closed under whoever would.
func (f *fakePlatform) quietStore() {
	f.t.Helper()
	before := f.audit()
	f.send(append(fake.Connects(f.house(), platform.Home{TimeZone: "UTC"}, hm), fake.Step{Channels: true})...)
	if d := f.questions(); len(d) > 0 {
		f.press(d[0])
	}
	time.Sleep(testwait.Never)
	if after := f.audit(); after != before {
		f.t.Errorf("the audit log grew after the end:\n%s", strings.TrimPrefix(after, before))
	}
	_ = f.state.store.Close()
	f.send(append(fake.Connects(f.house(), berlin, hm), fake.Step{Channels: true})...)
	time.Sleep(testwait.Never)
	if log := f.logs.String(); strings.Contains(log, "database is closed") {
		f.t.Errorf("the database was used after the end: %s", log)
	}
}

// The stop takes the notifications of ended requests away while the adapter still runs.
func TestTheStopClearsNotificationsWhileTheAdapterRuns(t *testing.T) {
	f := newFakePlatform(t, func(f *fakePlatform) {
		f.notifier.Fail = func(platform.Channel) error {
			if f.over.Load() {
				return errors.New("the adapter has ended")
			}
			return nil
		}
	})
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	d := f.question(1)
	f.press(d)
	f.stop()
	if code := f.ended(); code != ExitOK {
		t.Errorf("exit code %d", code)
	}
	if got := f.notifier.Cleared(); len(got) == 0 || got[0].Key != d.Message.Key {
		t.Errorf("cleared %v, want %q", got, d.Message.Key)
	}
	f.quietStore()
}

// An adapter that does not end with the gateway is left behind with a warning.
func TestTheStopDoesNotWaitForAnAdapterThatHangs(t *testing.T) {
	stuck := make(chan struct{})
	t.Cleanup(func() { close(stuck) })
	f := newFakePlatform(t, func(f *fakePlatform) { f.adapter.Stuck = stuck })
	f.connects()
	f.stop()
	if code := f.ended(); code != ExitOK || !strings.Contains(f.logs.String(), "adapter did not end with the gateway") {
		t.Errorf("exit code %d, log %s", code, f.logs)
	}
	f.quietStore()
}

// A command the adapter never answers is recorded as unknown before the gateway ends,
// whether the mandate allowed it or a person.
func TestTheStopRecordsACommandThatHangs(t *testing.T) {
	for name, tc := range map[string]struct{ entity, action string }{
		"allowed":   {"light.hall", "turn_on"},
		"confirmed": {"lock.front", "unlock"},
	} {
		t.Run(name, func(t *testing.T) {
			t.Parallel()
			release, begun := make(chan struct{}), make(chan struct{})
			t.Cleanup(func() { close(release) })
			f := newFakePlatform(t, func(f *fakePlatform) {
				f.executor.After = func(context.Context, platform.Command) { close(begun); <-release }
			})
			f.admit()
			f.connects()
			answered := make(chan struct{})
			go func() { defer close(answered); f.asks(tc.entity, tc.action) }()
			if name == "confirmed" {
				f.press(f.question(1))
			}
			select {
			case <-begun:
			case <-time.After(testwait.Long):
				t.Fatal("not executed")
			}
			f.stop()
			if code := f.ended(); code != ExitOK {
				t.Errorf("exit code %d", code)
			}
			<-answered
			if log := f.audit(); !strings.Contains(log, `"error":"outcome_unknown"`) {
				t.Errorf("audit log: %s", log)
			}
			f.quietStore()
		})
	}
}

// clearHangs is a notifier that never answers for a removal.
type clearHangs struct {
	*fake.Notifier
	release <-chan struct{}
}

func (c clearHangs) Clear(context.Context, platform.Channel, string) error {
	<-c.release
	return nil
}

func TestTheStopDoesNotWaitForARemovalThatHangs(t *testing.T) {
	release := make(chan struct{})
	t.Cleanup(func() { close(release) })
	f := newFakePlatform(t, func(f *fakePlatform) { f.adapter.Offers.Notifier = clearHangs{f.notifier, release} })
	f.admit()
	f.connects()
	f.asks("lock.front", "unlock")
	f.press(f.question(1))
	waitUntil(t, func() bool { return len(f.sent()) == 1 })
	f.stop()
	if code := f.ended(); code != ExitOK {
		t.Errorf("exit code %d", code)
	}
	f.quietStore()
}

// An adapter that ends by itself ends the gateway with a failure, and the log says why.
func TestTheGatewayEndsWithItsAdapter(t *testing.T) {
	for name, tc := range map[string]struct {
		err  error
		want string
	}{
		"credentials refused": {fake.Refused(), `"level":"ERROR","msg":"the platform refused the gateway's credentials","adapter":"hass"}`},
		"an error":            {errors.New("lost the wire"), `"level":"ERROR","msg":"the platform's adapter ended, stopping","adapter":"hass","error":"ended by itself: lost the wire"}`},
		"hostile text":        {errHostile, `"level":"ERROR","msg":"the platform's adapter ended, stopping","adapter":"hass","error":"ended by itself: lost the wire `},
		"no error":            {nil, `"level":"ERROR","msg":"the platform's adapter ended, stopping","adapter":"hass","error":"ended by itself"}`},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePlatform(t, nil)
			f.connects()
			f.adapter.End(tc.err)
			if code := f.ended(); code != ExitFailure || strings.Count(f.logs.String(), tc.want) != 1 || !fitForTheLog(f.logs.String()) {
				t.Errorf("exit code %d, log %s", code, f.logs)
			}
			f.quietStore()
		})
	}
}

// newCheckedGateway is newGateway with the parts of a once they are checked, as serve builds it.
func newCheckedGateway(ctx context.Context, s *state, a platform.Adapter, logger *slog.Logger) (*gateway, error) {
	offers, err := platform.CheckAdapter(a)
	if err != nil {
		return nil, err
	}
	return newGateway(ctx, s, a, offers, logger)
}

// bareGateway builds, without running it, a gateway on a with cfg.
func bareGateway(t *testing.T, cfg Config, a platform.Adapter) (*gateway, error) {
	t.Helper()
	return bareGatewayLogging(t, cfg, a, slog.New(slog.DiscardHandler))
}

func bareGatewayLogging(t *testing.T, cfg Config, a platform.Adapter, logger *slog.Logger) (*gateway, error) {
	t.Helper()
	s, err := openTestStore(t.Context(), newCLI(t).envVars["HM_DATA_DIR"])
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.store.Close() })
	cfg.Mode, cfg.MCPAddr = "container", "127.0.0.1:0"
	s.cfg = cfg
	g, err := newCheckedGateway(t.Context(), s, a, logger)
	if err == nil {
		t.Cleanup(func() { _ = g.listener.Close() })
	}
	return g, err
}

func TestTheGatewayRefusesAnAdapterItCannotUse(t *testing.T) {
	whole := platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil)}
	for name, a := range map[string]*fake.Adapter{
		"without an executor":            {ID: adapterName, Offers: platform.Parts{Identity: whole.Identity}},
		"without people":                 {ID: adapterName, Offers: platform.Parts{Executor: whole.Executor}},
		"of another name than the login": {ID: "knx", Offers: whole},
	} {
		if _, err := bareGateway(t, Config{}, a); err == nil {
			t.Errorf("an adapter %s was taken", name)
		}
	}
	// What a platform may lack: the gateway starts, without OAuth, notifications and phones.
	g, err := bareGateway(t, Config{PublicURL: "https://hm.example.org"}, &fake.Adapter{ID: adapterName, Offers: whole})
	if err != nil {
		t.Fatal(err)
	}
	if err := g.notifier.Send(t.Context(), ownersPhone, platform.Message{}); !errors.Is(err, platform.ErrUnreachableChannel) {
		t.Errorf("send: %v", err)
	}
	if g.uiLink() != "" {
		t.Errorf("link %q", g.uiLink())
	}
}

// Agents are admitted and the UI is opened with sign-ins of their own, each coming back to
// its own page; without a public URL the platform is asked for none.
func TestEachSignInHasItsOwnCallback(t *testing.T) {
	for name, tc := range map[string]struct {
		cfg  Config
		want []string
	}{
		"no public URL": {Config{}, nil},
		"agents only":   {Config{PublicURL: "https://hm.example.org"}, []string{oauth.CallbackPath}},
		"agents and the UI": {Config{PublicURL: "https://hm.example.org", Proxy: netip.MustParseAddr("127.0.0.1")},
			[]string{oauth.CallbackPath, api.DirectCallbackPath}},
	} {
		var callbacks []string
		a := &fake.Adapter{ID: adapterName, Offers: platform.Parts{Executor: fake.NewExecutor(), Identity: fake.NewIdentity(nil, nil),
			SignIn: func(callback string) (platform.SignIn, error) {
				callbacks = append(callbacks, callback)
				return &fake.SignIn{}, nil
			}}}
		if _, err := bareGateway(t, tc.cfg, a); err != nil {
			t.Errorf("%s: %v", name, err)
		}
		if !slices.Equal(callbacks, tc.want) {
			t.Errorf("%s: callbacks %v, want %v", name, callbacks, tc.want)
		}
	}
}

// After a reconnect nothing is decided before the new connection told the own account: as
// before the first one, the request is refused as unavailable.
func TestNothingIsDecidedBeforeTheNewConnectionToldTheAccount(t *testing.T) {
	for name, steps := range map[string][]fake.Step{
		"none":             nil,
		"empty":            {account(platform.Account{})},
		"no valid subject": {account(platform.Account{Subject: "h m"})},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFakePlatform(t, nil)
			f.admit()
			f.connects()
			f.goes()
			house := f.house()
			c := fake.Connects(house, berlin, hm)
			f.send(append([]fake.Step{c[0], c[1], c[3]}, steps...)...)
			waitUntil(t, f.gateway.catalog.Ready)
			if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, "unavailable") {
				t.Errorf("without the own account: %s", got)
			}
			if log := f.audit(); !strings.Contains(log, `"error":"service_user_unknown"`) || f.gateway.serviceUser() != "hm" {
				t.Errorf("own account %q, audit log %s", f.gateway.serviceUser(), log)
			}
			f.send(c[2])
			if got := f.asks("light.hall", "turn_on"); !strings.Contains(got, `"executed"`) {
				t.Errorf("with it: %s", got)
			}
		})
	}
}

// The gateway for agents asks the host, not the adapter, whether the platform is connected.
func TestExecutionIsConnectedAsTheHostSays(t *testing.T) {
	h, _ := watchedHost()
	e := execution{fake.NewExecutor(), h.connected}
	if e.Connected() {
		t.Error("connected before the first connection")
	}
	tell(t, h, up())
	if !e.Connected() {
		t.Error("not connected on a connection")
	}
	tell(t, h, down())
	if e.Connected() {
		t.Error("connected after its end")
	}
}

// A directory that comes while the gateway stops is left to the next start: nothing is
// stored with a context that ended, and the log has no failure of it.
func TestADirectoryAtTheStopIsLeftToTheNextStart(t *testing.T) {
	f := newFakePlatform(t, nil)
	f.connects()
	stopped, cancel := context.WithCancel(t.Context())
	cancel()
	f.gateway.followDirectory(stopped)
	house := f.house()
	house.Resources[0].ID, house.States[0].ID = "light.corridor", "light.corridor"
	f.send(fake.Step{Snapshot: &house})
	waitUntil(t, func() bool { _, ok := f.gateway.catalog.Lookup("light.corridor"); return ok })
	f.send(fake.Step{Snapshot: &house}) // the host takes one after the other: the first is done
	if log := f.logs.String(); strings.Contains(log, "not stored") || strings.Contains(log, "entity renamed") {
		t.Errorf("log: %s", log)
	}
}
