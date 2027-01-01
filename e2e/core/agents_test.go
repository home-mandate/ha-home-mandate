// SPDX-License-Identifier: AGPL-3.0-or-later

//go:build e2e

package core

import (
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/url"
	"regexp"
	"strings"
	"testing"
	"time"

	"github.com/home-mandate/spec"
	sdk "github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/home-mandate/ha-home-mandate/platform/fake/house"
)

// clientID is the OAuth client of the test agents: a free identifier, paired by code. The
// Authorization Code flow needs the client's metadata from a public https address, which the
// gateway checks and no test may switch off; it runs in the E2E tests with Home Assistant.
const clientID = "e2e-agent"

// agent is an admitted agent.
type agent struct {
	name   string
	access string
	c      *http.Client
}

type pairing struct {
	DeviceCode string `json:"device_code"`
	UserCode   string `json:"user_code"`
}

// form posts a form as an agent does, without a browser, and returns the JSON answer.
func (a *agent) form(t *testing.T, path string, values url.Values) (int, map[string]any) {
	t.Helper()
	resp, err := a.c.PostForm(env.public+path, values)
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	out := map[string]any{}
	if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
		t.Fatalf("%s = %d: %v", path, resp.StatusCode, err)
	}
	return resp.StatusCode, out
}

func text(m map[string]any, name string) string {
	s, _ := m[name].(string)
	return s
}

// requestPairing starts a pairing and returns the codes.
func (a *agent) requestPairing(t *testing.T) pairing {
	t.Helper()
	status, out := a.form(t, "/oauth/device_authorization", url.Values{"client_id": {clientID}})
	p := pairing{text(out, "device_code"), text(out, "user_code")}
	if status != http.StatusOK || p.DeviceCode == "" || p.UserCode == "" {
		t.Fatalf("device authorization = %d %v", status, out["error"])
	}
	env.secrets.add(p.DeviceCode, p.UserCode)
	return p
}

// poll asks for the tokens of p once; it returns the error code, empty if there are tokens.
func (a *agent) poll(t *testing.T, p pairing) string {
	t.Helper()
	status, out := a.form(t, "/oauth/token", url.Values{"grant_type": {"urn:ietf:params:oauth:grant-type:device_code"},
		"device_code": {p.DeviceCode}, "client_id": {clientID}})
	env.secrets.add(text(out, "access_token"), text(out, "refresh_token"))
	if status != http.StatusOK {
		if text(out, "error") == "" {
			t.Fatalf("token request = %d without an error code", status)
		}
		return text(out, "error")
	}
	a.access = text(out, "access_token")
	return ""
}

// decide signs user in on the pairing page, enters the code of p and submits the consent page
// with the form that choose makes of it. It returns the page after that, or the first one that
// refuses.
func decide(t *testing.T, p pairing, user string, choose func(consent page) url.Values) page {
	t.Helper()
	b := newBrowser(t)
	if back := b.signIn(b.get("/pair"), user); back.status != http.StatusSeeOther || back.location != "/pair" {
		return back
	}
	entry := b.get("/pair")
	if res := b.post("/pair", url.Values{"csrf": {b.token(entry)}, "code": {p.UserCode}}); res.status != http.StatusSeeOther {
		t.Fatalf("code entry = %d\n%s", res.status, res.body)
	}
	consent := b.get("/oauth/consent")
	form := choose(consent)
	form.Set("csrf", b.token(consent))
	return b.post("/oauth/consent", form)
}

// admission approves an agent as name with template, which the page names with the digest of
// what it showed.
func admission(t *testing.T, name, template string) func(page) url.Values {
	t.Helper()
	return func(consent page) url.Values {
		m := regexp.MustCompile(`value="(` + regexp.QuoteMeta(template) + `@sha256:[0-9a-f]{64})"`).FindStringSubmatch(consent.body)
		if m == nil {
			t.Fatalf("the consent page does not offer %s", template)
		}
		return url.Values{"action": {"approve"}, "name": {name}, "template": {m[1]}}
	}
}

// rule is a rule of a mandate.
type rule map[string]any

// ruleFor decides on actions on one device.
func ruleFor(device, decision string, actions ...string) rule {
	return rule{"id": "r-first", "resource": map[string]any{"entity_id": device}, "actions": actions, "decision": decision}
}

// asks makes the agent ask before it switches lamp; allows lets it switch.
func asks(lamp string) func(map[string]any) {
	return first(ruleFor(lamp, "ask", "turn_on", "turn_off"))
}
func allows(lamp string) func(map[string]any) {
	return first(ruleFor(lamp, "allow", "turn_on", "turn_off"))
}

// first puts r before the other rules.
func first(r rule) func(map[string]any) {
	return func(d map[string]any) { d["rules"] = append([]any{map[string]any(r)}, d["rules"].([]any)...) }
}

// answerTime is how long the approver has in a mandate of newAgent; patient gives them longer,
// for a request that stays open while the test does something else.
const answerTime = "PT10S"

func patient(d map[string]any) { setApproval(d, "PT170S") }

func setApproval(d map[string]any, timeout string) {
	settings := map[string]any{"timeout": timeout, "approvers": []any{env.ids[house.Approver]}}
	d["approval"] = settings
	for _, r := range d["rules"].([]any) {
		if rule := r.(map[string]any); rule["approval"] != nil {
			rule["approval"] = settings
		}
	}
}

// template imports the voice assistant mandate of the specification, with the household's
// approver and the edits, and returns its name.
func template(t *testing.T, edits ...func(map[string]any)) string {
	t.Helper()
	household(t)
	data, err := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	if err != nil {
		t.Fatal(err)
	}
	var doc map[string]any
	if err := json.Unmarshal(data, &doc); err != nil {
		t.Fatal(err)
	}
	setApproval(doc, answerTime)
	for _, edit := range edits {
		edit(doc)
	}
	mandate, err := json.Marshal(doc)
	if err != nil {
		t.Fatal(err)
	}
	name := "t-" + randomHex(4)
	cli(t, string(mandate), "mandate", "template", "import", name, "-")
	return name
}

// newAgent is an agent that admin-approver admitted by its pairing code, with the voice
// assistant mandate and the edits.
func newAgent(t *testing.T, name string, edits ...func(map[string]any)) *agent {
	t.Helper()
	mandate := template(t, edits...)
	a := &agent{name: name, c: newClient()}
	p := a.requestPairing(t)
	if res := decide(t, p, house.Approver, admission(t, name, mandate)); res.status != http.StatusOK {
		t.Fatalf("admission of %s = %d %q\n%s", name, res.status, res.location, res.body)
	}
	if code := a.poll(t, p); code != "" {
		t.Fatalf("tokens of %s: %s", name, code)
	}
	return a
}

// id is the client ID the gateway gave a, from the UI, as long as a is not revoked: an
// earlier agent of the same name may be (go test -count).
func (a *agent) id(t *testing.T, ui *browser) string {
	t.Helper()
	var agents []struct {
		ClientID    string  `json:"client_id"`
		DisplayName string  `json:"display_name"`
		RevokedAt   *string `json:"revoked_at"`
	}
	ui.ok(http.MethodGet, "agents", nil, &agents)
	for _, known := range agents {
		if known.DisplayName == a.name && known.RevokedAt == nil {
			return known.ClientID
		}
	}
	t.Fatalf("no agent %q in the UI", a.name)
	return ""
}

// status is the HTTP status of an MCP request with a's token.
func (a *agent) status(t *testing.T) int {
	t.Helper()
	req, err := http.NewRequest(http.MethodPost, env.public+"/mcp", strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list","params":{}}`))
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("Accept", "application/json, text/event-stream")
	req.Header.Set("Authorization", "Bearer "+a.access)
	resp, err := a.c.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	return resp.StatusCode
}

type bearer struct {
	token string
	next  http.RoundTripper
}

func (b bearer) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+b.token)
	return b.next.RoundTrip(r)
}

// session is an MCP session of a, with a real client.
type session struct{ *sdk.ClientSession }

func (a *agent) connect(t *testing.T) session {
	t.Helper()
	client := sdk.NewClient(&sdk.Implementation{Name: clientID, Version: "1"}, nil)
	s, err := client.Connect(context.Background(), &sdk.StreamableClientTransport{Endpoint: env.public + "/mcp",
		HTTPClient: &http.Client{Transport: bearer{a.access, a.c.Transport}, Timeout: a.c.Timeout}}, nil)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	t.Cleanup(func() { _ = s.Close() }) // the gateway may have gone
	return session{s}
}

// ready connects and waits until the gateway has the devices of the house.
func (a *agent) ready(t *testing.T) session {
	t.Helper()
	s := a.connect(t)
	s.ready(t)
	return s
}

func (s session) ready(t *testing.T) {
	t.Helper()
	eventually(t, "the gateway to know the house", func() bool { return s.call("list_devices", nil).err == "" })
}

// result is the answer to a tool call: its structured content or the text of its error.
type result struct {
	out map[string]any
	err string
}

func (r result) status() string { return text(r.out, "status") }

func (s session) call(tool string, args map[string]any) result {
	res, err := s.CallTool(context.Background(), &sdk.CallToolParams{Name: tool, Arguments: args})
	if err != nil {
		return result{err: "protocol: " + err.Error()}
	}
	if res.IsError {
		var texts []string
		for _, c := range res.Content {
			if tc, ok := c.(*sdk.TextContent); ok {
				texts = append(texts, tc.Text)
			}
		}
		if len(texts) == 0 {
			return result{err: "error without text"}
		}
		return result{err: strings.Join(texts, " ")}
	}
	data, err := json.Marshal(res.StructuredContent)
	if err != nil {
		return result{err: "protocol: " + err.Error()}
	}
	r := result{out: map[string]any{}}
	if err := json.Unmarshal(data, &r.out); err != nil {
		return result{err: "protocol: " + err.Error()}
	}
	return r
}

func (s session) perform(device, action string) result {
	return s.call("perform_action", map[string]any{"entity_id": device, "action": action, "reason": "The parcel service is at the door"})
}

// start is perform in the background, for a call that waits for a person or a device.
func (s session) start(device, action string) <-chan result {
	ch := make(chan result, 1)
	go func() { ch <- s.perform(device, action) }()
	return ch
}

// await is the result of start.
func await(t *testing.T, ch <-chan result) result {
	t.Helper()
	select {
	case r := <-ch:
		return r
	case <-time.After(45 * time.Second):
		t.Fatal("the tool call did not return")
		return result{}
	}
}

// pending is the result of a call that nobody answered within HM_APPROVAL_WAIT: the ID of the
// request.
func pending(t *testing.T, r result) string {
	t.Helper()
	id := text(r.out, "approval_id")
	if r.err != "" || r.status() != "pending" || id == "" {
		t.Fatalf("result = %v, %q, want pending", r.out, r.err)
	}
	return id
}

// outcome asks for the request id until it has ended. approval_status waits itself.
func (s session) outcome(t *testing.T, id string) result {
	t.Helper()
	deadline := time.Now().Add(45 * time.Second)
	for {
		r := s.call("approval_status", map[string]any{"approval_id": id})
		if r.err != "" || r.status() != "pending" {
			return r
		}
		if time.Now().After(deadline) {
			t.Fatal("still pending")
		}
	}
}

// settled is the end of a request whose call gave r.
func (s session) settled(t *testing.T, r result) result {
	t.Helper()
	if r.err == "" && r.status() == "pending" {
		return s.outcome(t, pending(t, r))
	}
	return r
}

func expectExecuted(t *testing.T, r result) {
	t.Helper()
	if r.err != "" || r.status() != "executed" {
		t.Fatalf("result = %v, %q, want executed", r.out, r.err)
	}
}

func expectError(t *testing.T, r result, want string) {
	t.Helper()
	if r.err != want {
		t.Errorf("result = %v, %q, want %q", r.out, r.err, want)
	}
}
