// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"maps"
	"time"
)

// The details of the results Dispatch gives itself.
const (
	detailNotSent  = "not sent: ctx or deadline ended before the call"
	detailNoAnswer = "no answer before the deadline"
	detailPanic    = "the adapter panicked"
	detailNoReturn = "the adapter ended without an answer"
)

// answerGrace is how long Dispatch waits, once the deadline passed or ctx ended, for an
// adapter's answer that the command was not sent. An adapter learns of the end through the
// same context and answers "not sent" at that very moment; without the grace that answer
// would race with the end and come out unknown at random, and a command that was never
// written would keep its idempotency key and count as possibly sent. Small: it bounds how
// much longer than the deadline the core waits for an adapter that hangs.
const answerGrace = 250 * time.Millisecond

// Dispatch is the one way the core calls an adapter: it carries out c with e and returns
// the answer as Interpret reads it. c should have passed CheckCommand. Dispatch
//   - calls nothing and answers OutcomeNotSent if ctx or the deadline ended already;
//   - hands e a private copy of c, -0 made 0, so the caller's command is never touched;
//   - runs Execute in a goroutine of its own, with a context that ends at the deadline
//     and with ctx;
//   - counts a panic, whatever its value, and runtime.Goexit in Execute as OutcomeUnknown:
//     the command may have been sent;
//   - answers OutcomeUnknown once that context ends without an answer, unless within
//     answerGrace after its end an answer comes that says the command was not sent
//     (OutcomeNotSent, OutcomeRefusedByAdapter), which it takes; any other answer after
//     the end, also within the grace, is dropped as unknown: it may have been sent and the
//     platform's answer is not to be trusted after the deadline. The clock decides, too,
//     not only the context, whose timer can fire late under load. An adapter that ignores
//     ctx leaks its own goroutine, which ends when Execute returns; the core waits at most
//     until the deadline and answerGrace after it.
func Dispatch(ctx context.Context, e Executor, c Command) Result {
	if ctx.Err() != nil || !time.Now().Before(c.Deadline) {
		return Result{Outcome: OutcomeNotSent, Detail: detailNotSent}
	}
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	answer := make(chan Result, 1) // buffered: a late adapter does not block on it
	go execute(ctx, e, private(c), answer)
	select {
	case r := <-answer:
		if inTime(ctx) {
			return Interpret(r)
		}
		return late(r)
	case <-ctx.Done():
	}
	grace := time.NewTimer(answerGrace)
	defer grace.Stop()
	select {
	case r := <-answer:
		return late(r)
	case <-grace.C:
	}
	return Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}
}

// inTime reports whether ctx has not ended and the clock has not reached its deadline.
func inTime(ctx context.Context) bool {
	deadline, ok := ctx.Deadline()
	return ctx.Err() == nil && (!ok || time.Now().Before(deadline))
}

// late reads an answer that came after the end of the call: taken if it says that the
// command was not sent, else OutcomeUnknown.
func late(r Result) Result {
	if r = Interpret(r); !r.Outcome.Sent() {
		return r
	}
	return Result{Outcome: OutcomeUnknown, Detail: detailNoAnswer}
}

// execute sends e's answer to c on answer, or OutcomeUnknown if Execute panics or ends its
// goroutine without returning.
func execute(ctx context.Context, e Executor, c Command, answer chan<- Result) {
	returned := false
	defer func() {
		if returned {
			return
		}
		detail := detailNoReturn
		if recover() != nil {
			detail = detailPanic
		}
		answer <- Result{Outcome: OutcomeUnknown, Detail: detail}
	}()
	r := e.Execute(ctx, c)
	returned = true
	answer <- r
}

// private returns c with a copy of its parameters, -0 made 0; nil stays nil.
func private(c Command) Command {
	c.Params = maps.Clone(c.Params)
	for n, v := range c.Params {
		v.Number += 0 // -0 + 0 is 0; every other number stays
		c.Params[n] = v
	}
	return c
}
