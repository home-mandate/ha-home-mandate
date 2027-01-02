// SPDX-License-Identifier: AGPL-3.0-or-later

package platform

import (
	"context"
	"errors"
	"fmt"
)

// ErrCredentialsRefused: the platform refuses the gateway's credentials for good. An
// adapter whose Run returns an error wrapping it has nothing left to try; the gateway ends
// with a failure, so that somebody gives it others.
var ErrCredentialsRefused = errors.New("platform: credentials refused")

// ErrIncompleteAdapter refuses an adapter without a part the core cannot do without.
var ErrIncompleteAdapter = errors.New("platform: incomplete adapter")

// DirectoryHost is the core as it takes the directory. Directory, Changed and States come
// one at a time and in order; Status may come at any time, also while one of them runs,
// and statuses come in order. States brings new states of resources the directory has, as
// the last snapshot and updates made it, and the resources whose state is gone; a state
// update the host refuses as a whole makes it ask for a snapshot, which carries every
// state. Status and States must not call back into the adapter: an adapter may call them
// with its own locks held. Directory and Changed may take a while: the core stores what
// they changed before it answers, and it may call the adapter's Parts meanwhile, e.g. to
// tell people of many renames (see Host).
type DirectoryHost interface {
	Status(Status)
	Directory(Snapshot) Ack
	Changed(Update) Ack
	States(StateUpdate) Ack
}

// Host is the core as an adapter sees it, from the start of Run until Run returns; what
// comes later is ignored. Its methods may be called from any goroutine.
//
// Directory and Changed may call the adapter's Parts before they return: Identity,
// Channels and Notifier. An adapter must not call them from the goroutine that reads the
// platform's messages, nor with a lock held that its Parts take: the call would wait for an
// answer nobody reads until its time is over. It calls them from a goroutine of its own.
// No other method calls the adapter before it returns: what follows from Status, States,
// Home, Account, ChannelsChanged, Answered and Dismissed is done beside it, so they may
// come from the reading goroutine, which Home can hold up while the core stores a new time
// zone.
//
// The connection is told by Status. Its first Connected status says that answers, state
// changes and changes of the channels are reported from now on: an adapter sends it once
// its subscriptions are confirmed and before it reads anything again, so that nothing
// falls between. Requests the core made before then ask their approvers again, unless the
// status says that answers do not arrive (NoAnswers). A status that is not connected ends
// the connection for the core at once: an adapter tells it as soon as it knows, also while
// Directory or Changed has not returned, and starts no report after it. One that was on its
// way may still arrive; nothing is decided on it. The next connection is told only after it
// returned: otherwise it counts as a message of that one.
//
// On every connection the adapter then sends Home and Account, in any order and beside the
// directory, each as soon as it was read: the core decides nothing before it has a time
// zone (Home), its own account (Account) and the directory. Both belong to the connection
// they were read on: the core ignores them while not connected, and an adapter must not
// send what it read on an earlier connection. Either may come again when it changed. They
// may wait for the core's database.
//
// The other messages are not ignored without a connection. An answer or a dismissal counts
// whenever it comes, so an adapter never keeps one back to send it later; a directory is
// taken, but nothing is decided or read on it.
type Host interface {
	DirectoryHost
	Inbox
	// Home takes the facts of the household, all in one message: whoever sees the new time
	// zone sees the units that came with it. The core checks it (CheckHome).
	Home(Home)
	// Account takes the gateway's own account on the platform, which never approves.
	Account(Account)
	// ChannelsChanged says that the channels of ChannelDirectory may have changed. It
	// returns at once and may come with the adapter's locks held; the core looks again
	// later, once for several of them.
	ChannelsChanged()
}

// Adapter connects a platform to the core.
type Adapter interface {
	// Name names the adapter in its channels, answers and the logins of its people, e.g.
	// "hass" (ValidAdapterName). It never changes: the persons and phones the gateway stored
	// under another name are not found again. The gateway's commands have to be given the same
	// name (server.CommandLine).
	Name() string
	// Parts are what the adapter offers. The core asks once, before Run; the parts are used
	// from any goroutine, also before Run and after it returned, and then answer with an
	// error instead of waiting for a connection.
	Parts() Parts
	// Run connects to the platform and reports to h until ctx ends, and connects again
	// whenever the connection is lost; it is called once. When ctx ends it stops reporting,
	// ends its goroutines and returns. The gateway waits for that only about one second and
	// then goes on without it; nothing the adapter sends afterwards counts. Returning before
	// ctx ended, with an error or without one, ends the gateway with a failure;
	// ErrCredentialsRefused says why if the platform refuses the gateway for good.
	Run(ctx context.Context, h Host) error
}

// Parts are the interfaces of an adapter. Executor and Identity are required; without one of
// the others (nil) the platform has none, and the core does without it.
//
// A method with a context may ask the platform and must return when its context ends: the
// core goes on without its answer about one second later. While too many such calls have
// not returned, the core makes no new ones; a command it did not hand over counts as not
// sent. SignIn, Page and the methods without a context (SignIn.SignInURL,
// ChannelDirectory.CheckChannel, Frontend.RequestUser) must answer at once, without asking
// the platform: the core sets them no time limit.
//
// A call of the core that panics fails, and only that call: it counts as an error, a command
// as unknown, and a call without an error as no answer (no page, no user, no link). A panic
// in a goroutine the adapter started, in Run, in Name, in Parts or in a method of an error the
// adapter returned (Is, As, Unwrap) is not caught and ends the gateway.
type Parts struct {
	// Executor carries out commands.
	Executor Executor
	// Identity reports the platform's people.
	Identity Identity
	// Notifier delivers messages to people; without it approvers answer in the gateway's UI.
	Notifier Notifier
	// Board shows hints in the platform's own interface.
	Board Board
	// Channels lists and resolves the channels Notifier delivers to.
	Channels ChannelDirectory
	// Frontend names the user of a request behind the platform's own interface.
	Frontend Frontend
	// SignIn makes a sign-in of humans with the platform that comes back to callback, a path
	// of the gateway. The core has more than one, each with a callback of its own.
	SignIn func(callback string) (SignIn, error)
	// Page returns the link (ValidLink) that opens the page path of the gateway's UI inside
	// the platform's own interface: "" or a path such as "/requests/<id>". It returns "" if
	// the UI is not there.
	Page func(path string) string
	// Operations are the platform's operations the adapter may ever use, by the platform's
	// names; the UI shows them to explain the rights the gateway needs.
	Operations []string
}

// ValidAdapterName reports whether name can be the name of an adapter: 1 to MaxTermLength
// letters or digits of ASCII, "_" or "-". It is the source of the logins of the adapter's
// people, so it has the form of a subject.
func ValidAdapterName(name string) bool {
	return len(name) <= MaxTermLength && ValidSubject(name)
}

// CheckAdapter asks a for its parts and returns them if a has a name (ValidAdapterName) and
// the required ones, else ErrIncompleteAdapter wrapped with what is missing. The core uses the parts returned and asks for no others.
func CheckAdapter(a Adapter) (Parts, error) {
	if a == nil {
		return Parts{}, fmt.Errorf("%w: none", ErrIncompleteAdapter)
	}
	if !ValidAdapterName(a.Name()) {
		return Parts{}, fmt.Errorf("%w: name", ErrIncompleteAdapter)
	}
	p := a.Parts()
	switch {
	case p.Executor == nil:
		return Parts{}, fmt.Errorf("%w: %s has no executor", ErrIncompleteAdapter, a.Name())
	case p.Identity == nil:
		return Parts{}, fmt.Errorf("%w: %s has no identity", ErrIncompleteAdapter, a.Name())
	}
	return p, nil
}
