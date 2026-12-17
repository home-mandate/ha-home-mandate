// SPDX-License-Identifier: AGPL-3.0-or-later

package pdp

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/home-mandate/spec"
	"github.com/home-mandate/spec/evaluator"
	"github.com/home-mandate/spec/rfc3339"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
)

// fakeMandates returns the same candidates for every agent.
type fakeMandates struct {
	candidates []mandate.Candidate
	err        error
}

func (f fakeMandates) Candidates(context.Context, string) ([]mandate.Candidate, error) {
	return f.candidates, f.err
}

// stored is a candidate of the document with its digest (empty if it does not parse).
// stored is a candidate as the store returns it: with the id and digest of the mandate,
// as the store records them next to the document.
func stored(doc []byte, info mandate.Info) mandate.Candidate {
	if m, err := evaluator.Parse(doc); err == nil {
		if info.Digest == "" {
			info.Digest = m.Digest()
		}
		if info.ID == "" {
			info.ID = m.ID()
		}
	}
	return mandate.Candidate{Info: info, Stored: evaluator.NewStored(doc, evaluator.StatusActive)}
}

type fakeCatalog map[string]catalog.Device

func (f fakeCatalog) Lookup(id string) (catalog.Device, bool) {
	d, ok := f[id]
	return d, ok
}

type conformanceCase struct {
	ID            string          `json:"id"`
	Mandate       string          `json:"mandate"`
	MandateInline json.RawMessage `json:"mandate_inline"`
	// MandateBase64 carries the bytes of the document (SPEC-v0 section 10.2); encoding/json
	// decodes it.
	MandateBase64 []byte `json:"mandate_base64"`
	RawResource   struct {
		EntityID string   `json:"entity_id"`
		Category string   `json:"category"`
		Areas    []string `json:"areas"`
		Critical bool     `json:"critical"`
	} `json:"resource"`
	Action          string                     `json:"action"`
	Parameters      map[string]json.RawMessage `json:"parameters"`
	Time            string                     `json:"time"`
	Timezone        string                     `json:"timezone"`
	Revoked         bool                       `json:"revoked"`
	Selected        *string                    `json:"selected"`
	Expected        string                     `json:"expected"`
	Reason          string                     `json:"reason"`
	RuleID          *string                    `json:"rule_id"`
	ApprovalTimeout string                     `json:"approval_timeout"`
	Enforced        *bool                      `json:"enforced"`
	Confirm         bool                       `json:"confirm"`
	LimitedRules    []string                   `json:"limited_rules"`
	Why             string                     `json:"why"`
}

func loadCases(t *testing.T) []conformanceCase {
	t.Helper()
	data, err := fs.ReadFile(spec.FS(), spec.CasesPath)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []conformanceCase `json:"cases"`
	}
	if err := json.Unmarshal(data, &file); err != nil {
		t.Fatal(err)
	}
	if len(file.Cases) == 0 {
		t.Fatal("no cases")
	}
	return file.Cases
}

// pdpFor builds a PDP whose sources answer with the inputs of the case: the catalog
// knows the resource, the clock returns the case time, the household zone is the case
// zone, and the mandate store has the case mandate as the agent's only candidate.
func pdpFor(t *testing.T, c conformanceCase) (*PDP, string) {
	t.Helper()
	doc := []byte(c.MandateInline)
	if c.MandateBase64 != nil {
		doc = c.MandateBase64
	}
	if c.Mandate != "" {
		var err error
		if doc, err = fs.ReadFile(spec.FS(), c.Mandate); err != nil {
			t.Fatal(err)
		}
	}
	var meta struct {
		Principal string `json:"principal"`
		Agent     struct {
			ClientID string `json:"client_id"`
		} `json:"agent"`
	}
	_ = json.Unmarshal(doc, &meta)
	at, err := rfc3339.Parse(c.Time)
	if err != nil {
		t.Fatalf("%s: time %q: %v", c.ID, c.Time, err)
	}
	r := c.RawResource
	p := New(Config{
		Principal: meta.Principal,
		Mandates:  fakeMandates{candidates: []mandate.Candidate{stored(doc, mandate.Info{})}},
		Catalog:   catalogFor(r.EntityID, r.Category, r.Areas, r.Critical),
		TimeZone:  func() string { return c.Timezone },
		Now:       func() time.Time { return at },
	})
	return p, meta.Agent.ClientID
}

// catalogFor knows the resource of a case; a case without category stands for a
// resource the directory does not contain (SPEC-v0 section 4).
func catalogFor(entityID, category string, areas []string, critical bool) fakeCatalog {
	if category == "" {
		return fakeCatalog{}
	}
	return fakeCatalog{entityID: {EntityID: entityID, Category: category, Areas: areas, Critical: critical}}
}

func post(t *testing.T, url string, body any) (*http.Response, Response) {
	t.Helper()
	data, _ := json.Marshal(body)
	resp, err := http.Post(url+"/access/v1/evaluation", "application/json", bytes.NewReader(data))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out Response
	_ = json.NewDecoder(resp.Body).Decode(&out)
	return resp, out
}

// Every conformance case of the specification runs against the AuthZEN endpoint over HTTP.
// A revoked mandate is never a candidate of the selection (SPEC-v0 section 4.3); those
// cases belong to the evaluator class, the selection cases cover them for the PDP.
func TestConformanceCasesOverHTTP(t *testing.T) {
	for _, c := range loadCases(t) {
		// A clock always has a point in time: a case whose time is none concerns the request
		// a PEP could not express, and tools/conformance runs it through the test interface.
		if _, err := rfc3339.Parse(c.Time); c.Revoked || err != nil {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			p, clientID := pdpFor(t, c)
			srv := httptest.NewServer(p.Handler())
			defer srv.Close()
			resp, got := post(t, srv.URL, Request{
				Subject:  Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: p.cfg.Principal}},
				Action:   Action{Name: c.Action, Properties: c.Parameters},
				Resource: Resource{Type: c.RawResource.Category, ID: c.RawResource.EntityID, Properties: ResourceProperties{Areas: c.RawResource.Areas}},
				Context:  RequestContext{Time: c.Time},
			})
			if resp.StatusCode != http.StatusOK {
				t.Fatalf("status %d", resp.StatusCode)
			}
			if got.Decision != (c.Expected == "allow") || got.Context.Outcome != c.Expected || got.Context.Reason != c.Reason {
				t.Errorf("%s (%s): got %+v, want %s/%s", c.ID, c.Why, got, c.Expected, c.Reason)
			}
			wantRule := ""
			if c.RuleID != nil {
				wantRule = *c.RuleID
			}
			if got.Context.RuleID != wantRule || got.Context.ApprovalTimeout != c.ApprovalTimeout {
				t.Errorf("%s: rule %q timeout %q, want %q %q", c.ID, got.Context.RuleID, got.Context.ApprovalTimeout, wantRule, c.ApprovalTimeout)
			}
			if notEnforced := c.Enforced != nil && !*c.Enforced; notEnforced != (got.Context.Enforced != nil && !*got.Context.Enforced) {
				t.Errorf("%s: enforced %v, want not enforced %t", c.ID, got.Context.Enforced, notEnforced)
			}
			checkConfirm(t, c.ID, c.Confirm, got.Context)
			if !slices.Equal(got.Context.LimitedRules, c.LimitedRules) {
				t.Errorf("%s: limited_rules %v, want %v", c.ID, got.Context.LimitedRules, c.LimitedRules)
			}
			if c.Reason != "invalid_mandate" && (!strings.HasPrefix(got.Context.MandateDigest, "sha256:") || got.Context.MandateID == "") {
				t.Errorf("%s: mandate_digest or mandate_id missing: %+v", c.ID, got.Context)
			}
		})
	}
}

func voice(t testing.TB) (Config, string) {
	t.Helper()
	doc, _ := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	m, err := evaluator.Parse(doc)
	if err != nil {
		t.Fatal(err)
	}
	return Config{
		Principal: "household:hm-7f3a",
		Mandates: fakeMandates{candidates: []mandate.Candidate{{Stored: evaluator.NewStored(doc, evaluator.StatusActive),
			Info: mandate.Info{ID: "m-voice-assistant", Digest: m.Digest(), MaxActionsPerHour: 60}}}},
		Catalog: fakeCatalog{
			"light.kitchen": {EntityID: "light.kitchen", Category: "light", Areas: []string{"kitchen"}},
			"camera.porch":  {EntityID: "camera.porch", Category: "camera", Areas: []string{"porch"}},
			"lock.front":    {EntityID: "lock.front", Category: "lock", Areas: []string{"hallway"}},
		},
		TimeZone: func() string { return "Europe/Berlin" },
		Now:      func() time.Time { return time.Date(2026, 10, 6, 12, 0, 0, 0, time.UTC) },
	}, "hm-client:voice-7c21e9a4"
}

func TestInputsComeFromThePEPNotTheRequest(t *testing.T) {
	cfg, clientID := voice(t)
	p := New(cfg)
	// The agent claims the camera is a light in the kitchen; the catalog says camera.
	got := p.Evaluate(context.Background(), Request{
		Subject:  Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: cfg.Principal}},
		Action:   Action{Name: "turn_on"},
		Resource: Resource{Type: "light", ID: "camera.porch", Properties: ResourceProperties{Areas: []string{"kitchen"}}},
		Context:  RequestContext{Time: "2026-01-01T00:00:00Z"},
	})
	if got.Decision || got.Context.Reason != "unknown_action" {
		t.Errorf("Evaluate = %+v, want deny unknown_action (turn_on is no camera action)", got)
	}
}

func TestDecideReportsTheResolvedInputs(t *testing.T) {
	cfg, clientID := voice(t)
	d, err := New(cfg).Decide(context.Background(), clientID, "lock.front", "unlock", nil)
	if err != nil {
		t.Fatal(err)
	}
	if d.Result.Decision != evaluator.Ask || d.Resource.Category != "lock" || !slices.Equal(d.Resource.Areas, []string{"hallway"}) ||
		d.TimeZone != "Europe/Berlin" || !d.Time.Equal(cfg.Now()) || d.MandateID != "m-voice-assistant" ||
		d.MaxActionsPerHour != 60 || d.Status != evaluator.StatusActive || !d.Known {
		t.Errorf("Decide = %+v", d)
	}
}

func TestUnknownEntityIsDenied(t *testing.T) {
	cfg, clientID := voice(t)
	d, err := New(cfg).Decide(context.Background(), clientID, "light.unknown", "turn_on", nil)
	if err != nil || d.Result.Decision != evaluator.Deny || d.Result.Reason != evaluator.ReasonUnknownResource || d.Known {
		t.Errorf("Decide = %+v, %v; want deny with unknown_resource for an unknown entity", d, err)
	}
	// Another spelling of a known entity is another, unknown resource (SPEC-v0 section 3.4).
	d, _ = New(cfg).Decide(context.Background(), clientID, "Light.kitchen", "turn_on", nil)
	if d.Result.Decision != evaluator.Deny || d.Result.Reason != evaluator.ReasonUnknownResource {
		t.Errorf("Decide for another spelling = %+v, want unknown_resource", d.Result)
	}
}

func TestMissingMandateIsDenied(t *testing.T) {
	cfg, clientID := voice(t)
	cfg.Mandates = fakeMandates{}
	d, err := New(cfg).Decide(context.Background(), clientID, "light.kitchen", "turn_on", nil)
	if err != nil || d.Result.Decision != evaluator.Deny || d.Result.Reason != evaluator.ReasonNoMandate {
		t.Errorf("Decide = %+v, %v", d, err)
	}
	cfg.Mandates = fakeMandates{err: errors.New("database gone")}
	d, err = New(cfg).Decide(context.Background(), clientID, "light.kitchen", "turn_on", nil)
	if err == nil || d.Result.Decision != evaluator.Deny {
		t.Errorf("Decide with a store error = %+v, %v; want deny and the error", d, err)
	}
	if got := New(cfg).Evaluate(context.Background(), Request{
		Subject: Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: cfg.Principal}},
		Action:  Action{Name: "turn_on"}, Resource: Resource{ID: "light.kitchen"},
	}); got.Decision || got.Context.Outcome != "deny" {
		t.Errorf("Evaluate with a store error = %+v", got)
	}
}

func TestEvaluateChecksSubject(t *testing.T) {
	cfg, clientID := voice(t)
	p := New(cfg)
	for name, tt := range map[string]struct {
		subject Subject
		reason  string
	}{
		"other household":      {Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: "household:other"}}, "no_mandate"},
		"no id":                {Subject{Type: "agent", Properties: SubjectProperties{Principal: cfg.Principal}}, "invalid_request"},
		"principal no pattern": {Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: "home"}}, "invalid_request"},
		"not an agent":         {Subject{Type: "user", ID: clientID, Properties: SubjectProperties{Principal: cfg.Principal}}, "invalid_request"},
	} {
		got := p.Evaluate(context.Background(), Request{Subject: tt.subject, Action: Action{Name: "turn_on"}, Resource: Resource{ID: "light.kitchen"}})
		if got.Decision || got.Context.Outcome != "deny" || got.Context.Reason != tt.reason || got.Context.MandateDigest != "" || got.Context.MandateID != "" {
			t.Errorf("%s: %+v", name, got)
		}
	}
}

func TestHandlerRejectsBadRequests(t *testing.T) {
	cfg, _ := voice(t)
	srv := httptest.NewServer(New(cfg).Handler())
	defer srv.Close()

	resp, err := http.Get(srv.URL + "/access/v1/evaluation")
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusMethodNotAllowed {
		t.Errorf("GET: %d", resp.StatusCode)
	}
	for name, body := range map[string]string{
		"malformed":  `{`,
		"two values": `{} {}`,
		"too large":  `{"subject":{"type":"agent","id":"` + strings.Repeat("a", 70000) + `"}}`,
	} {
		resp, err := http.Post(srv.URL+"/access/v1/evaluation", "application/json", strings.NewReader(body))
		if err != nil {
			t.Fatal(err)
		}
		resp.Body.Close()
		if resp.StatusCode != http.StatusBadRequest {
			t.Errorf("%s: status %d, want 400", name, resp.StatusCode)
		}
	}
	resp, err = http.Post(srv.URL+"/other", "application/json", strings.NewReader(`{}`))
	if err != nil {
		t.Fatal(err)
	}
	resp.Body.Close()
	if resp.StatusCode != http.StatusNotFound {
		t.Errorf("other path: %d", resp.StatusCode)
	}
}

func TestListenOnlyOnLoopback(t *testing.T) {
	cfg, _ := voice(t)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	addr, err := New(cfg).ListenAndServe(ctx, "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	if !strings.HasPrefix(addr, "127.0.0.1:") {
		t.Errorf("addr = %s", addr)
	}
	for _, bad := range []string{"0.0.0.0:0", ":0", "nonsense"} {
		if _, err := New(cfg).ListenAndServe(ctx, bad); err == nil {
			t.Errorf("listening on %q was allowed", bad)
		}
	}
	resp, out := post(t, "http://"+addr, Request{Subject: Subject{Type: "agent", ID: "x"}, Resource: Resource{ID: "light.kitchen"}, Action: Action{Name: "read"}})
	if resp.StatusCode != http.StatusOK || out.Decision {
		t.Errorf("loopback endpoint: %d %+v", resp.StatusCode, out)
	}
}

func TestAdditionalAuthZENMembersAreIgnored(t *testing.T) {
	cfg, clientID := voice(t)
	srv := httptest.NewServer(New(cfg).Handler())
	defer srv.Close()
	body := `{"subject":{"type":"agent","id":"` + clientID + `","properties":{"principal":"` + cfg.Principal + `","x":1}},` +
		`"action":{"name":"turn_on"},"resource":{"type":"light","id":"light.kitchen"},"context":{"time":"2026-10-06T12:00:00Z","foo":"bar"},"extra":true}`
	resp, err := http.Post(srv.URL+"/access/v1/evaluation", "application/json", strings.NewReader(body))
	if err != nil {
		t.Fatal(err)
	}
	defer resp.Body.Close()
	var out Response
	_ = json.NewDecoder(resp.Body).Decode(&out)
	if resp.StatusCode != http.StatusOK || !out.Decision {
		t.Errorf("status %d, %+v", resp.StatusCode, out)
	}
}

func TestSnapshotDecidesManyOnOneMandate(t *testing.T) {
	cfg, clientID := voice(t)
	s, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil {
		t.Fatal(err)
	}
	if s.Decide("light.kitchen", "turn_on", nil).Result.Decision != evaluator.Allow ||
		s.Decide("lock.front", "unlock", nil).Result.Decision != evaluator.Ask || s.MaxActionsPerHour() != 60 {
		t.Error("snapshot decisions differ from the mandate")
	}
}

func TestEvaluatePassesParametersAndApprovers(t *testing.T) {
	cfg, clientID := voice(t)
	p := New(cfg)
	subject := Subject{Type: "agent", ID: clientID, Properties: SubjectProperties{Principal: cfg.Principal}}
	got := p.Evaluate(context.Background(), Request{Subject: subject, Action: Action{Name: "unlock"}, Resource: Resource{ID: "lock.front"}})
	if got.Context.Outcome != "ask" || got.Context.ApprovalTimeout == "" || len(got.Context.Approvers) == 0 {
		t.Errorf("ask without approval settings: %+v", got)
	}
	for name, properties := range map[string]map[string]json.RawMessage{
		"fraction":  {"brightness": json.RawMessage(`50.5`)},
		"too large": {"brightness": json.RawMessage(`9007199254740992`)},
		"no number": {"brightness": json.RawMessage(`true`)},
		"null":      {"brightness": json.RawMessage(`null`)},
	} {
		got := p.Evaluate(context.Background(), Request{Subject: subject, Action: Action{Name: "set", Properties: properties}, Resource: Resource{ID: "light.kitchen"}})
		if got.Decision || got.Context.Reason != "invalid_request" {
			t.Errorf("%s: %+v, want invalid_request", name, got)
		}
	}
	// A parameter the action does not declare makes the request invalid (SPEC-v0 section 4 step 0).
	got = p.Evaluate(context.Background(), Request{Subject: subject, Action: Action{Name: "turn_on", Properties: map[string]json.RawMessage{"brightness": json.RawMessage(`50`)}}, Resource: Resource{ID: "light.kitchen"}})
	if got.Decision || got.Context.Reason != "invalid_request" {
		t.Errorf("undeclared parameter: %+v, want invalid_request", got)
	}
	got = p.Evaluate(context.Background(), Request{Subject: subject, Action: Action{Name: "set", Properties: map[string]json.RawMessage{"brightness": json.RawMessage(`5e1`)}}, Resource: Resource{ID: "light.kitchen"}})
	if !got.Decision {
		t.Errorf("integer parameter written as 5e1: %+v", got)
	}
}

func TestCriticalEntityNeedsConfirmation(t *testing.T) {
	cfg, clientID := voice(t)
	catalog := cfg.Catalog.(fakeCatalog)
	device := catalog["light.kitchen"]
	device.Critical = true
	catalog["light.kitchen"] = device
	d, _ := New(cfg).Decide(context.Background(), clientID, "light.kitchen", "turn_on", nil)
	if d.Result.Decision != evaluator.Ask || d.Result.Reason != evaluator.ReasonCriticalDemotion || !d.Resource.Critical {
		t.Errorf("Decide on an entity marked as critical = %+v", d.Result)
	}
}

// Every selection case of the specification (SPEC-v0 section 4.3) runs against the AuthZEN
// endpoint: the store returns all mandates of the case, revoked ones included with their
// status, and the PDP selects. A revoked mandate alone is revoked and named in mandate_id,
// two current ones are ambiguous.
func TestSelectionCasesOverHTTP(t *testing.T) {
	data, err := fs.ReadFile(spec.FS(), spec.SelectionCasesPath)
	if err != nil {
		t.Fatal(err)
	}
	var file struct {
		Cases []struct {
			conformanceCase
			Mandates []struct {
				MandateInline json.RawMessage `json:"mandate_inline"`
				Revoked       bool            `json:"revoked"`
			} `json:"mandates"`
			Subject struct {
				ClientID  string `json:"client_id"`
				Principal string `json:"principal"`
			} `json:"subject"`
		} `json:"cases"`
	}
	if err := json.Unmarshal(data, &file); err != nil || len(file.Cases) == 0 {
		t.Fatalf("selection cases: %v", err)
	}
	for _, c := range file.Cases {
		// As above: a time that is none cannot come from a clock; tools/conformance runs
		// those cases through the test interface.
		if _, err := rfc3339.Parse(c.Time); err != nil {
			continue
		}
		t.Run(c.ID, func(t *testing.T) {
			var candidates []mandate.Candidate
			for _, m := range c.Mandates {
				cand := stored(m.MandateInline, mandate.Info{})
				if m.Revoked {
					cand.Info.Status = mandate.StatusRevoked
					cand.Stored = evaluator.NewStored(m.MandateInline, evaluator.StatusRevoked)
				}
				candidates = append(candidates, cand)
			}
			at, err := rfc3339.Parse(c.Time)
			if err != nil {
				t.Fatal(err)
			}
			r := c.RawResource
			p := New(Config{Principal: c.Subject.Principal, Mandates: fakeMandates{candidates: candidates},
				Catalog:  catalogFor(r.EntityID, r.Category, r.Areas, r.Critical),
				TimeZone: func() string { return c.Timezone }, Now: func() time.Time { return at }})
			srv := httptest.NewServer(p.Handler())
			defer srv.Close()
			resp, got := post(t, srv.URL, Request{
				Subject:  Subject{Type: "agent", ID: c.Subject.ClientID, Properties: SubjectProperties{Principal: c.Subject.Principal}},
				Action:   Action{Name: c.Action, Properties: c.Parameters},
				Resource: Resource{ID: r.EntityID},
			})
			if resp.StatusCode != http.StatusOK || got.Decision != (c.Expected == "allow") || got.Context.Outcome != c.Expected || got.Context.Reason != c.Reason {
				t.Errorf("%s (%s): got %+v, want %s/%s", c.ID, c.Why, got, c.Expected, c.Reason)
			}
			if got.Context.ApprovalTimeout != c.ApprovalTimeout {
				t.Errorf("%s: approval_timeout %q, want %q", c.ID, got.Context.ApprovalTimeout, c.ApprovalTimeout)
			}
			// mandate_id names the selected mandate, or the revoked one the result names (SPEC-v0 section 6).
			wantID := ""
			if c.Selected != nil {
				wantID = *c.Selected
			}
			if got.Context.MandateID != wantID {
				t.Errorf("%s: mandate_id %q, want %q", c.ID, got.Context.MandateID, wantID)
			}
			checkConfirm(t, c.ID, c.Confirm, got.Context)
		})
	}
}

// checkConfirm checks confirm of an AuthZEN response (SPEC-v0 section 6): true, with the
// approval settings, exactly for a deny that is not enforced and requires a confirmation.
func checkConfirm(t *testing.T, id string, want bool, got ResponseContext) {
	t.Helper()
	if got.Confirm != want {
		t.Errorf("%s: confirm %t, want %t", id, got.Confirm, want)
	}
	if want && (got.ApprovalTimeout == "" || len(got.Approvers) == 0 || got.Enforced == nil || *got.Enforced) {
		t.Errorf("%s: confirm without approval settings or enforced: false: %+v", id, got)
	}
}

// The rate limit is known before a mandate is selected: the strictest of the candidates.
func TestRateLimitOfTheCandidates(t *testing.T) {
	cfg, clientID := voice(t)
	doc, _ := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{
		stored(doc, mandate.Info{MaxActionsPerHour: 60}), stored(doc, mandate.Info{MaxActionsPerHour: 0}), stored(doc, mandate.Info{MaxActionsPerHour: 20}),
	}}
	snap, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil || snap.MaxActionsPerHour() != 20 {
		t.Errorf("MaxActionsPerHour = %d, %v", snap.MaxActionsPerHour(), err)
	}
	cfg.Mandates = fakeMandates{}
	if snap, _ := New(cfg).Snapshot(context.Background(), clientID); snap.MaxActionsPerHour() != 0 {
		t.Errorf("without a mandate = %d", snap.MaxActionsPerHour())
	}
	// A candidate without a limit does not lift the limit of the others, wherever it
	// stands; a revoked candidate does not count; a tie keeps the limit.
	for name, tc := range map[string]struct {
		infos []mandate.Info
		want  int
	}{
		"unlimited last":  {[]mandate.Info{{MaxActionsPerHour: 60}, {MaxActionsPerHour: 20}, {MaxActionsPerHour: 0}}, 20},
		"unlimited first": {[]mandate.Info{{MaxActionsPerHour: 0}, {MaxActionsPerHour: 30}}, 30},
		"all unlimited":   {[]mandate.Info{{MaxActionsPerHour: 0}, {MaxActionsPerHour: 0}}, 0},
		"revoked lower":   {[]mandate.Info{{MaxActionsPerHour: 60}, {MaxActionsPerHour: 5, Status: mandate.StatusRevoked}}, 60},
		"tie":             {[]mandate.Info{{MaxActionsPerHour: 7}, {MaxActionsPerHour: 7}}, 7},
	} {
		var candidates []mandate.Candidate
		for _, info := range tc.infos {
			candidates = append(candidates, stored(doc, info))
		}
		cfg.Mandates = fakeMandates{candidates: candidates}
		snap, err := New(cfg).Snapshot(context.Background(), clientID)
		if err != nil || snap.MaxActionsPerHour() != tc.want {
			t.Errorf("%s: MaxActionsPerHour = %d, %v, want %d", name, snap.MaxActionsPerHour(), err, tc.want)
		}
	}
}

// The endpoint does not wait for slow clients for ever (Slowloris): fixed timeouts for
// the header, the whole request and the answer.
func TestServerHasTimeouts(t *testing.T) {
	srv := server(http.NotFoundHandler())
	if srv.ReadHeaderTimeout != 5*time.Second || srv.ReadTimeout != 10*time.Second || srv.WriteTimeout != 10*time.Second {
		t.Errorf("timeouts header %v, read %v, write %v", srv.ReadHeaderTimeout, srv.ReadTimeout, srv.WriteTimeout)
	}
}

// An invalid stored mandate has no digest from the evaluation; the decision still names
// it, so that the audit entry says which mandate denied.
func TestInvalidMandateIsNamed(t *testing.T) {
	cfg, clientID := voice(t)
	cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{{Stored: evaluator.NewStored(nil, evaluator.StatusActive),
		Info: mandate.Info{ID: "m-broken", Digest: "sha256:" + strings.Repeat("a", 64), MaxActionsPerHour: 5}}}}
	d, err := New(cfg).Decide(context.Background(), clientID, "light.kitchen", "turn_on", nil)
	if err != nil || d.Result.Reason != evaluator.ReasonInvalidMandate || d.MandateID != "m-broken" || d.StoredDigest == "" || d.MaxActionsPerHour != 5 {
		t.Errorf("Decide = %+v, %v", d, err)
	}
}

// SPEC-v0 section 11.2: the count belongs to the mandate; an agent without one is counted
// on its own.
func TestRateKeyIsTheMandate(t *testing.T) {
	cfg, clientID := voice(t)
	snap, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil || snap.RateKey() != "mandate:m-voice-assistant" {
		t.Errorf("RateKey = %q, %v", snap.RateKey(), err)
	}
	cfg.Mandates = fakeMandates{}
	if snap, _ := New(cfg).Snapshot(context.Background(), clientID); snap.RateKey() != "agent:"+clientID {
		t.Errorf("without a mandate = %q", snap.RateKey())
	}
	if RateKey("a", "m") == RateKey("m", "") || RateKey("x", "") == RateKey("y", "x") {
		t.Error("keys of agents and mandates can collide")
	}
}

// A renamed entity whose rename nobody resolved yet: rules on its former ID keep applying,
// the stricter evaluation wins (fail closed).
func TestRulesOnAFormerIDKeepApplying(t *testing.T) {
	rule := func(id string, resource map[string]any, decision string) map[string]any {
		return map[string]any{"id": id, "resource": resource, "actions": []any{"turn_on"}, "decision": decision}
	}
	allSwitches := rule("r-switches", map[string]any{"category": "switch"}, "allow")
	for name, tc := range map[string]struct {
		rules   []map[string]any
		formers []string
		want    evaluator.Decision
		former  string
	}{
		"deny on the former ID wins":             {[]map[string]any{allSwitches, rule("r-gate", map[string]any{"entity_id": "switch.gate_opener"}, "deny")}, []string{"switch.gate_opener"}, evaluator.Deny, "switch.gate_opener"},
		"ask on the former ID wins":              {[]map[string]any{allSwitches, rule("r-gate", map[string]any{"entity_id": "switch.gate_opener"}, "ask")}, []string{"switch.gate_opener"}, evaluator.Ask, "switch.gate_opener"},
		"resolved: the broad rule applies":       {[]map[string]any{allSwitches, rule("r-gate", map[string]any{"entity_id": "switch.gate_opener"}, "deny")}, nil, evaluator.Allow, ""},
		"a former ID no rule names":              {[]map[string]any{allSwitches}, []string{"switch.gate_opener"}, evaluator.Allow, ""},
		"an allow on the former ID adds nothing": {[]map[string]any{rule("r-gate", map[string]any{"entity_id": "switch.gate_opener"}, "allow")}, []string{"switch.gate_opener"}, evaluator.Deny, ""},
		"a chain of renames":                     {[]map[string]any{allSwitches, rule("r-gate", map[string]any{"entity_id": "switch.gate"}, "deny")}, []string{"switch.gate_opener", "switch.gate"}, evaluator.Deny, "switch.gate"},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, clientID := voice(t)
			d := voiceWithRules(tc.rules...)
			c := stored(d, mandate.Info{ID: "m-voice-assistant"})
			c.Entities = mandate.NamedEntities(d)
			cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{c}}
			cfg.Catalog = fakeCatalog{"switch.garage_opener": {EntityID: "switch.garage_opener", Category: "switch", Formers: tc.formers}}
			got, err := New(cfg).Decide(context.Background(), clientID, "switch.garage_opener", "turn_on", nil)
			if err != nil || got.Result.Decision != tc.want || got.Former != tc.former || got.Resource.EntityID != "switch.garage_opener" {
				t.Errorf("Decide = %+v, %v; want %s by former %q", got, err, tc.want, tc.former)
			}
		})
	}
}

// In audit mode a deny that is not enforced weighs less than an ask: it is executed
// without asking anyone. An ask on a former ID wins over it, and a deny that requires a
// confirmation over a plain one (fail closed).
func TestRulesOnAFormerIDInAuditMode(t *testing.T) {
	rule := func(id string, resource map[string]any, decision string) map[string]any {
		return map[string]any{"id": id, "resource": resource, "actions": []any{"turn_on"}, "decision": decision}
	}
	current := map[string]any{"entity_id": "switch.garage_opener"}
	former := map[string]any{"entity_id": "switch.gate_opener"}
	for name, tc := range map[string]struct {
		rules       []map[string]any
		want        evaluator.Decision
		notEnforced bool
		confirm     bool
		former      string
	}{
		"ask on the former ID wins over a deny that is not enforced": {[]map[string]any{rule("r-deny", current, "deny"), rule("r-ask", former, "ask")},
			evaluator.Ask, false, false, "switch.gate_opener"},
		"a deny that requires a confirmation wins over a plain one": {[]map[string]any{rule("r-deny", current, "deny"), rule("r-ask", former, "ask"), rule("r-no", former, "deny")},
			evaluator.Deny, true, true, "switch.gate_opener"},
		"a deny that requires a confirmation wins over an ask": {[]map[string]any{rule("r-ask", current, "ask"), rule("r-ask-2", former, "ask"), rule("r-no", former, "deny")},
			evaluator.Deny, true, true, "switch.gate_opener"},
		"a plain deny does not win over an ask": {[]map[string]any{rule("r-ask", current, "ask"), rule("r-no", former, "deny")},
			evaluator.Ask, false, false, ""},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, clientID := voice(t)
			var doc map[string]any
			_ = json.Unmarshal(voiceWithRules(tc.rules...), &doc)
			doc["enforce"] = false
			d, _ := json.Marshal(doc)
			c := stored(d, mandate.Info{ID: "m-voice-assistant"})
			c.Entities = mandate.NamedEntities(d)
			cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{c}}
			cfg.Catalog = fakeCatalog{"switch.garage_opener": {EntityID: "switch.garage_opener", Category: "switch", Formers: []string{"switch.gate_opener"}}}
			got, err := New(cfg).Decide(context.Background(), clientID, "switch.garage_opener", "turn_on", nil)
			if err != nil || got.Result.Decision != tc.want || got.Result.NotEnforced != tc.notEnforced || got.Result.Confirm != tc.confirm || got.Former != tc.former {
				t.Errorf("Decide = %+v, %v; want %s (not enforced %t, confirm %t) by former %q", got, err, tc.want, tc.notEnforced, tc.confirm, tc.former)
			}
		})
	}
}

// While the gateway is not ready (no household time zone yet, directory being refreshed),
// the endpoint gives no decision: 503, which an AuthZEN client takes as no permission.
func TestNoDecisionWhileNotReady(t *testing.T) {
	cfg, clientID := voice(t)
	ready := false
	cfg.Ready = func() bool { return ready }
	h := New(cfg).Handler()
	body := `{"subject":{"type":"agent","id":"` + clientID + `","properties":{"principal":"` + cfg.Principal +
		`"}},"action":{"name":"turn_on"},"resource":{"type":"light","id":"light.kitchen"}}`
	post := func() *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, evaluationPath, strings.NewReader(body)))
		return rec
	}
	if rec := post(); rec.Code != http.StatusServiceUnavailable || strings.Contains(rec.Body.String(), "decision") {
		t.Errorf("not ready: %d %s", rec.Code, rec.Body)
	}
	ready = true
	if rec := post(); rec.Code != http.StatusOK || !strings.Contains(rec.Body.String(), `"decision"`) {
		t.Errorf("ready: %d %s", rec.Code, rec.Body)
	}
}

// Limits names what the allow rules of the selected mandate let through for an action,
// whatever the values; it decides nothing.
func TestSnapshotLimits(t *testing.T) {
	cfg, clientID := voice(t)
	s, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil {
		t.Fatal(err)
	}
	if got := s.Limits("light.kitchen", "set"); len(got) != 1 || len(got[0]) != 0 {
		t.Errorf("lights, allowed without limits: %v", got)
	}
	if got := s.Limits("lock.front", "unlock"); got != nil {
		t.Errorf("an ask rule sets no limits: %v", got)
	}
	if got := s.Limits("light.nowhere", "set"); got != nil {
		t.Errorf("unknown device: %v", got)
	}
}

// A renamed entity whose former ID a mandate still names has no limits: the rules on the
// former ID can be stricter. Resolved, the limits of the current ID count.
func TestSnapshotLimitsOfARenamedEntity(t *testing.T) {
	limited := map[string]any{"id": "r-heat", "resource": map[string]any{"category": "climate"}, "actions": []any{"set_temperature"},
		"decision": "allow", "constraints": map[string]any{"temperature": map[string]any{"max": 2300}}}
	former := map[string]any{"id": "r-old", "resource": map[string]any{"entity_id": "climate.old"}, "actions": []any{"set_temperature"}, "decision": "deny"}
	for name, tc := range map[string]struct {
		formers []string
		want    int
	}{
		"former ID still named": {[]string{"climate.old"}, 0},
		"resolved":              {nil, 1},
	} {
		t.Run(name, func(t *testing.T) {
			cfg, clientID := voice(t)
			d := voiceWithRules(limited, former)
			c := stored(d, mandate.Info{ID: "m-voice-assistant"})
			c.Entities = mandate.NamedEntities(d)
			cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{c}}
			cfg.Catalog = fakeCatalog{"climate.office": {EntityID: "climate.office", Category: "climate", Formers: tc.formers}}
			s, err := New(cfg).Snapshot(context.Background(), clientID)
			if err != nil {
				t.Fatal(err)
			}
			if got := s.Limits("climate.office", "set_temperature"); len(got) != tc.want {
				t.Errorf("Limits = %v, want %d", got, tc.want)
			}
		})
	}
}

// voiceWithRules is the voice assistant example with rules in place of its own.
func voiceWithRules(rules ...map[string]any) []byte {
	data, _ := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	var d map[string]any
	_ = json.Unmarshal(data, &d)
	list := make([]any, len(rules))
	for i, r := range rules {
		list[i] = r
	}
	d["rules"] = list
	out, _ := json.Marshal(d)
	return out
}

// shiftingCatalog answers each Lookup with the next of its states (the last one again
// when they run out) and counts the lookups: a device that changes while it is decided on.
type shiftingCatalog struct {
	mu      sync.Mutex
	states  []catalog.Device
	lookups int
}

func (s *shiftingCatalog) Lookup(id string) (catalog.Device, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	d := s.states[min(s.lookups, len(s.states)-1)]
	s.lookups++
	return d, d.EntityID == id
}

// A device that changes between lookups is decided on one of its states, never on a mix
// of two (B3): Decide looks it up once, DecideDevice not at all.
func TestADeviceChangingWhileDecidedIsDecidedOnOneState(t *testing.T) {
	rules := []map[string]any{
		{"id": "r-switches", "resource": map[string]any{"category": "switch"}, "actions": []any{"turn_on"}, "decision": "allow"},
		{"id": "r-gate", "resource": map[string]any{"entity_id": "switch.gate_opener"}, "actions": []any{"turn_on"}, "decision": "deny"},
	}
	plain := catalog.Device{EntityID: "switch.garage_opener", Category: "switch"}
	renamed := catalog.Device{EntityID: "switch.garage_opener", Category: "light", Formers: []string{"switch.gate_opener"}}
	cfg, clientID := voice(t)
	d := voiceWithRules(rules...)
	c := stored(d, mandate.Info{ID: "m-voice-assistant"})
	c.Entities = mandate.NamedEntities(d)
	cfg.Mandates = fakeMandates{candidates: []mandate.Candidate{c}}
	shifting := &shiftingCatalog{states: []catalog.Device{plain, renamed}}
	cfg.Catalog = shifting
	snap, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil {
		t.Fatal(err)
	}

	got := snap.Decide("switch.garage_opener", "turn_on", nil)
	if shifting.lookups != 1 {
		t.Errorf("Decide looked the device up %d times, want 1", shifting.lookups)
	}
	if got.Resource.Category != "switch" || got.Result.Decision != evaluator.Allow || got.Former != "" {
		t.Errorf("Decide = %s on %q by former %q, want allow on the first state alone", got.Result.Decision, got.Resource.Category, got.Former)
	}

	for _, dev := range []catalog.Device{plain, renamed} {
		before := shifting.lookups
		got := snap.DecideDevice("switch.garage_opener", dev, true, "turn_on", nil)
		if shifting.lookups != before {
			t.Errorf("DecideDevice looked the device up")
		}
		want := New(Config{Principal: cfg.Principal, Mandates: cfg.Mandates, TimeZone: cfg.TimeZone, Now: cfg.Now,
			Catalog: fakeCatalog{dev.EntityID: dev}})
		wantSnap, _ := want.Snapshot(context.Background(), clientID)
		if w := wantSnap.Decide("switch.garage_opener", "turn_on", nil); !reflect.DeepEqual(got, w) {
			t.Errorf("DecideDevice on %+v = %+v, want %+v", dev, got, w)
		}
	}
}

// DecideDevice decides an entity the catalog does not know as Decide does, and never takes
// a device for another entity than the one asked about.
func TestDecideDeviceOfAnUnknownEntity(t *testing.T) {
	cfg, clientID := voice(t)
	cfg.Catalog = fakeCatalog{}
	snap, err := New(cfg).Snapshot(context.Background(), clientID)
	if err != nil {
		t.Fatal(err)
	}
	want := snap.Decide("light.kitchen", "turn_on", nil)
	if want.Known || want.Result.Reason != evaluator.ReasonUnknownResource {
		t.Fatalf("Decide = %+v", want)
	}
	for name, tc := range map[string]struct {
		dev   catalog.Device
		known bool
	}{
		"not known":            {catalog.Device{}, false},
		"not known, but given": {catalog.Device{EntityID: "light.kitchen", Category: "light"}, false},
		"another entity":       {catalog.Device{EntityID: "light.hallway", Category: "light"}, true},
	} {
		if got := snap.DecideDevice("light.kitchen", tc.dev, tc.known, "turn_on", nil); !reflect.DeepEqual(got, want) {
			t.Errorf("%s: DecideDevice = %+v, want %+v", name, got, want)
		}
	}
}
