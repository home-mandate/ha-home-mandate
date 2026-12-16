// SPDX-License-Identifier: AGPL-3.0-or-later

package mcp

import (
	"bytes"
	"encoding/json"
	"flag"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strings"
	"testing"
)

// Golden files: what the gateway writes to the audit log and answers to agents, stored in
// testdata/golden. `go test ./internal/mcp -run Golden -update` rewrites them; without
// the flag the tests compare and print a line diff per case. They make any change of
// these outputs visible, e.g. while the gateway core moves into a repository of its own.
var update = flag.Bool("update", false, "rewrite the golden files in testdata/golden")

var (
	// goldenTime is an RFC 3339 timestamp, with or without fraction, in UTC or with an offset.
	goldenTime  = regexp.MustCompile(`\d{4}-\d{2}-\d{2}T\d{2}:\d{2}:\d{2}(\.\d+)?(Z|[+-]\d{2}:\d{2})`)
	goldenDigit = regexp.MustCompile(`\d`)
	// goldenApprovalRef is the approval_id an agent gets (newAgentRef).
	goldenApprovalRef = regexp.MustCompile(`apr_[0-9a-f]{32}`)
	// goldenLeft is the time left of a pending request in its text, counted from the
	// gateway's clock to an expiry the fake approver takes from the real one.
	goldenLeft = regexp.MustCompile(`\([0-9hms.]+ from now\)`)
)

// goldenChainKeys are members whose values depend on the chain or on random IDs (the
// mandate's digest covers the agent's client ID).
var goldenChainKeys = map[string]string{"prev": "<digest>", "digest": "<digest>", "previous_digest": "<digest>"}

// normaliseGolden replaces every value that differs from run to run, so that a golden
// file only changes when the behaviour does. It is the one place of these rules:
//
//   - known: exact values the harness made at random (client IDs of agents) => their
//     placeholder, wherever they occur in a string;
//   - members prev, digest and previous_digest => "<digest>";
//   - an audit entry's id => "<id>" and seq => "<seq>" (normaliseEntry);
//   - RFC 3339 timestamps anywhere in a string (request.time, approval.at, recorded_at,
//     open_until, retry_at, also inside texts) => the same shape with every digit 0,
//     so that a change of the format (milliseconds, offset) still shows;
//   - approval IDs apr_<32 hex digits> => "apr_<ref>";
//   - the time left in a pending text "(1m0s from now)" => "(<left> from now)".
//
// Durations of service calls (duration_ms) need no rule: the gateway's clock (fakeNow)
// does not move during a call, so they are absent.
func normaliseGolden(v any, known map[string]string) any {
	switch x := v.(type) {
	case map[string]any:
		out := make(map[string]any, len(x))
		for k, val := range x {
			if placeholder, ok := goldenChainKeys[k]; ok {
				if s, isString := val.(string); isString && s != "" {
					out[k] = placeholder
					continue
				}
			}
			out[k] = normaliseGolden(val, known)
		}
		return out
	case []any:
		out := make([]any, len(x))
		for i, val := range x {
			out[i] = normaliseGolden(val, known)
		}
		return out
	case string:
		// Longest first, so that no value is replaced inside another.
		for _, k := range slices.SortedFunc(maps.Keys(known), func(a, b string) int { return len(b) - len(a) }) {
			x = strings.ReplaceAll(x, k, known[k])
		}
		x = goldenTime.ReplaceAllStringFunc(x, func(ts string) string { return goldenDigit.ReplaceAllString(ts, "0") })
		x = goldenApprovalRef.ReplaceAllString(x, "apr_<ref>")
		return goldenLeft.ReplaceAllString(x, "(<left> from now)")
	}
	return v
}

// normaliseEntry is normaliseGolden for an audit entry, whose id and seq are its place in
// the log.
func normaliseEntry(e map[string]any, known map[string]string) map[string]any {
	out := normaliseGolden(e, known).(map[string]any)
	for k, placeholder := range map[string]string{"id": "<id>", "seq": "<seq>"} {
		if _, ok := out[k]; ok {
			out[k] = placeholder
		}
	}
	return out
}

// goldenJSON is v as stored in a golden file: indented, keys sorted, no HTML escaping.
func goldenJSON(t *testing.T, v any) string {
	t.Helper()
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	enc.SetIndent("", "  ")
	if err := enc.Encode(v); err != nil {
		t.Fatal(err)
	}
	return buf.String()
}

// generic is v decoded as JSON into maps, slices, strings, float64 and bools, as the
// golden file is read back.
func generic(t *testing.T, v any) any {
	t.Helper()
	data, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	var out any
	if err := json.Unmarshal(data, &out); err != nil {
		t.Fatal(err)
	}
	return out
}

// checkGolden compares the named cases with testdata/golden/<file>, or rewrites the file
// with -update. A mismatch is reported per case, as a line diff.
func checkGolden(t *testing.T, file string, cases map[string]any) {
	t.Helper()
	got := generic(t, cases).(map[string]any)
	path := filepath.Join("testdata", "golden", file)
	if *update {
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(path, []byte(goldenJSON(t, got)), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	data, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("%v (run with -update to create it)", err)
	}
	var want map[string]any
	if err := json.Unmarshal(data, &want); err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	names := slices.Sorted(maps.Keys(got))
	for name := range want {
		if _, ok := got[name]; !ok {
			names = append(names, name)
		}
	}
	slices.Sort(names)
	for _, name := range names {
		w, inWant := want[name]
		g, inGot := got[name]
		switch {
		case !inWant:
			t.Errorf("%s: new case %q (run with -update if intended):\n%s", file, name, goldenJSON(t, g))
		case !inGot:
			t.Errorf("%s: case %q is no longer produced", file, name)
		default:
			if ws, gs := goldenJSON(t, w), goldenJSON(t, g); ws != gs {
				t.Errorf("%s: case %q changed (- golden, + now; run with -update if intended):\n%s", file, name, lineDiff(ws, gs))
			}
		}
	}
}

// lineDiff is a line diff of want and got (longest common subsequence) with two lines of
// context around each change.
func lineDiff(want, got string) string {
	a, b := strings.Split(want, "\n"), strings.Split(got, "\n")
	lcs := make([][]int, len(a)+1)
	for i := range lcs {
		lcs[i] = make([]int, len(b)+1)
	}
	for i := len(a) - 1; i >= 0; i-- {
		for j := len(b) - 1; j >= 0; j-- {
			if a[i] == b[j] {
				lcs[i][j] = lcs[i+1][j+1] + 1
			} else {
				lcs[i][j] = max(lcs[i+1][j], lcs[i][j+1])
			}
		}
	}
	type line struct {
		mark byte
		text string
	}
	var lines []line
	i, j := 0, 0
	for i < len(a) || j < len(b) {
		switch {
		case i < len(a) && j < len(b) && a[i] == b[j]:
			lines = append(lines, line{' ', a[i]})
			i, j = i+1, j+1
		case j < len(b) && (i == len(a) || lcs[i][j+1] > lcs[i+1][j]):
			lines = append(lines, line{'+', b[j]})
			j++
		default:
			lines = append(lines, line{'-', a[i]})
			i++
		}
	}
	const context = 2
	var out strings.Builder
	last := -1
	for k, l := range lines {
		near := false
		for d := max(k-context, 0); d <= min(k+context, len(lines)-1); d++ {
			if lines[d].mark != ' ' {
				near = true
				break
			}
		}
		if !near {
			continue
		}
		if last >= 0 && k > last+1 {
			out.WriteString("  ...\n")
		}
		fmt.Fprintf(&out, "%c %s\n", l.mark, l.text)
		last = k
	}
	return out.String()
}
