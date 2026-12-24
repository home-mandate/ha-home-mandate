// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"fmt"
	"math"
	"strings"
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
)

// maxWhole is the largest whole number a parameter may have: every whole number up to it
// has its own float64, and so its own JSON form.
const maxWhole = 1 << 53

// Target is the resource a command is for, as the core decided on it.
type Target struct {
	// ID is the resource's ID in the directory.
	ID string `json:"id"`
	// Identity is the resource's identity in the directory the decision used; empty if the
	// resource has none. An adapter that knows the resource under another identity now
	// refuses the command.
	Identity string `json:"identity"`
	// Category is the resource's category in the vocabulary (SPEC-v0 section 5).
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
	// number of the vocabulary's unit (e.g. brightness in percent, temperature in 0.01 °C).
	// Nil and empty both mean none.
	Params map[string]Value `json:"params"`
	// Deadline is the time after which nothing is sent.
	Deadline time.Time `json:"deadline"`
}

// Outcome says what became of a command. Done, refused by the platform and unknown mean
// that it may have been sent (Sent); not sent and refused by the adapter mean that it was
// not.
type Outcome string

// The outcomes of a command.
const (
	OutcomeDone              Outcome = "done"                // sent, and the platform carried it out
	OutcomeNotSent           Outcome = "not_sent"            // not sent: no connection, or ctx or Deadline ended first
	OutcomeRefusedByAdapter  Outcome = "refused_by_adapter"  // not sent: the adapter refused it itself
	OutcomeRefusedByPlatform Outcome = "refused_by_platform" // sent, and the platform refused it
	OutcomeUnknown           Outcome = "outcome_unknown"     // may have been sent; no answer came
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
// answered, the command was not sent, or ctx or Deadline ended. The contract:
//   - A command is sent at most once; the adapter never retries it.
//   - Nothing is sent after Deadline or after ctx ended. If either ends before the command
//     is sent, the outcome is OutcomeNotSent; if either ends after it was sent and before
//     the platform answered, OutcomeUnknown.
//   - OutcomeRefusedByAdapter: the adapter refused the command itself and sent nothing,
//     because it does not allow it, the target's identity is not the one it has now, or the
//     command cannot be put in the platform's terms.
//   - An adapter may only narrow: it never changes the target, adds targets, or widens the
//     command (another action, other or further parameters, other values).
//
// The core reads the answer with Interpret. Execute may be called from any goroutine.
type Executor interface {
	Execute(ctx context.Context, c Command) Result
}

// ErrInvalidCommand refuses a command that does not have the shape of the contract.
var ErrInvalidCommand = errors.New("platform: invalid command")

// CheckCommand returns nil if c has the shape of the contract, else ErrInvalidCommand,
// wrapped with what is wrong: the ID, the target or the action are no identifiers within
// their limits, the category or the action are not in v, there is no deadline, or there
// are more than MaxCommandParams parameters, one of which is no term or no valid Value.
// A valid Value has a known Kind and only the field of its Kind set: a number finite,
// whole and at most 2^53 from zero (-0 is 0), a text of at most MaxTextBytes without
// control or format characters. Parameter names and ranges are the core's to check.
// CheckCommand does not change c.
func CheckCommand(c Command, v Vocabulary) error {
	if field := checkHead(c, v); field != "" {
		return fmt.Errorf("%w: %s", ErrInvalidCommand, field)
	}
	if len(c.Params) > MaxCommandParams {
		return fmt.Errorf("%w: too many params", ErrInvalidCommand)
	}
	for n, val := range c.Params {
		if !identifier(n, MaxTermLength) || !param(val) {
			return fmt.Errorf("%w: param %q", ErrInvalidCommand, echo(n))
		}
	}
	return nil
}

// checkHead returns the field of c before its parameters that is invalid, or "".
func checkHead(c Command, v Vocabulary) string {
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
	case c.Deadline.IsZero():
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
// Detail becomes fit for one line of a log: every byte that is not UTF-8 and every
// control or format character, line or paragraph separator becomes U+FFFD, and it is cut
// to at most MaxDetailBytes before the first rune that does not fit.
func Interpret(r Result) Result {
	switch r.Outcome {
	case OutcomeDone, OutcomeNotSent, OutcomeRefusedByAdapter, OutcomeRefusedByPlatform, OutcomeUnknown:
	default:
		r.Outcome = OutcomeUnknown
	}
	r.Detail = logLine(r.Detail)
	return r
}

// logLine returns s cleaned and cut as Interpret describes; it reads no more of s than it
// keeps.
func logLine(s string) string {
	var b strings.Builder
	for _, r := range s {
		// A byte that is not UTF-8 comes as utf8.RuneError, U+FFFD.
		if unicode.In(r, unicode.Cc, unicode.Cf, unicode.Zl, unicode.Zp) {
			r = utf8.RuneError
		}
		if b.Len()+utf8.RuneLen(r) > MaxDetailBytes {
			break
		}
		b.WriteRune(r)
	}
	return b.String()
}
