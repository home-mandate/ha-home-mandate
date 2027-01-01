// SPDX-License-Identifier: AGPL-3.0-or-later

package fake

// Reporter is where the JSON wrappers report a message that changes on its way. Every
// testing.TB is one. The package does not name testing itself: a program that uses it, as
// tools/fakegateway does, would otherwise link the test framework.
type Reporter interface {
	Helper()
	Errorf(format string, args ...any)
}
