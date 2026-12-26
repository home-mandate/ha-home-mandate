// SPDX-License-Identifier: AGPL-3.0-or-later

// Package testwait holds the time limits of the tests (docs/TESTING.md section 6). A test
// waits for an event or a state; these limits are only the net under it, the same on a
// fast laptop and on a CI runner with two CPUs under the race detector. No code outside
// tests uses this package.
package testwait

import "time"

const (
	// Long is how long a test waits at most for something that must happen. Reaching it
	// fails the test; a passing test never waits that long.
	Long = 30 * time.Second
	// Never is how long a test gives something that must not happen, when there is no
	// later event that proves it did not. On a slow machine such a check can only miss a
	// fault, never fail without one.
	Never = 200 * time.Millisecond
)
