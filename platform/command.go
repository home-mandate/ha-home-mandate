// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"math"
	"slices"
	"time"
	"unicode"
	"unicode/utf8"
)

// Limits of commands and their results. Text parameters share MaxTextBytes with the text
// of readings; names of actions and parameters are terms (MaxTermLength).
const (
	MaxCommandIDLength = 64  // command ID, printable ASCII without space
	MaxCommandParams   = 16  // parameters of one command
	MaxDetailBytes     = 512 // detail of a result as Interpret keeps it, UTF-8
	// MaxCommandHorizon is how far after now a deadline may lie. The core waits at most
	// 10 s for a call, and a confirmed command never waits longer than its call; the rest
	// is headroom for a slow clock or a call timeout the core may raise, without letting a
	// command wait for minutes. It also keeps deadlines in the years JSON can hold.
	MaxCommandHorizon = 2 * time.Minute
)

// maxWhole is the largest whole number a parameter may have: 2^53-1, the largest that
// I-JSON (RFC 7493) and JavaScript (Number.MAX_SAFE_INTEGER) hold exactly, so an adapter
// in TypeScript gets every value as sent.
const maxWhole = 1<<53 - 1

// ellipsis ends a text that Interpret cut.
const ellipsis = "..."

// Target is the resource a command is for, as the core decided on it.
type Target struct {
	// ID is the resource's ID in the directory.
	ID string `json:"id"`
	// Identity is the resource's identity in the directory the decision used; empty if the
	// core knew none. The core compares it with its directory right before the call; what
	// changed since, only the adapter knows. It refuses the command if it now knows the
	// resource under another identity, or under one at all where Identity is empty.
	Identity string `json:"identity"`
	// Category is the resource's category in the vocabulary (SPEC-v0 section 5). An
	// adapter refuses the command if the category it has for the ID is another.
	Category string `json:"category"`
}

// Command is one action on one resource, decided by the core. It is sent at most once.
type Command struct {
	// ID is unique per call and serves the logs only; it is never a secret.
	ID     string `json:"id"`
	Target Target `json:"target"`
	// Action is an action of the target's category in the vocabulary.
	Action string `json:"action"`
	// Params are the parameters by their names in the vocabulary, each number a whole
	// number of the vocabulary's unit (e.g. brightness in percent). A temperature is in hundredths of a degree, unlike in a
	// reading: 2150 is 21.5 °C, and the names of those in Fahrenheit end in "_f".
	// Nil and empty both mean none.
	Params map[string]Value `json:"params"`
	// Deadline is the time after which nothing is sent.
	Deadline time.Time `json:"deadline"`
}

// Outcome says what became of a command. Done, refused by the platform and unknown mean
// that it may have been sent (Sent); not sent and refused by the adapter mean that it was
// not. The core never sends a command again, whatever the outcome: one that was not sent
// only lets it tell people that it was not executed, never retry. An adapter can claim
// "not sent" falsely; the contract cannot check that.
type Outcome string

// The outcomes of a command.
const (
	// OutcomeDone: sent, and the platform accepted and acknowledged it. It does not say
	// that the device did it.
	OutcomeDone Outcome = "done"
	// OutcomeNotSent: the adapter is certain that nothing of the command left its process,
	// e.g. it had no connection before it began to write, or ctx or Deadline ended first.
	// Any doubt (a write error, a partial write, a connection lost during the write or a
	// reconnect while the command was on its way) is OutcomeUnknown.
	OutcomeNotSent Outcome = "not_sent"
	// OutcomeRefusedByAdapter: not sent; the adapter refused the command itself.
	OutcomeRefusedByAdapter Outcome = "refused_by_adapter"
	// OutcomeRefusedByPlatform: sent, and the platform refused it.
	OutcomeRefusedByPlatform Outcome = "refused_by_platform"
	// OutcomeUnknown: it may have been sent; no answer came, or one that cannot be trusted.
	OutcomeUnknown Outcome = "outcome_unknown"
)

// Sent reports whether a command with this outcome may have been sent: false only for
// OutcomeNotSent and OutcomeRefusedByAdapter. Any other value, one the contract does not
// know included, may have been sent.
func (o Outcome) Sent() bool {
	return o != OutcomeNotSent && o != OutcomeRefusedByAdapter
}

// Result is what an adapter answers to a command.
type Result struct {
	Outcome Outcome `json:"outcome"`
	// Detail is for the log only: untrusted text, never shown to agents or people.
	Detail string `json:"detail"`
}

// Executor carries out commands. Execute never retries; it returns when the platform has
// answered, the command was not sent, or ctx or Deadline ended. The core calls it through
// Dispatch only. The contract:
//   - A command is sent at most once; the adapter never retries it, and the core never
//     sends it again, whatever the answer.
//   - The core hands over a private copy. The adapter must not keep Params, or write to
//     them, after Execute returns.
//   - Nothing is sent after Deadline or after ctx ended. If either ends before the command
//     is sent, the outcome is OutcomeNotSent; if either ends after it was sent and before
//     the platform answered, OutcomeUnknown. OutcomeNotSent needs certainty that nothing
//     left the process; any doubt is OutcomeUnknown.
//   - OutcomeRefusedByAdapter: the adapter refused the command itself and sent nothing,
//     because it does not allow it, the target's identity or category is not the one it
//     has now, or the command cannot be put in the platform's terms.
//   - An adapter may only narrow: it never changes the target, adds targets, or widens the
//     command (another action, other or further parameters, other values).
//   - The answer belongs to the call it returns from. A wire between processes must match
//     answers to command IDs itself and drop those that come late.
//
// Execute may be called from any goroutine.
type Executor interface {
	Execute(ctx context.Context, c Command) Result
}

// ErrInvalidCommand refuses a command that does not have the shape of the contract.
var ErrInvalidCommand = errors.New("platform: invalid command")

// CheckCommand returns nil if c has the shape of the contract at now, else
// ErrInvalidCommand, wrapped with what is wrong: the ID, the target or the action are no
// identifiers within their limits, the category or the action are not in v, the deadline
// is not after now or more than MaxCommandHorizon after it, or there are more than
// MaxCommandParams parameters, one of which is no term or no valid Value; of those, the
// first by name is named. A valid Value has a known Kind and only the field of its Kind
// set: a number finite, whole and at most 2^53-1 from zero (-0 is 0), a text of at most
// MaxTextBytes without control or format characters. Parameter names and ranges are the
// core's to check. CheckCommand does not change c.
func CheckCommand(c Command, v Vocabulary, now time.Time) error {
	if field := checkHead(c, v, now); field != "" {
		return fmt.Errorf("%w: %s", ErrInvalidCommand, field)
	}
	if len(c.Params) > MaxCommandParams {
		return fmt.Errorf("%w: too many params", ErrInvalidCommand)
	}
	for _, n := range slices.Sorted(maps.Keys(c.Params)) {
		if !identifier(n, MaxTermLength) || !param(c.Params[n]) {
			return fmt.Errorf("%w: param %q", ErrInvalidCommand, echo(n))
		}
	}
	return nil
}

// checkHead returns the field of c before its parameters that is invalid at now, or "".
func checkHead(c Command, v Vocabulary, now time.Time) string {
	switch {
	case !identifier(c.ID, MaxCommandIDLength):
		return "id"
	case !identifier(c.Target.ID, MaxIDLength):
		return "target id"
	case c.Target.Identity != "" && !identifier(c.Target.Identity, MaxIDLength):
		return "target identity"
	case c.Target.Category == "" || !v.Category(c.Target.Category):
		return "target category"
	case !identifier(c.Action, MaxTermLength) || !v.Action(c.Target.Category, c.Action):
		return "action"
	case !c.Deadline.After(now) || c.Deadline.Sub(now) > MaxCommandHorizon:
		return "deadline"
	}
	return ""
}

// param reports whether val is a valid parameter value: its Kind known and only its field
// set.
func param(val Value) bool {
	switch val.Kind {
	case KindBool:
		return val.Number == 0 && val.Text == ""
	case KindNumber:
		n := val.Number
		return !val.Bool && val.Text == "" && math.Trunc(n) == n && math.Abs(n) <= maxWhole
	case KindText:
		return !val.Bool && val.Number == 0 && len(val.Text) <= MaxTextBytes && printable(val.Text)
	}
	return false
}

// Interpret is the core's reading of an adapter's answer. An Outcome the contract does not
// know, the empty one included, becomes OutcomeUnknown: the command may have been sent.
// What the adapter claimed stays in the detail, as `unknown outcome "<outcome>": <detail>`,
// the outcome cleaned and cut to MaxTermLength bytes. The detail becomes fit for a log as
// one quoted attribute (log/slog quotes it; quotes and equals signs stay): every byte that
// is not UTF-8 and every control or format character, line or paragraph separator becomes
// U+FFFD, and a detail over MaxDetailBytes is cut on a rune boundary and ends with "...",
// within MaxDetailBytes.
func Interpret(r Result) Result {
	switch r.Outcome {
	case OutcomeDone, OutcomeNotSent, OutcomeRefusedByAdapter, OutcomeRefusedByPlatform, OutcomeUnknown:
	default:
		claimed := `unknown outcome "` + logText(string(r.Outcome), MaxTermLength) + `"`
		if r.Detail != "" {
			claimed += ": " + r.Detail
		}
		r.Outcome, r.Detail = OutcomeUnknown, claimed
	}
	r.Detail = logText(r.Detail, MaxDetailBytes)
	return r
}

// logText returns s cleaned and cut to limit bytes as Interpret describes; it reads no more
// of s than it keeps.
func logText(s string, limit int) string {
	out := make([]byte, 0, min(len(s), limit))
	for _, r := range s {
		// A byte that is not UTF-8 comes as utf8.RuneError, U+FFFD.
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			r = utf8.RuneError
		}
		if len(out)+utf8.RuneLen(r) > limit {
			return cut(out, limit)
		}
		out = utf8.AppendRune(out, r)
	}
	return string(out)
}

// cut returns text shortened on a rune boundary so that it ends with the ellipsis within
// limit bytes.
func cut(text []byte, limit int) string {
	for len(text) > limit-len(ellipsis) {
		_, size := utf8.DecodeLastRune(text)
		text = text[:len(text)-size]
	}
	return string(text) + ellipsis
}
