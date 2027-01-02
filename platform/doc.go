// SPDX-License-Identifier: AGPL-3.0-or-later

// Package platform is the contract between the gateway's core and the adapters that connect
// it to a smart home platform such as Home Assistant.
//
// An Adapter has a name, its Parts and Run. The parts are the interfaces the core calls:
// an Executor for commands and the Identity of the platform's people are required
// (CheckAdapter), the others are nil where the platform has nothing of the kind. Run
// connects, reports to the core's Host until its context ends, and connects again by
// itself; it returns before only for good, with ErrCredentialsRefused if the platform
// refuses the gateway. The Host takes the directory and its states (DirectoryHost), the
// facts of the household in one message (Home), the gateway's own account, which never
// approves (Account), the answers of people (Inbox) and that the channels changed. Host
// says what comes when; CheckHome and CheckAccount are the rules of both sides.
//
// The directory: an adapter reports every resource and area it knows as a Snapshot, then
// what changed as an Update from one revision to the next, and its connection as a Status.
// The adapter describes how a resource looks now; the core compares with what it knew and
// draws the consequences (renames, moves, new resources). Check and Apply are the rules of
// both sides: an invalid resource is left out, a snapshot that names an ID or an identity
// twice is refused as a whole, an update that does not follow the last revision makes the
// core ask for a snapshot. A resource without an identity is identified by its ID.
//
// The states: a snapshot carries the state of each resource, a StateUpdate new ones, each
// in full. A state holds readings under names the gateway fixes per category (ReadingKind),
// each a bool, number or text, numbers in the units of the vocabulary and temperatures in the
// household's; its quality says whether the device reported it, the platform assumes it, or
// nobody knows it, as while the device is not available. Caps say what the resource can do with each action;
// without them the core asks as before. Check and CheckStates leave out what is invalid:
// a reading, the caps, or the state of a resource the directory does not have.
//
// Commands: the core decides on one action for one resource (Target, with the identity
// the decision used) and sends it to an Executor as a Command, with parameters in the
// vocabulary's names and units and a deadline. It is sent at most once, never again, and
// never after its deadline; the adapter answers with an Outcome that says whether it may
// have been sent. An adapter may only refuse: not allowed, another identity or category
// now, or not representable. CheckCommand checks the shape; Dispatch, the only way the
// core calls an adapter, hands it a private copy, bounds the call by the deadline, counts
// a panic or a missing answer as unknown (an answer right after the end only if it says
// the command was not sent) and reads the answer with Interpret. Ranges stay the core's.
//
// Notifications: the core decides who is told what, in which language, and with which
// choices and keys; it sends a Message to a person's Channel (an adapter, a kind and the
// device's address) through a Notifier, and clears it by its key. A choice needs the person
// to unlock the device where the platform can ask for it. A Board, if the adapter has one,
// shows a hint without a person in the platform's own interface; without it the hint is in
// the gateway's interface only. The adapter reports a choice made as an Answer and a
// message removed unanswered as a Dismissal to the core's Inbox, which must not call back
// into the adapter. Both are untrusted: the core takes an answer only from an adapter it
// sent the message over, from a person it asked, with an exact choice it waits for.
// CheckChannel and CheckMessage check the shape; ValidLink what a tap may open.
//
// People: an adapter's Identity reports the platform's accounts as Persons (whether each
// may administer now, by the adapter's one rule) and the people of the household, who can
// be approvers, as HouseholdPersons with opaque references to their devices; the core hands
// the household it took back to the ChannelDirectory, which finds the owners of its
// channels in it, so that one list of candidates asks the platform once. A SignIn, if the
// platform has one, signs a human in and says who they are, never their rights; a
// Frontend names the user of a request behind the platform's own interface. Subjects have
// one form (ValidSubject); CheckPerson and CheckHouseholdPerson check the shape. Secret
// keeps a credential out of logs and encodings.
//
// The rules the package keeps:
//   - Neutral types only: resources, their state, commands and answers in the vocabulary of
//     the Home-Mandate Specification, never the names or data structures of one platform.
//   - Simple data that can cross a process boundary unchanged: no functions, channels or
//     platform types in it, errors as codes.
//   - The core decides what is executed; an adapter reports and carries out, and may only
//     narrow what the core allows.
//   - Only the standard library is imported (rule R3, checked by internal/boundary), so an
//     adapter written elsewhere depends on nothing but this package.
package platform
