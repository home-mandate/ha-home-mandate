// SPDX-License-Identifier: AGPL-3.0-or-later

// Package adaptertest checks an adapter against the contract of package platform. The
// tests of an adapter call Run with a factory that makes the adapter and a stand-in for
// its platform, and with hooks that drive the stand-in:
//
//	func TestContract(t *testing.T) {
//		adaptertest.Run(t, adaptertest.Config{Vocabulary: vocabulary, New: func(t testing.TB) adaptertest.Platform {
//			p := newFakePlatform(t)
//			return adaptertest.Platform{Adapter: NewAdapter(p.URL()), Disconnect: p.Drop, ...}
//		}})
//	}
//
// Every check is a subtest with a fresh platform. What was not checked is skipped with the
// reason: the checks of a part the adapter does not offer, those of a hook a platform may
// lack (Silent, Dismiss), what an adapter reports of a device out of reach if ChangeState
// takes none there, and, in tests built without -race, whether the adapter reads the
// parameters of a command after Execute returned. A part that is offered without the other
// hooks its checks need fails them.
//
// No call into the adapter keeps a check for ever. One that does not return in time, also one
// that returns only when its context ends, fails the check with the name of the call and ends
// it: a hanging call costs each check that makes it about 12 seconds. No check takes longer
// than three minutes, whatever the adapter does, so a run takes at most three minutes times
// the number of checks, divided by how many run side by side (-parallel). The end that go test
// sets itself (-timeout, ten minutes) is far off for an adapter that works.
//
// What the checks cannot see is left to the adapter's own tests: that Home and Account
// were read on the connection they are sent on, that the directory is complete and sent
// again before it is too old (platform.MaxDirectoryAge), and that the texts and values of
// commands mean on the platform what they mean in the vocabulary.
//
// No program uses this package, only tests (internal/boundary).
package adaptertest

import (
	"net/http"
	"testing"
	"time"

	"github.com/home-mandate/ha-home-mandate/platform"
)

// Config says how to test an adapter.
type Config struct {
	// Vocabulary are the categories and actions the gateway knows; required.
	Vocabulary platform.Vocabulary
	// New returns a new adapter that does not run yet, with a platform of its own that it
	// will reach; required. What it opens it closes with t.Cleanup. It is called once per
	// check, and the checks run side by side.
	New func(t testing.TB) Platform
}

// Platform is an adapter with the hooks that drive the platform behind it. A hook returns
// once the platform has done it; what the adapter makes of it may come later. Hooks are
// called from one goroutine at a time, also after the adapter's Run returned.
type Platform struct {
	Adapter platform.Adapter

	// Disconnect ends the connection between the adapter and the platform, and no new one
	// succeeds until Reconnect. Required.
	Disconnect, Reconnect func()
	// ChangeDirectory changes a resource or an area, e.g. a name, another way each time.
	// Required.
	ChangeDirectory func()
	// ChangeState changes the state of the device of Command. Required. Best it takes the
	// device out of reach and back: the state reported then is checked as well, else that is
	// skipped.
	ChangeState func()

	// Command is a command the platform carries out on one of its devices, with at least
	// one parameter; the checks set its ID and deadline. Required.
	Command platform.Command
	// Commands is how many commands for devices the platform got so far, whatever became of
	// them. Required.
	Commands func() int
	// HoldCommands makes the platform keep back its answer to the next command until
	// release is called. Required.
	HoldCommands func() (release func())
	// Silent makes the platform answer nothing that is asked from now on until release is
	// called. Nil if the adapter never waits for its platform; its check is skipped then.
	Silent func() (release func())

	// Channel is a bound channel that reaches a device now. Required with a Notifier.
	Channel platform.Channel
	// Shown are the messages the device of Channel shows now, with the key, the title, the
	// body and the choices it got. Required with a Notifier.
	Shown func() []platform.Message
	// Press makes the person subject choose choice on their device, and Dismiss remove the
	// message with key without an answer. Required with a Notifier; Dismiss is nil if the
	// platform does not report it; its check is skipped then.
	Press   func(subject, choice string)
	Dismiss func(subject, key string)
	// Person is the subject of an active account that Press, Dismiss, SignIn and Request
	// can name. Required with a Notifier, SignIn or Frontend. The platform has an
	// administrator and at least one person of the household.
	Person string

	// Hints are the hints the platform's own interface shows now, by key. Required with a
	// Board.
	Hints func() map[string]platform.Message

	// SignIn signs Person in at the platform's page url, as a browser does, and returns what
	// the platform sends back to the callback. Required with Parts.SignIn.
	SignIn func(url string) (code, state string)

	// Request is a request as the platform's interface passes it on, naming these subjects;
	// without one it names nobody. Required with a Frontend.
	Request func(subjects ...string) *http.Request
}

const (
	// long is how long a check waits for something that must come: a limit nothing reaches
	// that works, also on a slow machine.
	long = 30 * time.Second
	// never is how long a check waits for something that must not come.
	never = 200 * time.Millisecond
	// underWay is how long after a loss a report still counts as one that was on its way: an
	// adapter cannot hold back a call it is just about to make.
	underWay = time.Second
	// later is how long a check waits for something that must not come and that an adapter
	// may do after a wait of its own, such as sending a command again.
	later = 3 * time.Second
	// prompt is how long something may take that must not wait. The gateway goes on without
	// it after about one second; the rest is for slow machines. With shortTime it is less
	// than the time limits adapters set themselves instead of the core's.
	prompt = 2 * time.Second
	// poll is how often a check looks at a hook that cannot tell of a change.
	poll = 2 * time.Millisecond
	// callTime is the time a call of a part has.
	callTime = 10 * time.Second
	// checkTime is the time all a check waits for has together, so that one that is always
	// just in time does not go on for ever either.
	checkTime = 2 * time.Minute
	// checkMost is how long a check may take: its time, the calls that must not wait, and the
	// wait for the end of Run.
	checkMost = 3 * time.Minute
	// commandTime is the time a command has.
	commandTime = 10 * time.Second
	// shortTime is the time a command has whose end a check waits for: long enough to reach
	// the platform before it.
	shortTime = 1500 * time.Millisecond
)

// check is one check of the contract.
type check struct {
	name string
	run  func(e *env)
}

// checks are all checks, in the order of the contract.
func checks() []check {
	return []check{
		{"name", checkName},
		{"required_parts", checkRequiredParts},
		{"before_run", checkBeforeRun},
		{"connection_order", checkConnectionOrder},
		{"reconnect", checkReconnect},
		{"reports", checkReports},
		{"revisions", checkRevisions},
		{"states", checkStates},
		{"whole_directory_again", checkWholeDirectoryAgain},
		{"loss_during_directory", checkLossDuringDirectory},
		{"parts_during_directory", checkPartsDuringDirectory},
		{"end_of_run", checkEndOfRun},
		{"parts_away", checkPartsAway},
		{"end_of_context", checkEndOfContext},
		{"silent_platform", checkSilentPlatform},
		{"command_once", checkCommandOnce},
		{"command_params", checkCommandParams},
		{"command_params_kept", checkCommandParamsKept},
		{"command_refused", checkCommandRefused},
		{"command_late", checkCommandLate},
		{"command_deadline", checkCommandDeadline},
		{"command_cancelled", checkCommandCancelled},
		{"command_lost", checkCommandLost},
		{"command_away", checkCommandAway},
		{"notifier", checkNotifier},
		{"notifier_refuses", checkNotifierRefuses},
		{"answers", checkAnswers},
		{"dismissals", checkDismissals},
		{"board", checkBoard},
		{"channels", checkChannels},
		{"channel_status", checkChannelStatus},
		{"identity", checkIdentity},
		{"sign_in", checkSignIn},
		{"frontend", checkFrontend},
		{"page", checkPage},
		{"concurrent_use", checkConcurrentUse},
	}
}

// Run checks the adapter of c, each check in a subtest of t.
func Run(t *testing.T, c Config) {
	t.Helper()
	if c.New == nil || c.Vocabulary == nil {
		t.Fatal("adaptertest: Config needs New and Vocabulary")
	}
	for _, k := range checks() {
		t.Run(k.name, func(t *testing.T) {
			t.Parallel()
			k.run(newEnv(t, c))
		})
	}
}
