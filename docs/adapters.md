# Writing an adapter

For people who know their smart home platform (KNX, ioBroker, openHAB, …) and some Go, and want
to connect it to the gateway. You need no knowledge of the gateway's code.

> **The contract is not stable yet.** It may change with every version, and its packages move to
> another repository before 1.0. Read it, try it, tell us what is missing, but do not build
> anything on it now that others depend on.

The contract is the Go package [`platform`](../platform). Its comments are the exact rules; this
guide explains them in the order you need them. All code here comes from
[`platform/example`](../platform/example), a small adapter that works; a test compares the two.

## 1. What an adapter is

The gateway has two halves. The **core** decides: it knows the mandates, the agents, the approvals
and the audit log. An **adapter** knows one platform. It does two things:

- It **reports**: which devices there are, in which rooms, in which state, and who the people are.
- It **carries out**: one command for one device, if the core says so.

An adapter does **not** decide. It may refuse a command, but it never changes one, never adds a
device to it, and never sends it a second time. It does not check mandates or approvals: what
arrives has passed them. And it never guesses: where it does not know, it says so. The contract
has a word for "unknown" in every place where that can happen.

The core speaks the vocabulary of the
[Home-Mandate Specification](https://home-mandate.org): categories such as `light`, actions such
as `turn_on`, brightness in percent. Your adapter translates. No name or number of your platform's
own protocol reaches the core.

An adapter runs in the gateway's process today. So it can break it: see [Panics](#15-panics).

## 2. The smallest adapter

An adapter has a name, its parts, and `Run` ([`platform.Adapter`](../platform/adapter.go)):

```go
// Name names the adapter.
func (a *Adapter) Name() string { return Name }

// Parts are the two parts an adapter must have; without the others the core does without.
func (a *Adapter) Parts() platform.Parts {
	return platform.Parts{Executor: a, Identity: a}
}
```

- **Name** never changes. Stored channels and logins carry it. It must equal the sign-in source
  the gateway was built with, or the gateway does not start.
- **Parts** are the interfaces the core calls. `platform.Executor` (commands) and
  `platform.Identity` (people) are required. Everything else may be missing (nil), and the core
  then does without:

| Part of `platform.Parts` | For | Without it |
|---|---|---|
| `Executor` | Commands ([section 7](#7-commands)) | The gateway does not start |
| `Identity` | People ([section 9](#9-people)) | The gateway does not start |
| `SignIn` | Signing in with the platform's own login | People cannot sign in to the gateway in a browser, so no agent can be admitted over OAuth. For a real adapter this part is as good as required |
| `Notifier` | Messages on people's phones ([section 10](#10-messages-channels-and-the-board)) | Approvers answer in the gateway's UI only |
| `Channels` | The list of phones a person can choose | No phone can be chosen |
| `Board` | A hint in the platform's own interface | The hint is in the gateway's UI only |
| `Frontend` | The gateway's UI inside the platform's interface | The UI has its own address only |
| `Page` | Links to the UI inside the platform's interface | No such links |
| `Operations` | The platform's operations you use, shown to people | Nothing is shown |

The gateway logs once at its start which parts are missing.

- **Run** connects, reports to `platform.Host` until its context ends, and connects again by
  itself. It is called once:

```go
// Run keeps a connection to the bus until ctx ends.
func (a *Adapter) Run(ctx context.Context, h platform.Host) error {
	for ctx.Err() == nil {
		err := a.connection(ctx, h)
		if errors.Is(err, errPassword) {
			return fmt.Errorf("%w: %w", platform.ErrCredentialsRefused, err)
		}
		if ctx.Err() == nil {
			a.log.Warn("no connection to the bus", "error", err)
		}
		pause(ctx, retry)
	}
	return ctx.Err()
}
```

If `Run` returns before its context ends, the gateway ends with a failure. So return early only if
trying again makes no sense. `platform.ErrCredentialsRefused` says that the platform refuses the
password for good. Do not return it if the platform is only slow or starting.

When the context ends, stop reporting, end your goroutines and return. The gateway waits about one
second, then it goes on without you.

Read the example in this order: [`adapter.go`](../platform/example/adapter.go) (connection and
reports), [`commands.go`](../platform/example/commands.go),
[`people.go`](../platform/example/people.go). [`bus.go`](../platform/example/bus.go) is the
simulated platform; you can skip it.

## 3. A connection, step by step

Every connection has the same course:

1. **Connect and log in.** Ask for the platform's events, and wait until it confirms that they come.
2. **Report the status** with `Connected: true` (`platform.Status`). It means: from now on I hear
   every change. So send it after the events are confirmed, and before you read anything.
3. **Report the household** (`platform.Home`) and **the gateway's own account**
   (`platform.Account`), and **read and report the directory** (`platform.Snapshot`), in any order.
4. **Report what changes**, as long as the connection lasts.
5. **When it is lost**, report a status with `Connected: false` at once.

The core decides nothing before it has all three of step 3: the time zone (mandates have times of
day), the account (it must never approve) and the directory. All three belong to their connection.
Read them again on the next one; never send what you read before.

### Two goroutines

`Host.Directory` and `Host.Changed` may call your parts before they return. For example, the core
asks for the administrators to tell them about renamed devices. If you call `Host.Directory` from
the goroutine that reads the platform's messages, the answer to that question is never read, and
both sides wait until the time is over.

So one goroutine reads, and another one reports the directory:

```go
	a.connected(l)
	a.status(h, true)
	telling := make(chan struct{})
	go func() {
		defer close(telling)
		if err := a.tell(ctx, h, l); err != nil && ctx.Err() == nil {
			a.log.Warn("the bus does not say what it has", "error", err)
			l.Close()
		}
	}()
	err = a.listen(h, l)
```

Also hold no lock during these two calls that one of your parts needs. `Host.Status` and
`Host.States` never call back; you may call them from anywhere, also with a lock held.

`Directory`, `Changed` and `States` must come one at a time and in order. So must the statuses. In
the example only one goroutine sends each of them.

### When the connection is lost

```go
	// Nothing read on this connection may reach the core after its end, so the other
	// goroutine ends first. It does at once: without a line every question fails.
	a.disconnected()
	cancel()
	<-telling
	if run.Err() == nil {
		a.status(h, false)
	}
	return err
```

While there is no connection, every call of a part returns an error at once, and a command is not
sent. Do not wait for the next connection, and do not answer from memory.

If events can get lost without a lost connection (a queue that is full, a message you cannot read),
treat it like a lost connection, or count it in `Missed` ([section 5](#5-revisions)). Never go on
as if nothing happened.

## 4. The directory and identity

The directory is a `platform.Snapshot`: every area and every device (`platform.Resource`), with
their states. Only a snapshot tells the core that a device it does not list is gone.

```go
	for _, d := range s.devices {
		r := platform.Resource{ID: d.address, Identity: d.serial, Name: d.name, Category: categoryOf(d)}
		for place := d.place; place != ""; place = above[place] {
			r.Areas = append(r.Areas, place) // the room and every area above it
		}
		out.Resources = append(out.Resources, r)
		out.States = append(out.States, stateOf(d))
	}
```

- **ID** is the name mandates use. It should stay the same as long as the platform keeps the
  device.
- **Name** is what people call it.
- **Category** is one of the vocabulary. If you do not know what a device is, say `other`. Never
  guess: a door opener reported as `light` gets the rules for lights.
- **Areas** are the room **and every area above it**, such as the floor. If you leave out the
  floor, no rule for the floor applies to the device, and that includes a rule that denies.

### Identity: the most important field

`Identity` answers one question: is this still the same device? It changes **exactly** when the
device may be another one.

| What the core sees | What it takes it for |
|---|---|
| Same ID, same identity | The same device |
| Another ID, same identity | The same device, renamed. Rules for the old ID keep applying to it until a person decides what they should mean |
| Same ID, another identity | A new device. Nothing decided about the old one counts for it |
| No identity (`""`) | The ID is the identity: a new ID is a new device |

Use something that belongs to the device or to its entry in the platform: a serial number, a
registry ID, a UUID. Not its name, and not its address.

What goes wrong if an ID is used again and you do not notice? Somebody allowed an agent to switch
`1/1/1`, a lamp. Later the address is given to the garage door, and the identity stays the same.
Then the agent may open the garage, and nobody was asked. The core cannot see this. Only you can.

If your platform has no lasting identity, leave the field empty and say so to your users. Do not
invent one, for example from the name and the room: it changes when it should not and stays when it
should change.

If you check the identity and then send the command to an address, the device can change in
between. So after an event about the directory, send no command until you have read the directory
again; the example answers "not sent" in that time. If the platform can check the identity itself,
send it along with the command.

### What makes a directory invalid

The core uses the function `platform.Check`, and you can use it too. One bad device is left out,
and the rest stays; the answer (`platform.Ack`) lists it in `Rejected`, so log that. Some mistakes
refuse the whole directory, because the core cannot tell what is right:

| Error | Why |
|---|---|
| `platform.ErrDuplicateID` | Two devices with the same ID |
| `platform.ErrDuplicateIdentity` | Two devices with the same identity |
| `platform.ErrDuplicateState` | Two states for the same device |
| `platform.ErrAreas` | An area twice, with an unknown parent, or inside itself |
| `platform.ErrNoTime` | `Started` is missing |
| `platform.ErrTooLarge` | More devices or areas than the limits |
| `platform.ErrGap` | An update that does not follow the last directory |
| `platform.ErrUpdate` | An update that contradicts the directory |

You do not get the error itself: the core logs it and answers `NeedFull`. Then send a whole
snapshot, after a short pause. Until it comes, the core decides nothing.

## 5. Revisions

The core must never decide on an old picture of the home. Three numbers and one time see to that.
All numbers come from one counter in your adapter. It goes up with every change of the directory
you hear of, and it never goes down.

- `Rev` in a snapshot: this contains every change up to number `Rev`.
- `Behind` in a status: I have heard of change number `Behind`. The core decides nothing until a
  directory with at least this `Rev` comes.
- `Missed` in a status: I may have missed changes up to this number. Agents may still read for a
  short time while you are only *behind*, but not if something was *missed*.
- `Started` in a snapshot: when you **began** to read it, not when you finished.

Count first, then read:

```go
	a.mu.Lock()
	rev := a.rev // before the question: the answer has every change up to it
	a.mu.Unlock()
	started := time.Now()
```

Two rules follow from `Started`:

- **A directory counts only if it was begun on the newest connection**, after its first status.
  Whatever its `Rev` says, an older one is not used. A time in the future counts as now.
- **A directory gets too old** after `platform.MaxDirectoryAge`, even if nothing changed, because
  events alone do not prove that none was missed. So read everything again in time and send it. An
  unchanged one is sent as a snapshot with the same `Rev`:

```go
	// refresh is how often the whole directory is read and sent although nothing changed,
	// so that the core never takes it for too old.
	refresh = platform.MaxDirectoryAge / 3
```

When an event says that the directory changed, count it and report the status. Do this in the
goroutine that reads, before the directory is read again:

```go
// changed counts a change of the directory. No command is sent before it was read.
func (a *Adapter) changed() {
	a.mu.Lock()
	defer a.mu.Unlock()
	a.rev++
	a.known = nil
}
```

### Updates are optional

Instead of a new snapshot you can send what changed, as a `platform.Update` with `Host.Changed`. It
goes from one revision to the next: `From` must be the `Rev` the core has, and `To` must be higher.
It is worth it only for a large home with many changes. The example always sends a snapshot. A new
state is not a change of the directory: it needs no new `Rev`.

## 6. States

A state (`platform.State`) is always whole: it replaces the one before. Send the first ones in the
snapshot and later ones with `Host.States`. A device without a state is no device for an agent: a
request for it is denied. If a state goes away, name the device in `Gone` of
`platform.StateUpdate`.

```go
	case d.kind == dimmer:
		st.Readings["state"] = text(map[bool]string{true: "on", false: "off"}[d.level > 0])
		st.Readings["brightness"] = platform.Reading{Quality: platform.QualityReported, Unit: "%",
			Value: platform.Value{Kind: platform.KindNumber, Number: float64(d.level) * 100 / fullLevel}}
```

- **Readings** have fixed names for each category. `platform.ReadingKind` knows them; the list is in
  [`state.go`](../platform/state.go). Every category has `state` (a word, such as `on`) and `class`
  (what kind of device it is). A name the gateway does not know is left out.
- **Numbers** are in the units of the vocabulary: brightness in percent, not 0 to 255. Do not round
  them. Temperatures are the exception: degrees in the unit of the household, and `Unit` says which.
- **Quality** says how sure the value is: `platform.QualityReported` (the device said it),
  `platform.QualityAssumed` (the platform believes it, for example after its own command) or
  `platform.QualityUnknown` (nobody knows; then there is no value).
- **Caps** say what this device can do. `nil` means: I do not know. Not nil means: only these
  actions. In an action, nil `Params` or `Modes` mean any, and an empty list means none. Caps keep
  people from being asked about something the device cannot do. They are no permission.

### A device that is out of reach

If the platform cannot reach a device, set `Available: false` **and** report the reading `state` as
unknown. Do the same with every other reading whose last value may no longer hold:

```go
	case !d.reachable:
		// The bus still has the last level, but nobody knows whether it holds.
		st.Readings["state"] = platform.Reading{Quality: platform.QualityUnknown}
```

What the core does with it:

- An agent that reads the device gets the state `unavailable`. Another reading that is unknown
  comes without a value.
- A reading you leave as it was **is shown**, as if it held now. That is why you must not.
- If you leave out the reading `state` altogether, the core takes the device for one whose state
  nobody may read, and the agent gets no state at all.
- **The core still sends commands.** It does not refuse one because a device is out of reach. Your
  adapter gets it, tries or refuses, and says what happened. In the example the bus refuses it, so
  the answer is `platform.OutcomeRefusedByPlatform`.

### What agents do not see

Agents get `state` and a few of the other readings, not everything you report. A text that is long,
or that looks like an address or a key, is left out. Of devices of category `other` they see the
state only if the ID begins with one of a few names from Home Assistant, such as `fan.`; expect
that they see nothing. For `other` you may leave out `state` if it is nobody's business.

## 7. Commands

A `platform.Command` is one action on one device. The core has decided it already: the mandate
allows it, a person approved it if that was needed. You do four things: check the time, check the
device, translate, send once.

```go
func (a *Adapter) Execute(ctx context.Context, c platform.Command) platform.Result {
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
	if ctx.Err() != nil {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "its time was over"}
	}
	a.mu.Lock()
	l, known := a.line, a.known
	a.mu.Unlock()
	if l == nil || known == nil {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "no connection, or its devices are not read yet"}
	}
	d, ok := known[c.Target.ID]
	if !ok || d.serial != c.Target.Identity || categoryOf(d) != c.Target.Category {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: "not the device the command is for"}
	}
	level, ok := levelOf(d, c)
	if !ok {
		return platform.Result{Outcome: platform.OutcomeRefusedByAdapter, Detail: "nothing the bus can do"}
	}
	return resultOf(l.Write(ctx, d.address, level))
}
```

### At most once

A command is sent **once or not at all**. Never send it again: not after an error, not on the next
connection, not "to be sure". A garage door that gets the same command twice may close on a car.
The core does not send it again either, whatever you answer.

Check that your platform's client library does not repeat or queue commands by itself. Many do.
Switch that off.

### The deadline

After `Deadline`, or after the context ended, nothing is sent. The same holds for a command that
waits in a queue of yours. The core waits only a moment longer than the deadline, and after that it
takes only answers that say "not sent". An "it is done" that comes too late counts as unknown.

### The outcomes

Say what you **know**, not what you hope:

| Outcome | When to use it | May it have been sent? |
|---|---|---|
| `platform.OutcomeDone` | You sent it, and the platform accepted it and said so. It does not promise that the lamp is on | Yes |
| `platform.OutcomeNotSent` | You are certain that nothing left your process: no connection, or the time was over before you began to write | No |
| `platform.OutcomeRefusedByAdapter` | You refuse it yourself and sent nothing: an unknown device, another identity or category, an action or a parameter you cannot translate exactly | No |
| `platform.OutcomeRefusedByPlatform` | You sent it, and the platform said no: an error, a device out of reach, a missing right | Yes |
| `platform.OutcomeUnknown` | Everything else: no answer in time, the connection lost while you waited, an error while writing, an answer you do not understand | Yes |

**If in doubt, it is unknown.** A wrong "not sent" is the worst answer. People read "not executed"
in the audit log, while the door is open. Here the order matters: the certain cases have a
name, and what is left is unknown.

```go
func resultOf(err error) platform.Result {
	switch {
	case err == nil:
		return platform.Result{Outcome: platform.OutcomeDone}
	case errors.Is(err, errNotSent):
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: err.Error()}
	case errors.Is(err, errRefused):
		return platform.Result{Outcome: platform.OutcomeRefusedByPlatform, Detail: err.Error()}
	}
	return platform.Result{Outcome: platform.OutcomeUnknown, Detail: err.Error()}
}
```

If your platform confirms nothing (some buses do not), you cannot say "done". The honest answer is
unknown.

`Detail` is for the log only. Agents and people never see it.

### Refuse, never repair

Parameters come with the names and units of the vocabulary, as whole numbers. Translate them
exactly or refuse. Do not turn an unknown mode into a similar one, do not cut 120 % to 100 %, and do
not ignore a parameter you do not know: somebody approved exactly this command.

`Params` belong to the core. Do not write to them, and do not keep them after `Execute` returned.
Commands for different devices can come at the same time.

## 8. The household

`platform.Home` holds the facts of the household: time zone, language, country, units and version.

```go
		h.Home(platform.Home{TimeZone: s.timeZone, Language: s.language, Version: s.version,
			Units: map[string]string{platform.UnitTemperature: "°C"}})
		h.Account(platform.Account{Subject: s.account})
```

- **The time zone** is required: a name such as `Europe/Berlin`. Without a valid one the core
  decides nothing. If the platform does not know it, make it a setting of your adapter. Do not take
  the zone of the machine: in a container that is often UTC, and "not after 22:00" is then wrong.
- **The unit of temperatures** (`platform.UnitTemperature`) is `°C` or `°F`. Without it, requests
  with a temperature do not work.
- Everything else may be empty.

`platform.CheckHome` tells you what the core would leave out. Send the household again when it
changes.

`platform.Account` is the account your adapter is logged in with. The core makes sure that it never
approves anything. An invalid one (`platform.ErrInvalidAccount`) is not taken, and then nothing is
decided.

## 9. People

`platform.Identity` has two lists:

- `Persons`: every **account** of the platform. `Admin` says who may administer the platform *now*;
  this is the only source of administrator rights in the gateway. `Active` says whether the account
  may sign in, and only an active one can be an administrator. `System` marks accounts of services.
- `HouseholdPersons`: the **people** of the home who can be asked for an approval, each with the
  account they sign in with and references to their devices.

```go
// users asks the bus for its accounts. It never answers from memory: who was an
// administrator a while ago may be none now.
func (a *Adapter) users(ctx context.Context) ([]user, error) {
	a.mu.Lock()
	l := a.line
	a.mu.Unlock()
	if l == nil {
		return nil, errAway
	}
	return l.Users(ctx)
}
```

**If you cannot ask, return an error, never an old or a shorter list.** With an error the core
counts nobody as an administrator, and that is safe. The core keeps a good answer for a short time
by itself.

A subject (the ID of an account) has a fixed form, see `platform.ValidSubject`. `platform.CheckPerson`
and `platform.CheckHouseholdPerson` check the whole entry; an entry with an invalid subject or
rights (`platform.ErrInvalidPerson`) is left out. If your platform has other IDs, map them to a
fixed form, one to one and always the same way.

### Sign-in

`Parts.SignIn` makes a `platform.SignIn` for a path the browser comes back to. It works like OAuth:
`SignInURL` is the platform's login page, `Complete` turns the code that comes back into a person.
It says only **who** signed in. Rights always come from `Persons`. Keep no token of that person, and
end the platform's session if it opened one.

If your platform has no login page, you have to bring one. The
[house for tests](../platform/fake/house) has a small one you can look at.

### Frontend

If the platform can show the gateway's UI inside its own interface, and passes on who is logged in,
`platform.Frontend` names that person for a request. Return a name only if the request has exactly
one. Which address such requests may come from is checked by the gateway's configuration, not by you.

## 10. Messages, channels and the board

A `platform.Notifier` brings a `platform.Message` to one device of one person, usually a phone. The
message can have choices, such as "Allow" and "Deny".

- A `platform.Channel` names the device: your adapter's name, the kind `platform.ChannelPush`, and
  an `Address` only you understand.
- `Binding` is the lasting identity of the phone behind the address. **Check it before every
  message.** A phone can be sold and its address can go to another one. If the address no longer
  reaches the bound device, send nothing and return an error that wraps
  `platform.ErrUnreachableChannel`. If you cannot check at the moment, for example without a
  connection, use `platform.ErrUncheckedChannel`, which wraps it too.
- `Send` returns when the platform took the message. A message with the same `Key` replaces the one
  before, and `Clear` removes it. Clearing what is gone is no error.
- Ask for the phone to be **unlocked** before a choice counts, if the platform can do that. Whoever
  holds a locked phone must not be able to open the door.
- Refuse what does not pass `platform.CheckChannel` and `platform.CheckMessage`
  (`platform.ErrInvalidChannel`, `platform.ErrInvalidMessage`), and a channel of another adapter.

**Answers** go to the core with `Host.Answered` (`platform.Answer`): your adapter's name, the
account whose device answered, and the ID of the choice exactly as it came back. Do not interpret
it: the core knows which answers it waits for, and from whom. If the platform does not say who
answered, leave `User` empty. If a person removes a message without an answer, report it with
`Host.Dismissed` (`platform.Dismissal`). Both may be called from the goroutine that reads.

If answers do not arrive on a connection, for example because the platform refused the events, say
so with `NoAnswers` in the first status.

**Channels** (`platform.ChannelDirectory`): `Channels` lists the devices people can choose, `Resolve`
says what is behind stored channels now (`platform.ChannelStatus`), and `CheckChannel` checks the
form of an address. Use `platform.ChannelUnknown` if you could not look: it changes nothing, while
`platform.ChannelMissing` says that the device is gone. Call `Host.ChannelsChanged` when something
may have changed.

**The board** (`platform.Board`) shows a hint to everybody in the platform's own interface, for
example "a request waits". It has no choices: refuse a message that has some. `Leftovers` lists
the hints of requests that are still shown, so that the core can remove them after a crash.

## 11. Errors

Return errors of your own, with a text that helps in a log. Only these have a meaning of their own;
wrap them with `%w`:

| Error | Who returns it | Meaning |
|---|---|---|
| `platform.ErrCredentialsRefused` | `Run` | The platform refuses the gateway for good; the gateway ends |
| `platform.ErrUnreachableChannel` | `Notifier` | The channel does not reach its device now; nothing was sent |
| `platform.ErrUncheckedChannel` | `Notifier` | The same, but the device could not be checked |
| `platform.ErrInvalidChannel` | `CheckChannel`, `Notifier` | No channel of this adapter. People see the rest of the text, so say what you expect |
| `platform.ErrInvalidMessage` | `Notifier`, `Board` | A message the contract does not allow |

The others come from the checks of the package: those of the directory in
[section 4](#4-the-directory-and-identity), `platform.ErrInvalidPerson`, `platform.ErrInvalidAccount`,
`platform.ErrInvalidCommand` (`platform.CheckCommand`) and `platform.ErrIncompleteAdapter`
(`platform.CheckAdapter`: no valid name, no `Executor` or no `Identity`).

Never hide an error. An empty list means "there is none", and the core believes it.

## 12. Time limits

- A method with a context must return when the context ends, also if the platform says nothing. The
  core goes on without you about **one second** later.
- A call that has not returned then is left behind. With **32** of them, the core makes no new calls
  until some return: commands then count as not sent. Only the removal of messages has a small
  reserve. So one call that hangs for ever each time will stop your adapter.
- These must answer **at once**, without asking the platform, because the core waits for them without
  a limit: `Parts.SignIn`, `Parts.Page`, `SignIn.SignInURL`, `ChannelDirectory.CheckChannel` and
  `Frontend.RequestUser`.
- What you ask on your own, outside a call of the core, needs a limit of your own:

```go
	reading, cancel := context.WithTimeout(ctx, readTime)
	defer cancel()
	s, err := l.Setup(reading)
```

All parts are used from many goroutines at once, also before `Run` and after it returned.

## 13. What the core checks again

The core does not trust an adapter more than it has to. It checks the form of everything you report
and leaves out what is wrong. It takes an answer only from a person it asked, and only for a choice
it waits for. It cleans and cuts your texts before it logs them. What comes after a lost connection,
or after the end of `Run`, is ignored.

Some things it **cannot** check. Here it relies on you alone:

- that the identity changes when the device changes,
- that the category is right, and that every area is there,
- that the directory is complete and `Started` is true,
- that a command does on the platform what it says,
- that "not sent" is true,
- that `Admin` is true, and that an answer comes from the account you name.

## 14. Limits, secrets and the log

The limits for texts and lists are constants of the package. Use the names, not the numbers. The
ones you meet first:

| Constants | For |
|---|---|
| `platform.MaxIDLength`, `platform.MaxAreaLength` | IDs: printable ASCII without spaces |
| `platform.MaxNameBytes` | Names of devices, areas and people |
| `platform.MaxResources`, `platform.MaxAreas`, `platform.MaxResourceAreas` | The size of a directory |
| `platform.MaxReadings`, `platform.MaxTextBytes`, `platform.MaxUnitBytes` | States |
| `platform.MaxSubjectLength`, `platform.MaxPersonDevices` | People |
| `platform.MaxAddressLength` | Channels |

If an ID of your platform does not fit, map it in a fixed way. Do not just cut it: two devices could
then get the same ID.

Keep passwords and tokens in a `platform.Secret`. It prints as `[redacted]` in logs, errors and JSON.
There is one gap: `fmt` shows it if you print a struct that holds it in an unexported field, so
never print your adapter as a whole. Write `string(secret)` only where you hand it to the platform:

```go
	l, err := a.bus.Dial(run, string(a.password))
```

**What you log yourself is your own duty.** The core cleans only what passes through it. So log no
tokens, no whole messages of the platform, and no addresses with a password in them. Names of
devices come from other people: pass them to `log/slog` as attributes, and do not build lines from
them.

## 15. Panics

A panic in a call of the core into your parts ends only that call. It counts as an error, and a
command counts as unknown. The stack is in the log.

A panic in these places **ends the whole gateway**, and nobody can catch it for you:

- in `Run`, `Name` or `Parts`,
- in a goroutine you started,
- in a method of an error you returned (`Is`, `As`, `Unwrap`).

So check what the platform sends before you use it. A message that is not as expected is an error,
not a reason to crash.

## 16. Testing

[`platform/adaptertest`](../platform/adaptertest) checks an adapter against the contract. You give it
your adapter, a stand-in for your platform, and hooks that make something happen there. This is all
the example needs:

```go
	return adaptertest.Platform{
		Adapter:    New(b, password, slog.New(slog.DiscardHandler)),
		Disconnect: func() { b.setAway(true) },
		Reconnect:  func() { b.setAway(false) },
		ChangeDirectory: func() {
			changes++
			b.change(setupChanged, func() { b.find(Thermo).name = fmt.Sprintf("Thermometer %d", changes) })
		},
		ChangeState: func() { reachable = !reachable; b.SetReachable(Lamp, reachable) },
		Command: platform.Command{Target: platform.Target{ID: Lamp, Identity: LampSerial, Category: "light"}, Action: "set",
			Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}},
		Commands:     b.written,
		HoldCommands: func() func() { return b.hold(&b.quiet) },
		Silent:       func() func() { return b.hold(&b.silent) },
	}
```

Run it with the race detector. One check works only with it:

```bash
go test -race ./...
```

Checks of parts you do not offer are skipped, and the output says so (`go test -v`). Read the list
of skipped checks once: a missing hook can also be a mistake. If you offer a part, the hooks for it
are required.

Write the stand-in like your platform really is, with its errors and its slow answers. If it is
kinder than the platform, the test proves nothing.

`adaptertest` cannot see everything. Test yourself:

- that the directory is complete, with the right categories and areas,
- that it is sent again before `platform.MaxDirectoryAge`,
- that the household and the account are read again on each connection,
- that states and commands mean on the platform what they mean in the vocabulary, in both
  directions,
- that an address used again gets another identity.

[`example_test.go`](../platform/example/example_test.go) does it with the package `testing/synctest`,
where hours pass in no time.

Then break your adapter on purpose, for example leave out `Started`, and see that a test fails.

## 17. Check list

- [ ] The name is fixed and equals the sign-in source.
- [ ] The first status comes after the events are confirmed and before anything is read.
- [ ] The directory is not reported from the goroutine that reads, and not with a lock held.
- [ ] `Started` is the time before the first question, and `Rev` is taken before it too.
- [ ] Every change raises `Rev`; lost events are counted in `Missed`.
- [ ] The whole directory is sent again well before `platform.MaxDirectoryAge`.
- [ ] `NeedFull` leads to a whole snapshot, after a pause.
- [ ] The identity changes exactly when the device may be another one.
- [ ] An unknown kind of device is `other`; no category is guessed.
- [ ] Every device has all its areas, up to the floor.
- [ ] A device out of reach has `Available: false` and an unknown `state`.
- [ ] A command is sent at most once, and your client library does not repeat it.
- [ ] Nothing is sent after the deadline, without a connection, or for another identity.
- [ ] Every doubt is `platform.OutcomeUnknown`.
- [ ] Lists of people are never old or incomplete; an error is an error.
- [ ] Every call returns when its context ends.
- [ ] No goroutine of yours can panic on a strange message.
- [ ] Secrets are in `platform.Secret`, and your own log lines contain none.
- [ ] `go test -race` with `adaptertest` is green, and you know every skipped check.
