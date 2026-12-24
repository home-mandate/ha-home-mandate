// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math"
	"reflect"
	"strconv"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

// deadline is the deadline of the commands of these tests.
var deadline = started.Add(10 * time.Second)

// whole is a number value.
func whole(n float64) Value { return Value{Kind: KindNumber, Number: n} }

// word is a text value.
func word(s string) Value { return Value{Kind: KindText, Text: s} }

// command returns a valid command: the light lamp set to 40 percent.
func command() Command {
	return Command{ID: "c-1", Target: Target{ID: "light.lamp", Identity: "reg-light.lamp", Category: "light"},
		Action: "set", Params: map[string]Value{"brightness": whole(40)}, Deadline: deadline}
}

// manyParams returns n parameters, each a text of MaxTextBytes.
func manyParams(n int) map[string]Value {
	out := make(map[string]Value, n)
	for i := range n {
		out[fmt.Sprintf("p%d", i)] = word(strings.Repeat("t", MaxTextBytes))
	}
	return out
}

func TestCheckCommand(t *testing.T) {
	maxWhole := float64(1<<53 - 1)
	for _, tc := range []struct {
		name   string
		change func(c *Command)
		valid  bool
	}{
		{"valid", func(*Command) {}, true},
		{"nil params", func(c *Command) { c.Params = nil }, true},
		{"empty params", func(c *Command) { c.Params = map[string]Value{} }, true},
		{"no identity", func(c *Command) { c.Target.Identity = "" }, true},
		{"empty id", func(c *Command) { c.ID = "" }, false},
		{"id of the longest length", func(c *Command) { c.ID = strings.Repeat("i", MaxCommandIDLength) }, true},
		{"id one too long", func(c *Command) { c.ID = strings.Repeat("i", MaxCommandIDLength+1) }, false},
		{"id with a space", func(c *Command) { c.ID = "c 1" }, false},
		{"id with a newline", func(c *Command) { c.ID = "c\n1" }, false},
		{"empty target", func(c *Command) { c.Target.ID = "" }, false},
		{"target of the longest length", func(c *Command) { c.Target.ID = strings.Repeat("l", MaxIDLength) }, true},
		{"target one too long", func(c *Command) { c.Target.ID = strings.Repeat("l", MaxIDLength+1) }, false},
		{"target with a space", func(c *Command) { c.Target.ID = "light. lamp" }, false},
		{"identity of the longest length", func(c *Command) { c.Target.Identity = strings.Repeat("r", MaxIDLength) }, true},
		{"identity one too long", func(c *Command) { c.Target.Identity = strings.Repeat("r", MaxIDLength+1) }, false},
		{"identity not ASCII", func(c *Command) { c.Target.Identity = "rég" }, false},
		{"no category", func(c *Command) { c.Target.Category = "" }, false},
		{"unknown category", func(c *Command) { c.Target.Category = "toaster" }, false},
		{"no action", func(c *Command) { c.Action = "" }, false},
		{"action of another category", func(c *Command) { c.Action = "unlock" }, false},
		{"action no identifier", func(c *Command) { c.Action = "set " }, false},
		{"no deadline", func(c *Command) { c.Deadline = time.Time{} }, false},
		{"deadline now", func(c *Command) { c.Deadline = started }, false},
		{"deadline passed", func(c *Command) { c.Deadline = started.Add(-time.Second) }, false},
		{"deadline just after now", func(c *Command) { c.Deadline = started.Add(time.Nanosecond) }, true},
		{"deadline at the horizon", func(c *Command) { c.Deadline = started.Add(MaxCommandHorizon) }, true},
		{"deadline beyond the horizon", func(c *Command) { c.Deadline = started.Add(MaxCommandHorizon + time.Nanosecond) }, false},
		{"deadline in the year 10000", func(c *Command) { c.Deadline = time.Date(10000, 1, 1, 0, 0, 0, 0, time.UTC) }, false},
		{"deadline in the year 0", func(c *Command) { c.Deadline = time.Date(0, 1, 1, 0, 0, 0, 0, time.UTC) }, false},
		{"most params", func(c *Command) { c.Params = manyParams(MaxCommandParams) }, true},
		{"one param too many", func(c *Command) { c.Params = manyParams(MaxCommandParams + 1) }, false},
		{"name of the longest length", func(c *Command) { c.Params = map[string]Value{strings.Repeat("n", MaxTermLength): whole(1)} }, true},
		{"name one too long", func(c *Command) { c.Params = map[string]Value{strings.Repeat("n", MaxTermLength+1): whole(1)} }, false},
		{"empty name", func(c *Command) { c.Params = map[string]Value{"": whole(1)} }, false},
		{"name with a space", func(c *Command) { c.Params = map[string]Value{"bright ness": whole(1)} }, false},
		{"2^53-1", func(c *Command) { c.Params["brightness"] = whole(maxWhole) }, true},
		{"-(2^53-1)", func(c *Command) { c.Params["brightness"] = whole(-maxWhole) }, true},
		{"2^53", func(c *Command) { c.Params["brightness"] = whole(maxWhole + 1) }, false},
		{"-2^53", func(c *Command) { c.Params["brightness"] = whole(-maxWhole - 1) }, false},
		{"2^53+2", func(c *Command) { c.Params["brightness"] = whole(maxWhole + 3) }, false},
		{"zero", func(c *Command) { c.Params["brightness"] = whole(0) }, true},
		{"minus zero", func(c *Command) { c.Params["brightness"] = whole(math.Copysign(0, -1)) }, true},
		{"negative", func(c *Command) { c.Params["temperature"] = whole(-2150) }, true},
		{"a half", func(c *Command) { c.Params["brightness"] = whole(0.5) }, false},
		{"minus a half", func(c *Command) { c.Params["brightness"] = whole(-0.5) }, false},
		{"a fraction of a large number", func(c *Command) { c.Params["brightness"] = whole(1<<51 + 0.5) }, false},
		{"smallest fraction", func(c *Command) { c.Params["brightness"] = whole(math.SmallestNonzeroFloat64) }, false},
		{"not a number", func(c *Command) { c.Params["brightness"] = whole(math.NaN()) }, false},
		{"infinite", func(c *Command) { c.Params["brightness"] = whole(math.Inf(1)) }, false},
		{"minus infinite", func(c *Command) { c.Params["brightness"] = whole(math.Inf(-1)) }, false},
		{"number with text", func(c *Command) { c.Params["brightness"] = Value{Kind: KindNumber, Number: 40, Text: "40"} }, false},
		{"number with bool", func(c *Command) { c.Params["brightness"] = Value{Kind: KindNumber, Number: 40, Bool: true} }, false},
		{"text", func(c *Command) { c.Params["mode"] = word("heat") }, true},
		{"empty text", func(c *Command) { c.Params["mode"] = word("") }, true},
		{"text not ASCII", func(c *Command) { c.Params["mode"] = word("wärme") }, true},
		{"text of the longest length", func(c *Command) { c.Params["mode"] = word(strings.Repeat("ä", MaxTextBytes/2)) }, true},
		{"text one too long", func(c *Command) { c.Params["mode"] = word(strings.Repeat("a", MaxTextBytes+1)) }, false},
		{"text not UTF-8", func(c *Command) { c.Params["mode"] = word("\xff") }, false},
		{"text with a newline", func(c *Command) { c.Params["mode"] = word("heat\n") }, false},
		{"text with an escape", func(c *Command) { c.Params["mode"] = word("\x1b[2J") }, false},
		{"text with a bidi override", func(c *Command) { c.Params["mode"] = word("\u202eheat") }, false},
		{"text with a number", func(c *Command) { c.Params["mode"] = Value{Kind: KindText, Text: "heat", Number: 1} }, false},
		{"text with bool", func(c *Command) { c.Params["mode"] = Value{Kind: KindText, Text: "heat", Bool: true} }, false},
		{"bool true", func(c *Command) { c.Params["muted"] = Value{Kind: KindBool, Bool: true} }, true},
		{"bool false", func(c *Command) { c.Params["muted"] = Value{Kind: KindBool} }, true},
		{"bool with a number", func(c *Command) { c.Params["muted"] = Value{Kind: KindBool, Bool: true, Number: 1} }, false},
		{"bool with text", func(c *Command) { c.Params["muted"] = Value{Kind: KindBool, Text: "true"} }, false},
		{"no kind", func(c *Command) { c.Params["brightness"] = Value{Number: 40} }, false},
		{"empty value", func(c *Command) { c.Params["brightness"] = Value{} }, false},
		{"unknown kind", func(c *Command) { c.Params["brightness"] = Value{Kind: "integer", Number: 40} }, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := command()
			tc.change(&c)
			err := CheckCommand(c, known, started)
			if tc.valid != (err == nil) {
				t.Fatalf("CheckCommand = %v, want valid %v", err, tc.valid)
			}
			if err != nil && !errors.Is(err, ErrInvalidCommand) {
				t.Fatalf("CheckCommand = %v, want ErrInvalidCommand", err)
			}
		})
	}
}

func TestCheckCommandSaysWhatIsWrong(t *testing.T) {
	for _, tc := range []struct {
		change func(c *Command)
		want   string
	}{
		{func(c *Command) { c.ID = "" }, "id"},
		{func(c *Command) { c.Target.ID = "" }, "target id"},
		{func(c *Command) { c.Target.Identity = " " }, "target identity"},
		{func(c *Command) { c.Target.Category = "toaster" }, "target category"},
		{func(c *Command) { c.Action = "unlock" }, "action"},
		{func(c *Command) { c.Deadline = time.Time{} }, "deadline"},
		{func(c *Command) { c.Params = manyParams(MaxCommandParams + 1) }, "too many params"},
		{func(c *Command) { c.Params["bright ness"] = whole(1) }, `param "bright ness"`},
		{func(c *Command) { c.Params["brightness"] = whole(0.5) }, `param "brightness"`},
		{func(c *Command) { c.Params = map[string]Value{"x\n" + strings.Repeat("y", 2*MaxIDLength): whole(1)} }, `param "x\n` + strings.Repeat("y", MaxIDLength-2) + `"`},
	} {
		c := command()
		tc.change(&c)
		err := CheckCommand(c, known, started)
		if want := ErrInvalidCommand.Error() + ": " + tc.want; err == nil || err.Error() != want {
			t.Errorf("CheckCommand = %v, want %q", err, want)
		}
	}
}

func TestCheckCommandDoesNotChangeTheCommand(t *testing.T) {
	for _, c := range []Command{command(), {Params: map[string]Value{"x y": whole(0.5), "b": {Kind: KindBool, Number: 1}}}} {
		before := c
		before.Params = make(map[string]Value, len(c.Params))
		for n, v := range c.Params {
			before.Params[n] = v
		}
		_ = CheckCommand(c, known, started)
		if !reflect.DeepEqual(c, before) {
			t.Errorf("CheckCommand changed %+v into %+v", before, c)
		}
	}
}

func TestOutcomeSent(t *testing.T) {
	for _, tc := range []struct {
		outcome Outcome
		sent    bool
	}{
		{OutcomeDone, true},
		{OutcomeRefusedByPlatform, true},
		{OutcomeUnknown, true},
		{OutcomeNotSent, false},
		{OutcomeRefusedByAdapter, false},
		{"", true},
		{"maybe", true},
		{"Not_Sent", true},
	} {
		if got := tc.outcome.Sent(); got != tc.sent {
			t.Errorf("%q.Sent() = %v, want %v", tc.outcome, got, tc.sent)
		}
	}
}

func TestInterpretKeepsTheKnownOutcomes(t *testing.T) {
	for _, o := range []Outcome{OutcomeDone, OutcomeNotSent, OutcomeRefusedByAdapter, OutcomeRefusedByPlatform, OutcomeUnknown} {
		in := Result{Outcome: o, Detail: "service light.turn_on: ok, 12 ms"}
		if got := Interpret(in); got != in {
			t.Errorf("Interpret(%+v) = %+v", in, got)
		}
	}
}

func TestInterpretMakesAnUnknownOutcomeOutcomeUnknown(t *testing.T) {
	for _, o := range []Outcome{"", "maybe", "DONE", "done ", "not_sent\x00", "refused"} {
		if got := Interpret(Result{Outcome: o}); got.Outcome != OutcomeUnknown {
			t.Errorf("Interpret of %q = %q, want %q", o, got.Outcome, OutcomeUnknown)
		}
	}
}

func TestInterpretCleansTheDetail(t *testing.T) {
	long := strings.Repeat("a", MaxDetailBytes)
	for _, tc := range []struct {
		name, in, want string
	}{
		{"empty", "", ""},
		{"plain", "timeout after 5 s", "timeout after 5 s"},
		{"not ASCII", "Zeitüberschreitung", "Zeitüberschreitung"},
		{"newline", "ok\nlevel=error msg=forged", "ok\uFFFDlevel=error msg=forged"},
		{"carriage return and tab", "a\r\tb", "a\uFFFD\uFFFDb"},
		{"escape", "\x1b[31mred", "\uFFFD[31mred"},
		{"delete and C1", "a\x7fb\u0085c", "a\uFFFDb\uFFFDc"},
		{"bidi override", "a\u202eb", "a\uFFFDb"},
		{"line separator", "a\u2028b\u2029c", "a\uFFFDb\uFFFDc"},
		{"not UTF-8", "a\xffb\xc3", "a\uFFFDb\uFFFD"},
		{"replacement character stays", "a\uFFFDb", "a\uFFFDb"},
		{"at the limit", long, long},
		{"one over the limit", long + "b", long[:MaxDetailBytes-3] + "..."},
		{"cut before a rune that does not fit", strings.Repeat("a", MaxDetailBytes-1) + "é", strings.Repeat("a", MaxDetailBytes-3) + "..."},
		{"cut inside the runes", strings.Repeat("é", MaxDetailBytes), strings.Repeat("é", (MaxDetailBytes-3)/2) + "..."},
		{"rune that just fits", strings.Repeat("a", MaxDetailBytes-2) + "é", strings.Repeat("a", MaxDetailBytes-2) + "é"},
		{"replacement that does not fit", strings.Repeat("a", MaxDetailBytes-1) + "\n", strings.Repeat("a", MaxDetailBytes-3) + "..."},
		{"far over the limit", strings.Repeat("\n", 10*MaxDetailBytes), strings.Repeat("\uFFFD", (MaxDetailBytes-3)/3) + "..."},
		{"quotes and equals stay", `ok" level=ERROR msg="forged`, `ok" level=ERROR msg="forged`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got := Interpret(Result{Outcome: OutcomeDone, Detail: tc.in})
			if got.Detail != tc.want || got.Outcome != OutcomeDone {
				t.Fatalf("Interpret detail = %q, want %q", got.Detail, tc.want)
			}
			if len(got.Detail) > MaxDetailBytes || !utf8.ValidString(got.Detail) {
				t.Fatalf("detail of %d bytes, valid UTF-8 %v", len(got.Detail), utf8.ValidString(got.Detail))
			}
		})
	}
}

func TestInterpretKeepsAnUnknownOutcomeInTheDetail(t *testing.T) {
	for _, tc := range []struct {
		outcome Outcome
		detail  string
		want    string
	}{
		{"maybe", "ok", `unknown outcome "maybe": ok`},
		{"", "", `unknown outcome ""`},
		{"", "timeout", `unknown outcome "": timeout`},
		{"DONE", "", `unknown outcome "DONE"`},
		{"done\n", "x", "unknown outcome \"done\uFFFD\": x"},
		{"\xffdone", "", "unknown outcome \"\uFFFDdone\""},
		{Outcome(strings.Repeat("o", 2*MaxTermLength)), "x", `unknown outcome "` + strings.Repeat("o", MaxTermLength-3) + `...": x`},
		{"maybe", strings.Repeat("d", MaxDetailBytes), `unknown outcome "maybe": ` + strings.Repeat("d", MaxDetailBytes-3-len(`unknown outcome "maybe": `)) + "..."},
	} {
		got := Interpret(Result{Outcome: tc.outcome, Detail: tc.detail})
		if got.Outcome != OutcomeUnknown || got.Detail != tc.want {
			t.Errorf("Interpret(%q, %q) = %+v, want detail %q", tc.outcome, tc.detail, got, tc.want)
		}
	}
}

func TestCheckCommandReportsTheFirstParamByName(t *testing.T) {
	for range 20 {
		c := command()
		c.Params = map[string]Value{"d x": whole(1), "b x": whole(1), "c": whole(0.5), "a": whole(1), "e x": whole(1)}
		if err := CheckCommand(c, known, started); err == nil || err.Error() != ErrInvalidCommand.Error()+`: param "b x"` {
			t.Fatalf("CheckCommand = %v, want the param \"b x\"", err)
		}
	}
}

// TestADetailIsOneQuotedAttributeInALog: a cleaned detail with quotes, equals signs and a
// newline gives one record with one detail attribute in slog's text and JSON forms.
func TestADetailIsOneQuotedAttributeInALog(t *testing.T) {
	detail := Interpret(Result{Outcome: OutcomeDone, Detail: "ok\" level=ERROR msg=\"forged\nlevel=ERROR msg=forged"}).Detail
	noTime := func(_ []string, a slog.Attr) slog.Attr {
		if a.Key == slog.TimeKey {
			return slog.Attr{}
		}
		return a
	}
	var text, js bytes.Buffer
	slog.New(slog.NewTextHandler(&text, &slog.HandlerOptions{ReplaceAttr: noTime})).Info("command", "detail", detail)
	slog.New(slog.NewJSONHandler(&js, &slog.HandlerOptions{ReplaceAttr: noTime})).Info("command", "detail", detail)
	line, ok := strings.CutPrefix(text.String(), "level=INFO msg=command detail=")
	if !ok || strings.Count(line, "\n") != 1 || !strings.HasSuffix(line, "\n") {
		t.Fatalf("text record %q", text.String())
	}
	if got, err := strconv.Unquote(strings.TrimSuffix(line, "\n")); err != nil || got != detail {
		t.Fatalf("text detail %q (%v), want %q", got, err, detail)
	}
	if strings.Count(js.String(), "\n") != 1 {
		t.Fatalf("JSON records %q", js.String())
	}
	var record map[string]string
	if err := json.Unmarshal(js.Bytes(), &record); err != nil || len(record) != 3 || record["detail"] != detail {
		t.Fatalf("JSON record %v (%v), want level, msg and the detail %q", record, err, detail)
	}
}
