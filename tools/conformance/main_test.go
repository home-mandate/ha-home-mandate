// SPDX-License-Identifier: AGPL-3.0-or-later

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io/fs"
	"net/http"
	"net/http/httptest"
	"os/exec"
	"strings"
	"testing"

	"github.com/home-mandate/spec"
)

func example(t *testing.T) string {
	t.Helper()
	data, err := fs.ReadFile(spec.FS(), "examples/voice-assistant.json")
	if err != nil {
		t.Fatal(err)
	}
	return string(data)
}

// exchange sends requests over the process binding and returns the responses.
func exchange(t *testing.T, requests ...any) []map[string]any {
	t.Helper()
	var in bytes.Buffer
	for _, r := range requests {
		if s, ok := r.(string); ok {
			in.WriteString(s + "\n")
			continue
		}
		line, _ := json.Marshal(r)
		in.Write(append(line, '\n'))
	}
	var out bytes.Buffer
	if code := run(context.Background(), nil, &in, &out, &bytes.Buffer{}, func(string) string { return "" }); code != exitOK {
		t.Fatalf("exit %d", code)
	}
	var responses []map[string]any
	for _, line := range strings.Split(strings.TrimSpace(out.String()), "\n") {
		var r map[string]any
		if err := json.Unmarshal([]byte(line), &r); err != nil {
			t.Fatalf("%q: %v", line, err)
		}
		responses = append(responses, r)
	}
	return responses
}

func TestProcessBindingAnswersEveryOperation(t *testing.T) {
	m := example(t)
	keys, err := fs.ReadFile(spec.FS(), "conformance/keys/test-keys.json")
	if err != nil {
		t.Fatal(err)
	}
	req := map[string]any{"resource": map[string]any{"entity_id": "lock.front", "category": "lock", "area": "hallway"},
		"action": "unlock", "time": "2026-10-06T12:00:00Z", "timezone": "Europe/Berlin"}
	revoked := map[string]any{"resource": req["resource"], "action": "unlock", "time": "2026-10-06T12:00:00Z", "revoked": true}
	badTime := map[string]any{"resource": req["resource"], "action": "unlock", "time": "yesterday"}
	// An action with a parameter: a request carries only what its action declares.
	light := map[string]any{"entity_id": "light.kitchen", "category": "light"}
	got := exchange(t,
		map[string]any{"op": "capabilities"},
		map[string]any{"op": "validate", "mandate": m},
		map[string]any{"op": "validate", "mandate": "{}"},
		map[string]any{"op": "evaluate", "mandate": m, "request": req},
		map[string]any{"op": "evaluate", "mandate": m, "request": revoked},
		map[string]any{"op": "evaluate", "mandate": m, "request": badTime},
		map[string]any{"op": "evaluate", "mandate": "{}", "request": badTime},
		map[string]any{"op": "select", "mandates": []any{map[string]any{"mandate": m}},
			"subject": map[string]any{"client_id": "hm-client:voice-7c21e9a4", "principal": "household:hm-7f3a"}, "request": req},
		map[string]any{"op": "select", "mandates": []any{map[string]any{"mandate": m, "revoked": true}},
			"subject": map[string]any{"client_id": "hm-client:voice-7c21e9a4", "principal": "household:hm-7f3a"}, "request": req},
		map[string]any{"op": "succession", "stored": m, "offered": m},
		map[string]any{"op": "verify_audit", "entries": []string{}},
		map[string]any{"op": "entry_digest", "entry": "{}"},
		map[string]any{"op": "verify_signed", "jws": "x"},
		"not json",
		map[string]any{"op": "evaluate"},
		map[string]any{"op": "select"},
		map[string]any{"op": "validate"},
		map[string]any{"op": "succession", "stored": "{}", "offered": m},
		map[string]any{"op": "succession"},
		map[string]any{"op": "entry_digest"},
		map[string]any{"op": "verify_audit", "jsonl": ""},
		map[string]any{"op": "verify_audit", "jsonl": "", "keys": string(keys)},
		map[string]any{"op": "verify_audit", "entries": []string{}, "keys": string(keys)},
		map[string]any{"op": "verify_audit", "keys": "nonsense"},
		map[string]any{"op": "verify_audit", "entries": []string{"{}"}},
		map[string]any{"op": "select", "mandates": []any{}, "subject": map[string]any{"client_id": "a:b", "principal": "household:x"}, "request": badTime},
		map[string]any{"op": "evaluate", "mandate": m, "request": map[string]any{"resource": light, "action": "set",
			"time": "2026-10-06T12:00:00Z", "revoked": true, "parameters": map[string]any{"brightness": 1.5}}},
		map[string]any{"op": "evaluate", "mandate": m, "request": map[string]any{"resource": light, "action": "set",
			"time": "2026-10-06T12:00:00Z", "revoked": true, "parameters": map[string]any{"brightness": 2.0}}},
		map[string]any{"op": "validate", "mandate_base64": []byte(m)},
		map[string]any{"op": "validate", "mandate": m, "mandate_base64": []byte(m)},
		map[string]any{"op": "evaluate", "mandate_base64": []byte(m), "request": req},
		map[string]any{"op": "select", "mandates": []any{map[string]any{"mandate": m}},
			"subject": map[string]any{"client_id": "hm-client:voice-7c21e9a4", "principal": "household:hm-7f3a"}, "request": badTime},
		map[string]any{"op": "verify_audit", "entries": []string{}, "last_seen": map[string]any{"seq": 1, "digest": "sha256:x"}},
		map[string]any{"op": "verify_audit", "jsonl": "", "entries": []string{}},
		map[string]any{"op": "verify_audit", "jsonl_base64": []byte{}},
		map[string]any{"op": "entry_digest", "entry": "["},
	)
	checks := []struct {
		name string
		want map[string]any
	}{
		{"capabilities", map[string]any{"name": "Home-Mandate", "version": "dev"}},
		{"valid mandate", map[string]any{"valid": true}},
		{"invalid mandate", map[string]any{"valid": false}},
		{"evaluate through the PDP", map[string]any{"decision": "ask", "reason": "rule", "rule_id": "r-locks"}},
		{"revoked mandate", map[string]any{"decision": "deny", "reason": "revoked"}},
		{"time that is no RFC 3339", map[string]any{"decision": "deny", "reason": "invalid_request"}},
		{"invalid mandate first", map[string]any{"decision": "deny", "reason": "invalid_mandate"}},
		{"select", map[string]any{"decision": "ask", "selected": "m-voice-assistant"}},
		{"only a revoked mandate", map[string]any{"decision": "deny", "reason": "revoked", "selected": "m-voice-assistant"}},
		{"same version is no successor of a mandate with version", map[string]any{"accept": true}},
		{"empty log", map[string]any{"valid": true}},
		{"entry digest, nothing else", map[string]any{"valid": nil, "error": nil}},
		{"signatures are not offered", map[string]any{"error": "unsupported"}},
		{"malformed line", map[string]any{"error": "malformed request"}},
		{"missing members", map[string]any{"error": "missing mandate"}},
		{"select without subject", map[string]any{"error": "missing subject and request"}},
		{"validate without mandate", map[string]any{"error": "missing mandate"}},
		{"succession on an invalid stored mandate", map[string]any{"error": "stored mandate is invalid"}},
		{"succession without mandates", map[string]any{"error": "missing stored and offered"}},
		{"entry digest without entry", map[string]any{"error": "missing entry"}},
		{"empty export", map[string]any{"valid": true}},
		{"empty anchored export", map[string]any{"valid": true}},
		{"empty anchored entries", map[string]any{"valid": true}},
		{"keys that are no JWK Set", map[string]any{}},
		{"broken log", map[string]any{"valid": false}},
		{"select without a mandate at a time that is no RFC 3339: the selection comes first", map[string]any{"reason": "no_mandate"}},
		{"revoked mandate with a fraction", map[string]any{"reason": "invalid_request"}},
		{"revoked mandate with integer parameters", map[string]any{"reason": "revoked"}},
		{"mandate as bytes", map[string]any{"valid": true}},
		{"mandate twice", map[string]any{"error": "both mandate and mandate_base64"}},
		{"evaluate a mandate as bytes", map[string]any{"decision": "ask", "rule_id": "r-locks"}},
		{"sole candidate at a time that is no RFC 3339", map[string]any{"reason": "invalid_request", "selected": "m-voice-assistant"}},
		{"last_seen without keys", map[string]any{"error": "last_seen without keys"}},
		{"two forms of the log", map[string]any{"error": "more than one of jsonl, entries, jsonl_base64 and entries_base64"}},
		{"empty log as bytes", map[string]any{"valid": true}},
		{"entry digest of no entry", map[string]any{"digest": nil}},
	}
	if len(got) != len(checks) {
		t.Fatalf("%d responses for %d requests", len(got), len(checks))
	}
	for i, c := range checks {
		for key, want := range c.want {
			if got[i][key] != want {
				t.Errorf("%s: %s = %v, want %v (%v)", c.name, key, got[i][key], want, got[i])
			}
		}
	}
}

func TestHTTPBindingNeedsTheToken(t *testing.T) {
	token := strings.Repeat("t", minTokenLength)
	srv := httptest.NewServer(&binding{token: token})
	defer srv.Close()
	state := `{"mandates":[{"mandate":` + mustJSON(example(t)) + `}],"directory":[{"entity_id":"lock.front","category":"lock"}],"time":"2026-10-06T12:00:00Z"}`
	evaluation := `{"subject":{"type":"agent","id":"hm-client:voice-7c21e9a4","properties":{"principal":"household:hm-7f3a"}},"action":{"name":"unlock"},"resource":{"id":"lock.front"}}`
	for _, tc := range []struct {
		name, method, path, auth, body string
		want                           int
	}{
		{"no token", http.MethodPut, controlPath, "", state, http.StatusUnauthorized},
		{"wrong token", http.MethodPut, controlPath, "Bearer " + strings.Repeat("x", minTokenLength), state, http.StatusUnauthorized},
		{"invalid state", http.MethodPut, controlPath, "Bearer " + token, "[]", http.StatusBadRequest},
		{"state", http.MethodPut, controlPath, "Bearer " + token, state, http.StatusNoContent},
		{"evaluation without token", http.MethodPost, "/access/v1/evaluation", "", evaluation, http.StatusUnauthorized},
		{"evaluation", http.MethodPost, "/access/v1/evaluation", "Bearer " + token, evaluation, http.StatusOK},
		{"other path", http.MethodGet, "/", "Bearer " + token, "", http.StatusNotFound},
		{"too large", http.MethodPut, controlPath, "Bearer " + token, strings.Repeat(" ", maxBodyBytes+1), http.StatusRequestEntityTooLarge},
	} {
		req, _ := http.NewRequest(tc.method, srv.URL+tc.path, strings.NewReader(tc.body))
		if tc.auth != "" {
			req.Header.Set("Authorization", tc.auth)
		}
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		var out struct {
			Context struct {
				Outcome string `json:"outcome"`
			} `json:"context"`
		}
		_ = json.NewDecoder(resp.Body).Decode(&out)
		resp.Body.Close()
		if resp.StatusCode != tc.want {
			t.Errorf("%s: status %d, want %d", tc.name, resp.StatusCode, tc.want)
		}
		if tc.name == "evaluation" && out.Context.Outcome != "ask" {
			t.Errorf("evaluation: outcome %q, want ask", out.Context.Outcome)
		}
	}
}

// A state whose time is no point in time stands for a request the PEP could not express: the
// mandate is still selected, and the answer is invalid_request (SPEC-v0 sections 4.1, 10.2).
func TestHTTPBindingAnswersInvalidRequestWithoutAClock(t *testing.T) {
	const token = "0123456789abcdef0123456789abcdef"
	srv := httptest.NewServer(&binding{token: token})
	defer srv.Close()
	doc := example(t)
	var meta struct {
		ID        string `json:"id"`
		Principal string `json:"principal"`
		Agent     struct {
			ClientID string `json:"client_id"`
		} `json:"agent"`
	}
	if err := json.Unmarshal([]byte(doc), &meta); err != nil {
		t.Fatal(err)
	}
	do := func(method, path, body string) *http.Response {
		req, _ := http.NewRequest(method, srv.URL+path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { resp.Body.Close() })
		return resp
	}
	for _, at := range []string{"not-a-time", "2026-10-12T04:30:00+24:00", "2026-10-12T04:30:00,5Z"} {
		state := `{"mandates":[{"mandate":` + mustJSON(doc) + `}],"directory":[],"time":"` + at + `"}`
		if resp := do(http.MethodPut, controlPath, state); resp.StatusCode != http.StatusNoContent {
			t.Fatalf("%s: state: status %d", at, resp.StatusCode)
		}
		evaluation := `{"subject":{"type":"agent","id":"` + meta.Agent.ClientID + `","properties":{"principal":"` + meta.Principal + `"}},"action":{"name":"turn_on"},"resource":{"id":"light.living_room_ceiling"}}`
		var out struct {
			Decision bool `json:"decision"`
			Context  struct {
				Outcome   string `json:"outcome"`
				Reason    string `json:"reason"`
				MandateID string `json:"mandate_id"`
			} `json:"context"`
		}
		resp := do(http.MethodPost, "/access/v1/evaluation", evaluation)
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		if out.Decision || out.Context.Outcome != "deny" || out.Context.Reason != "invalid_request" || out.Context.MandateID != meta.ID {
			t.Errorf("%s: got %+v", at, out)
		}
	}
	// An unknown agent stays no_mandate: nothing is selected, so the time plays no part.
	bad := `{"subject":{"type":"agent","id":"urn:example:agent:other","properties":{"principal":"` + meta.Principal + `"}},"action":{"name":"turn_on"},"resource":{"id":"light.living_room_ceiling"}}`
	var out struct {
		Context struct {
			Reason string `json:"reason"`
		} `json:"context"`
	}
	if err := json.NewDecoder(do(http.MethodPost, "/access/v1/evaluation", bad).Body).Decode(&out); err != nil {
		t.Fatal(err)
	}
	if out.Context.Reason != "no_mandate" {
		t.Errorf("unknown agent: reason %q", out.Context.Reason)
	}
}

func mustJSON(s string) string {
	data, _ := json.Marshal(s)
	return string(data)
}

func TestHTTPBindingRefusesWeakTokensAndOtherAddresses(t *testing.T) {
	var stderr bytes.Buffer
	weak := func(string) string { return "short" }
	if code := run(context.Background(), []string{"-http", "127.0.0.1:0"}, nil, &bytes.Buffer{}, &stderr, weak); code != exitUsage {
		t.Errorf("weak token: exit %d", code)
	}
	strong := func(string) string { return strings.Repeat("t", minTokenLength) }
	if code := run(context.Background(), []string{"-http", "0.0.0.0:0"}, nil, &bytes.Buffer{}, &stderr, strong); code != exitFailure {
		t.Errorf("all interfaces: exit %d", code)
	}
	if code := run(context.Background(), []string{"extra"}, nil, &bytes.Buffer{}, &stderr, strong); code != exitUsage {
		t.Errorf("argument: exit %d", code)
	}
	// Serves until the context ends.
	ctx, cancel := context.WithCancel(context.Background())
	var stdout bytes.Buffer
	done := make(chan int)
	go func() { done <- run(ctx, []string{"-http", "127.0.0.1:0"}, nil, &stdout, &stderr, strong) }()
	cancel()
	if code := <-done; code != exitOK {
		t.Errorf("serve: exit %d, %s", code, stderr.String())
	}
}

// SPEC-v0 section 10.1: the test interface is never part of the release. The binary and
// the image are built from cmd/home-mandate, which must not depend on this tool or on
// the test harness of the specification.
func TestTheReleaseBinaryHasNoTestInterface(t *testing.T) {
	out, err := exec.Command("go", "list", "-deps", "github.com/home-mandate/ha-home-mandate/cmd/home-mandate").Output()
	if err != nil {
		t.Fatal(err)
	}
	for _, pkg := range strings.Fields(string(out)) {
		if strings.HasSuffix(pkg, "/tools/conformance") || strings.Contains(pkg, "github.com/home-mandate/spec/internal/harness") {
			t.Errorf("the release binary depends on %s", pkg)
		}
	}
	for _, want := range []string{"server", "internal/pdp"} {
		if !strings.Contains(string(out), "github.com/home-mandate/ha-home-mandate/"+want+"\n") {
			t.Errorf("go list did not list the binary's package %s", want)
		}
	}
}
