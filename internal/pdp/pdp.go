// SPDX-License-Identifier: AGPL-3.0-or-later

// Package pdp is the Policy Decision Point: the AuthZEN evaluation endpoint of SPEC-v0
// section 6 on top of the reference evaluator. It takes category, areas, time, time zone
// and mandate status from the catalog, its clock, the household configuration and the
// mandate store, never from the request (SPEC-v0 section 4, origin of inputs). The HTTP
// endpoint listens on loopback only; the PEP calls Decide in-process.
package pdp

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net"
	"net/http"
	"time"

	"github.com/home-mandate/spec/evaluator"

	"github.com/home-mandate/ha-home-mandate/internal/catalog"
	"github.com/home-mandate/ha-home-mandate/internal/mandate"
)

const (
	evaluationPath  = "/access/v1/evaluation"
	maxRequestBytes = 64 << 10
)

// Mandates provides the stored mandates of an agent that the selection considers.
type Mandates interface {
	Candidates(ctx context.Context, clientID string) ([]mandate.Candidate, error)
}

// Catalog resolves entities to category and areas.
type Catalog interface {
	Lookup(entityID string) (catalog.Device, bool)
}

// Config wires the PDP to its sources.
type Config struct {
	Principal string
	Mandates  Mandates
	Catalog   Catalog
	// TimeZone returns the household's IANA time zone from Home Assistant.
	TimeZone func() string
	// Ready tells whether decisions are possible now (household time zone known, device
	// directory current), as for the MCP endpoint; nil means always.
	Ready func() bool
	Now   func() time.Time
}

// PDP evaluates requests.
type PDP struct {
	cfg Config
}

// New returns a PDP; Now defaults to time.Now.
func New(cfg Config) *PDP {
	if cfg.Now == nil {
		cfg.Now = time.Now
	}
	return &PDP{cfg: cfg}
}

// Decision is the result of an evaluation together with the inputs it was based on, for
// the PEP and the audit log.
type Decision struct {
	Result     evaluator.Result
	Resource   evaluator.Resource
	Action     string
	Parameters map[string]evaluator.Value
	Known      bool // the entity is in the catalog
	Time       time.Time
	TimeZone   string
	Status     evaluator.MandateStatus
	MandateID  string
	// Former is the former ID of a renamed entity whose rules decided, because they were
	// stricter; empty otherwise.
	Former string
	// StoredDigest is the digest the store recorded for a mandate that the evaluation found
	// invalid (it then has none of its own); empty otherwise.
	StoredDigest      string
	MaxActionsPerHour int
}

// Snapshot holds an agent's candidate mandates, the time and the household time zone for
// a series of decisions, so that one request (e.g. a list) is decided on the same
// mandates with one store query.
type Snapshot struct {
	p          *PDP
	clientID   string
	candidates []mandate.Candidate
	stored     []evaluator.Stored
	now        time.Time
	timeZone   string
}

// Snapshot loads the candidate mandates of clientID. A store error is returned together
// with a snapshot that has none and so denies everything with no_mandate.
func (p *PDP) Snapshot(ctx context.Context, clientID string) (*Snapshot, error) {
	s := &Snapshot{p: p, clientID: clientID, now: p.cfg.Now(), timeZone: p.cfg.TimeZone()}
	candidates, err := p.cfg.Mandates.Candidates(ctx, clientID)
	if err != nil {
		return s, fmt.Errorf("pdp: load mandate: %w", err)
	}
	s.candidates = candidates
	for _, c := range candidates {
		s.stored = append(s.stored, c.Stored)
	}
	return s, nil
}

// Decide evaluates action on entityID. parameters are the parameters of the action in
// the types and units of the vocabulary (SPEC-v0 section 4.5); nil if the action has none.
// Category, areas and the critical marking come from the catalog; an entity the catalog
// does not know has no category and is denied with unknown_resource. The mandate is
// selected per SPEC-v0 section 4.3 among the agent's candidates for this household. The
// entity is looked up once (DecideDevice).
func (s *Snapshot) Decide(entityID, action string, parameters map[string]evaluator.Value) Decision {
	dev, known := s.p.cfg.Catalog.Lookup(entityID)
	return s.DecideDevice(entityID, dev, known, action, parameters)
}

// DecideDevice is Decide on dev, the device the caller looked up for entityID (known: the
// catalog has it), so that one request is decided, checked and executed on one state of
// the directory: category, areas, critical marking and former IDs all come from dev. A
// dev of another entity counts as unknown.
func (s *Snapshot) DecideDevice(entityID string, dev catalog.Device, known bool, action string, parameters map[string]evaluator.Value) Decision {
	d := Decision{Time: s.now, TimeZone: s.timeZone, Resource: evaluator.Resource{EntityID: entityID}, Action: action, Parameters: parameters}
	known = known && dev.EntityID == entityID
	if known {
		d.Known, d.Resource.Category, d.Resource.Areas, d.Resource.Critical = true, dev.Category, dev.Areas, dev.Critical
	}
	_, d.Result = evaluator.SelectAndEvaluate(s.stored, s.clientID, s.p.cfg.Principal, evaluator.Request{
		Resource: d.Resource, Action: action, Parameters: parameters, Time: d.Time, TimeZone: d.TimeZone,
	})
	// A renamed entity whose rename a human has not resolved: rules on its former IDs keep
	// applying, and the stricter evaluation wins (fail closed).
	if known {
		for _, former := range dev.Formers {
			if !s.names(former) {
				continue
			}
			formerResource := d.Resource
			formerResource.EntityID = former
			_, r := evaluator.SelectAndEvaluate(s.stored, s.clientID, s.p.cfg.Principal, evaluator.Request{
				Resource: formerResource, Action: action, Parameters: parameters, Time: d.Time, TimeZone: d.TimeZone,
			})
			if strictness(r) > strictness(d.Result) {
				d.Result, d.Former = r, former
			}
		}
	}
	// A selected mandate is never revoked; a revoked result comes from the selection
	// without an evaluation and names the revoked mandate (SPEC-v0 section 4.3 step 2).
	d.Status = evaluator.StatusActive
	if d.Result.Reason == evaluator.ReasonRevoked {
		d.Status = evaluator.StatusRevoked
	}
	for _, c := range s.candidates {
		if d.Result.MandateDigest != "" && c.Info.Digest == d.Result.MandateDigest {
			d.MandateID, d.MaxActionsPerHour = c.Info.ID, c.Info.MaxActionsPerHour
		}
	}
	// An invalid mandate has no digest from the evaluation; with a single active candidate
	// the audit entry still names which mandate denied.
	if active := s.active(); d.MandateID == "" && len(active) == 1 && d.Result.Reason == evaluator.ReasonInvalidMandate {
		c := active[0]
		d.MandateID, d.StoredDigest, d.MaxActionsPerHour = c.Info.ID, c.Info.Digest, c.Info.MaxActionsPerHour
	}
	return d
}

// active are the candidates that are not revoked: the mandates the agent can act under.
func (s *Snapshot) active() []mandate.Candidate {
	var out []mandate.Candidate
	for _, c := range s.candidates {
		if c.Info.Status != mandate.StatusRevoked {
			out = append(out, c)
		}
	}
	return out
}

// Limits tells what values the action on the entity could be allowed with now: the
// constraints of the allow rules of the selected mandate that match apart from them
// (evaluator.Mandate.Limits). It decides nothing; Decide does. A renamed entity whose
// former IDs are still named has none: rules on them can be stricter, and the limits of
// the current ID would promise more than Decide allows.
func (s *Snapshot) Limits(entityID, action string) []map[string]evaluator.Limit {
	req := evaluator.Request{Resource: evaluator.Resource{EntityID: entityID}, Action: action, Time: s.now, TimeZone: s.timeZone}
	dev, ok := s.p.cfg.Catalog.Lookup(entityID)
	if !ok {
		return nil
	}
	for _, former := range dev.Formers {
		if s.names(former) {
			return nil
		}
	}
	req.Resource.Category, req.Resource.Areas, req.Resource.Critical = dev.Category, dev.Areas, dev.Critical
	m, _ := evaluator.SelectAndEvaluate(s.stored, s.clientID, s.p.cfg.Principal, req)
	// A mandate in audit mode names no limits (SPEC-v0 section 11.5): an agent that succeeds
	// outside the limits it was told would learn that its mandate does not enforce.
	if m == nil || !m.Enforce() {
		return nil
	}
	req.Status = evaluator.StatusActive // a selected mandate is never revoked
	return m.Limits(req)
}

// RateKey is what the rate limit counts for (SPEC-v0 section 11.2): the mandate, so that a
// new version does not reset the count; the agent while it has none.
func RateKey(clientID, mandateID string) string {
	if mandateID != "" {
		return "mandate:" + mandateID
	}
	return "agent:" + clientID
}

// RateKey is the key of the rate limit for this request: the mandate if the agent has
// exactly one candidate that is not revoked (at most one is active), otherwise the agent.
func (s *Snapshot) RateKey() string {
	if active := s.active(); len(active) == 1 {
		return RateKey(s.clientID, active[0].Info.ID)
	}
	return RateKey(s.clientID, "")
}

// strictness orders results by what the PEP does with them: the higher wins between two
// evaluations of one request. A deny that a mandate in audit mode does not enforce is
// executed without asking anyone (SPEC-v0 section 4.6), so it weighs less than an ask;
// one that requires a confirmation asks a human as well, and is checked more strictly
// after the confirmation (section 11.1 item 6).
func strictness(r evaluator.Result) int {
	switch {
	case r.Decision == evaluator.Allow:
		return 0
	case r.Decision == evaluator.Deny && r.NotEnforced && !r.Confirm:
		return 1
	case r.Decision == evaluator.Ask:
		return 2
	case r.Decision == evaluator.Deny && r.Confirm:
		return 3
	default:
		return 4
	}
}

// names tells whether the rules of a candidate that is not revoked name entityID.
func (s *Snapshot) names(entityID string) bool {
	for _, c := range s.active() {
		if c.Entities[entityID] {
			return true
		}
	}
	return false
}

// MaxActionsPerHour is the agent's rate limit, known before a mandate is selected: the
// strictest limit among its candidates that are not revoked; 0 without one.
func (s *Snapshot) MaxActionsPerHour() int {
	limit := 0
	for _, c := range s.active() {
		if n := c.Info.MaxActionsPerHour; n > 0 && (limit == 0 || n < limit) {
			limit = n
		}
	}
	return limit
}

// Decide evaluates action on entityID for the agent clientID. A store error is returned
// together with a deny decision.
func (p *PDP) Decide(ctx context.Context, clientID, entityID, action string, parameters map[string]evaluator.Value) (Decision, error) {
	s, err := p.Snapshot(ctx, clientID)
	return s.Decide(entityID, action, parameters), err
}

// AuthZEN request and response (SPEC-v0 section 6).
type (
	Request struct {
		Subject  Subject        `json:"subject"`
		Action   Action         `json:"action"`
		Resource Resource       `json:"resource"`
		Context  RequestContext `json:"context"`
	}
	Subject struct {
		Type       string            `json:"type"`
		ID         string            `json:"id"`
		Properties SubjectProperties `json:"properties"`
	}
	SubjectProperties struct {
		Principal string `json:"principal"`
	}
	Action struct {
		Name string `json:"name"`
		// Properties are the parameters of the action (SPEC-v0 section 4.5): JSON numbers
		// or strings, read as they arrived so that a number keeps its exact value.
		Properties map[string]json.RawMessage `json:"properties,omitempty"`
	}
	Resource struct {
		Type       string             `json:"type"`
		ID         string             `json:"id"`
		Properties ResourceProperties `json:"properties"`
	}
	ResourceProperties struct {
		Areas []string `json:"areas,omitempty"`
	}
	RequestContext struct {
		Time string `json:"time,omitempty"`
	}
	Response struct {
		Decision bool            `json:"decision"`
		Context  ResponseContext `json:"context"`
	}
	ResponseContext struct {
		Outcome         string   `json:"outcome"`
		Reason          string   `json:"reason"`
		RuleID          string   `json:"rule_id,omitempty"`
		ApprovalTimeout string   `json:"approval_timeout,omitempty"`
		Approvers       []string `json:"approvers,omitempty"`
		// MandateID names the mandate of mandate_digest (SPEC-v0 section 6): the evaluated
		// one, or the revoked one the selection names.
		MandateID     string `json:"mandate_id,omitempty"`
		MandateDigest string `json:"mandate_digest,omitempty"`
		// Enforced is present, and false, only for a deny the PEP does not enforce
		// (audit mode, SPEC-v0 sections 4.6 and 6).
		Enforced *bool `json:"enforced,omitempty"`
		// Confirm is present, and true, only for such a deny that requires a confirmation:
		// the PEP executes it only after a human confirmed it, as an ask (SPEC-v0 section 6).
		Confirm bool `json:"confirm,omitempty"`
		// LimitedRules are, for an allow, the matching rules with limits of their own, in
		// document order (SPEC-v0 section 4.1); absent if there are none.
		LimitedRules []string `json:"limited_rules,omitempty"`
	}
)

// Evaluate answers an AuthZEN request. resource.type, resource.properties and context
// are not used: this PDP holds the directory, the clock and the household configuration
// itself (SPEC-v0 section 6). A subject that is no agent, names no agent or no principal
// of the form a mandate could name is an invalid request, before any mandate is selected;
// an agent without a mandate for this household is deny with no_mandate.
func (p *PDP) Evaluate(ctx context.Context, req Request) Response {
	if req.Subject.Type != "agent" || !evaluator.ValidSubject(req.Subject.ID, req.Subject.Properties.Principal) {
		return response(evaluator.Result{Decision: evaluator.Deny, Reason: evaluator.ReasonInvalidRequest}, "")
	}
	if req.Subject.Properties.Principal != p.cfg.Principal {
		return response(evaluator.Result{Decision: evaluator.Deny, Reason: evaluator.ReasonNoMandate}, "")
	}
	parameters, ok := values(req.Action.Properties)
	d, _ := p.Decide(ctx, req.Subject.ID, req.Resource.ID, req.Action.Name, parameters) // an error is a deny already
	if !ok && d.Result.MandateDigest != "" {
		// A parameter that is no integer or string cannot be passed to the evaluation. The request is
		// invalid; only a missing, invalid or revoked mandate comes before that (SPEC-v0 section 4.1).
		return response(evaluator.Result{Decision: evaluator.Deny, Reason: evaluator.ReasonInvalidRequest, MandateDigest: d.Result.MandateDigest}, d.MandateID)
	}
	if !ok {
		return response(evaluator.Result{Decision: evaluator.Deny, Reason: d.Result.Reason}, "")
	}
	return response(d.Result, d.MandateID)
}

// values reads the parameters of a request; ok is false if one of them is no integer
// (by its exact value, below 2^53 in magnitude) or string (SPEC-v0 section 4.5).
func values(raw map[string]json.RawMessage) (map[string]evaluator.Value, bool) {
	if len(raw) == 0 {
		return nil, true
	}
	out := make(map[string]evaluator.Value, len(raw))
	for name, data := range raw {
		var v evaluator.Value
		if err := json.Unmarshal(data, &v); err != nil {
			return nil, false
		}
		out[name] = v
	}
	return out, true
}

// response renders a result; mandateID names the mandate of its digest and is left out
// without a digest (SPEC-v0 section 6).
func response(r evaluator.Result, mandateID string) Response {
	out := Response{Decision: r.Decision == evaluator.Allow, Context: ResponseContext{
		Outcome: string(r.Decision), Reason: string(r.Reason), RuleID: r.RuleID, MandateDigest: r.MandateDigest,
		LimitedRules: r.LimitedRules,
	}}
	if r.MandateDigest != "" {
		out.Context.MandateID = mandateID
	}
	if r.NotEnforced {
		enforced := false
		out.Context.Enforced = &enforced
		out.Context.Confirm = r.Confirm
	}
	// The approval settings for an ask and for a deny that requires a confirmation.
	if (r.Decision == evaluator.Ask || out.Context.Confirm) && r.Approval != nil {
		out.Context.ApprovalTimeout, out.Context.Approvers = r.Approval.Timeout, r.Approval.Approvers
	}
	return out
}

// Handler serves POST /access/v1/evaluation.
func (p *PDP) Handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("POST "+evaluationPath, func(w http.ResponseWriter, r *http.Request) {
		var req Request
		// AuthZEN allows additional members; they are ignored.
		dec := json.NewDecoder(http.MaxBytesReader(w, r.Body, maxRequestBytes))
		if err := dec.Decode(&req); err != nil || dec.Decode(&struct{}{}) != io.EOF {
			http.Error(w, "invalid request", http.StatusBadRequest)
			return
		}
		// No decision while the inputs are not known: AuthZEN has no reason for that, and an
		// error is no permission for the caller.
		if p.cfg.Ready != nil && !p.cfg.Ready() {
			http.Error(w, "not ready", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(p.Evaluate(r.Context(), req))
	})
	return mux
}

// Slow clients must not hold the endpoint: a request gets 5 s for its header, 10 s in all,
// and 10 s for the answer.
const (
	readHeaderTimeout = 5 * time.Second
	readTimeout       = 10 * time.Second
	writeTimeout      = 10 * time.Second
)

func server(h http.Handler) *http.Server {
	return &http.Server{Handler: h, ReadHeaderTimeout: readHeaderTimeout, ReadTimeout: readTimeout, WriteTimeout: writeTimeout}
}

// ListenAndServe serves the endpoint on a loopback address until ctx ends and returns
// the address it listens on.
func (p *PDP) ListenAndServe(ctx context.Context, addr string) (string, error) {
	host, _, err := net.SplitHostPort(addr)
	if err != nil {
		return "", fmt.Errorf("pdp: %w", err)
	}
	if ip := net.ParseIP(host); ip == nil || !ip.IsLoopback() {
		return "", fmt.Errorf("pdp: %s is not a loopback address", host)
	}
	ln, err := net.Listen("tcp", addr)
	if err != nil {
		return "", fmt.Errorf("pdp: %w", err)
	}
	srv := server(p.Handler())
	go func() { _ = srv.Serve(ln) }()
	go func() {
		<-ctx.Done()
		_ = srv.Close()
	}()
	return ln.Addr().String(), nil
}
