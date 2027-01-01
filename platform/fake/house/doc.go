// SPDX-License-Identifier: AGPL-3.0-or-later

// Package house is a house for tests: a whole platform.Adapter with a memory and no platform
// behind it. A command changes the device it names, and the house reports the new state
// back, as a platform does. It has lights, a lock, a garage door, a blind, a thermostat, a
// camera and a media player in its areas, three people with phones, and a sign-in page of
// its own (SignInPage).
//
// It is strict: what the contract (package platform) refuses, it refuses as well, and what it
// sends follows the contract's order. Everything a test wants to happen in the house is a
// method of House: a person presses an answer (Press) or removes a notification (Dismiss),
// the connection is lost and comes back (Disconnect, Reconnect), devices and areas get other
// names, a device cannot be reached, the next command hangs or fails (Next).
//
// Its IDs look like those of no platform on purpose ("hall/lamp"), so that a test shows what
// takes an ID for Home Assistant's. Everything is safe for concurrent use.
package house
