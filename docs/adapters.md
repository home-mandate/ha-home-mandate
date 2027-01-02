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
as `turn_on`, brightness in percent ([the whole list](#categories-actions-and-words)). Your adapter
translates. No name or number of your platform's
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

- **Name** never changes: the gateway stores people and their phones under it. It has letters, digits,
  `_` and `-` only, at most 64 (`platform.ValidAdapterName`), so `knx-tp`, not `knx.tp`. With another
  one the gateway does not start.
- **Parts** are the interfaces the core calls. `platform.Executor` (commands) and
  `platform.Identity` (people) are required. Everything else may be missing (nil), and the core
  then does without:

| Part of `platform.Parts` | For | Without it |
|---|---|---|
| `Executor` | Commands ([section 7](#7-commands)) | The gateway does not start |
| `Identity` | People ([section 9](#9-people)) | The gateway does not start |
| `SignIn` | Signing in with the platform's own login | People cannot sign in to the gateway in a browser, so no agent can be admitted over OAuth. For a real adapter this part is as good as required. The example has none, so it admits no agent |
| `Notifier` | Messages on people's phones ([section 10](#10-messages-channels-and-the-board)) | Approvers answer in the gateway's UI only, and **only administrators can do that**. Nobody else can ever approve |
| `Channels` | The list of phones a person can choose | No phone can be chosen |
| `Board` | A hint in the platform's own interface | The hint is in the gateway's UI only |
| `Frontend` | The gateway's UI inside the platform's interface | The UI has its own address only |
| `Page` | Links to the UI inside the platform's interface | No such links |
| `Operations` | The platform's operations you use, shown to people | Nothing is shown |

The gateway logs once at its start which parts are missing. The texts people read in the UI and in
messages still name Home Assistant, whatever the platform. We know; an adapter cannot change them.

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

### Build and run a gateway with it

The package [`server`](../server) is the gateway. Your program makes the adapter and hands it over.
This is the whole gateway on the example, with its commands (`mandate`, `audit` …; `approver add` is
refused here, as the bus has no phones):

```go
func gateway(ctx context.Context, e server.Env, args []string) int {
	program := server.Program{Version: "0.1", Commit: "unknown"}
	return server.CommandLine{Env: e, Program: program, Adapter: example.Name,
		CheckChannel: func(platform.Channel) error { return errNoPhones },
		Serve: func(ctx context.Context) int {
			cfg, err := server.LoadConfig(e, nil) // HM_DATA_DIR, HM_PUBLIC_URL, HM_TLS_CERT, …
			if err != nil {
				return server.StartFailed(e.Stderr, "read the configuration", err)
			}
			cfg.Mode = "container"
			password, err := server.ReadSecret(e, "BUS_PASSWORD") // or BUS_PASSWORD_FILE
			if err != nil {
				return server.StartFailed(e.Stderr, "read the password", err)
			}
			a := example.New(example.NewBus("open-the-bus"), password, slog.New(slog.NewJSONHandler(e.Stderr, nil)))
			return server.New(cfg, a, program, e.Stderr).Run(ctx)
		}}.Run(ctx, args)
}
```

Call it from `main` with `server.ProcessEnv()`, `os.Args[1:]` and a context that ends on a signal.
Three things decide what works then:

- **`HM_PUBLIC_URL`** is the address agents and browsers use. Without it OAuth is off:
  no agent is admitted, and nobody signs in there.
- **The UI** is served there if you have a `SignIn`, the address is https, and the gateway has a
  certificate or a reverse proxy. The settings are those of the
  [container installation](install-container.md).
- **With a `Frontend`** set `UIAddr`, where the UI listens for the platform, and `UIProxy`, the one
  address the platform's requests come from.

`server` moves together with the contract; expect other import paths.

## 3. A connection, step by step

Every connection has the same course:

1. **Connect and log in.** Ask for the platform's events, and wait until it confirms that they come.
2. **Report the status** with `Connected: true` (`platform.Status`). It means: from now on I hear
   every change. So send it after the events are confirmed, and before you read anything.
3. **Report the household** (`platform.Home`) and **the gateway's own account**
   (`platform.Account`), and **read and report the directory** (`platform.Snapshot`), in any order.
4. **Report what changes**, as long as the connection lasts.
5. **When it is lost**, report a status with `Connected: false` at once. Until then the core goes on
   deciding on what it has.

The core decides nothing before it has all three of step 3: the time zone (mandates have times of
day), the account (it must never approve) and the directory. All three belong to their connection.
Read them again on the next one; never send what you read before.

### Two goroutines

`Host.Directory` and `Host.Changed` may call your parts before they return. For example, after many
renames the core sends a message to every approver, through your `Notifier` and `Channels`. If you call
`Host.Directory` from the goroutine that reads the platform's messages, the answer to that question is
never read, and both sides wait until the time is over.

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
	// From here on the other goroutine starts no report; one it is just about to make may still
	// arrive, and the core decides nothing on it. The core hears of the loss at once, also
	// while it still takes the last one. Only the next connection waits for its end.
	a.disconnected()
	cancel()
	if run.Err() == nil {
		a.status(h, false)
	}
	<-telling
	return err
```

The order matters. `Host.Directory` can take a while, and if you wait for it first, the core goes on
deciding for that time. And start no report after the loss: each one asks first. One that passed this
question just before may still arrive after the status. That does no harm: the core ignores the
household and the account then, and decides nothing on the directory. But it has to have returned
before you report the next connection, or the core takes it for news of that one: so the example
waits for `telling` at the end.

```go
// send makes one report of what was read on l, unless that connection is lost by now. The
// lock is free again before the core is called: it may ask the adapter meanwhile.
func (a *Adapter) send(l *line, report func()) bool {
	a.mu.Lock()
	still := a.line == l
	a.mu.Unlock()
	if still {
		report()
	}
	return still
}
```

While there is no connection, every call of a part returns an error at once, and a command is not
sent. Do not wait for the next connection, and do not answer from memory.

**A connection can die without a word**: a cable is pulled, and nothing tells you. Then you hear no
events, and the core decides on an old picture. So ask for a sign of life every few seconds, or set a
read timeout, and end the connection if none comes. The example has no such thing: it notices only at
its next question.

If events can get lost without a lost connection (a queue that is full, a message you cannot read),
treat it like a lost connection, or count it in `Missed`. Never go on as if nothing happened.
**Such a loss needs a number of its own**, also if only states were lost: raise your counter first
([section 5](#5-revisions)), report a status with the new number in `Behind` and `Missed`, read
everything again, and send it as a snapshot with that `Rev`. A `Missed` that the core already has a
directory for changes nothing: it goes on deciding on the old states.

## 4. The directory and identity

The directory is a `platform.Snapshot`: every area and every device (`platform.Resource`), with
their states. Only a snapshot tells the core that a device it does not list is gone.

```go
	for _, d := range s.devices {
		r := platform.Resource{ID: idOf(d), Identity: d.serial, Name: d.name, Category: categoryOf(d)}
		// The room and every area above it, however wrong the bus is: areas that lie in each
		// other have no end, and the core refuses them.
		for place := d.place; place != "" && len(r.Areas) <= len(s.places); place = above[place] {
			r.Areas = append(r.Areas, place)
		}
		out.Resources = append(out.Resources, r)
		out.States = append(out.States, stateOf(d))
	}
```

- **ID** is the name mandates use. It stays the same as long as the platform keeps the device, and
  it is **never given to another device** ([below](#id-and-identity-the-most-important-fields)).
- **Name** is what people call it.
- **Category** is one of [the list below](#categories-actions-and-words). If you do not know what a
  device is, say `other`. Never guess: a door opener reported as `light` gets the rules for lights.
- **Areas** are the room **and every area above it**, such as the floor. If you leave out the
  floor, no rule for the floor applies to the device, and that includes a rule that denies.

### ID and identity: the most important fields

**A rule that names a device names its ID.** The core decides by the ID, the category, the areas and
the mark "critical", which hangs on the ID too. It does not look at the identity. Somebody allowed an
agent to switch `1/1/1`, a lamp. Later the address is given to another device of category `light`, or
of any category if the rule names only the ID. Then the agent may switch that one, and nobody was
asked. **A new identity does not help against that.**

So never give the ID of one device to another. If your platform can use an address again (a group
address, a topic, a name), do not use the address as the ID. Make the ID from something that belongs
to the device, and keep the address for yourself:

```go
// idOf is the ID of d in the directory. Rules name it, and they hold for whatever device has
// it. So it is made from the serial number, which no other device ever gets, and not from the
// address, which the bus gives to another one.
func idOf(d device) string { return d.serial }
```

If the platform has nothing of that kind, keep a table of your own: a new random ID for each entry,
and another one if the entry may be another device. Write it to disk **before** you report an ID, and
have it in the backup: if the table is lost, all devices get new IDs, and no rule that names a device
applies any more, also none that denies. If you can do neither, say so to your users: they
have to look at their mandates whenever they use an address again.

**`Identity` answers another question: is this still the device it was?** It changes **exactly** when
the device may be another one.

| What the core sees | What it does |
|---|---|
| Same ID, same identity | It is the same device |
| Another ID, same identity | The device was renamed. Rules for the old ID keep applying to it until a person decides what they should mean |
| Same ID, another identity | It is a new device: its old state is dropped, and the core refuses open requests and commands for the old one. **Rules for the ID apply to the new one** |
| No identity (`""`) | The ID is the identity: a new ID is a new device |

Use a serial number, a registry ID, a UUID. Not the name, and not the address. If there is nothing
lasting, leave it empty. Do not invent one, for example from the name and the room: it changes when it
should not and stays when it should change.

More than 50 renames in an hour look like a broken platform: the gateway then sends a message to every
approver. So do not let identities jump from ID to ID.

The core compares the identity right before it calls you. What changes after that, only you can see, so
compare it again ([section 7](#7-commands)). And if you send the command to an address, the device can
change even after your check. So after an event about the directory, send no command until you have read
the directory again; the example answers "not sent" in that time. If the platform can check the identity
itself, send it along with the command, as the example does.

### Categories, actions and words

These are the categories the gateway serves, the actions your adapter can get for them, and the words
of the reading `state` ([section 6](#6-states)):

| Category | For | Actions | Words of `state` |
|---|---|---|---|
| `light` | Lamps | `turn_on`, `turn_off`, `set` | `on`, `off` |
| `switch` | Sockets and everything else that is only on or off | `turn_on`, `turn_off` | `on`, `off` |
| `climate` | Heating, air conditioning | `set_temperature`, `set_mode` | `off`, `heat`, `cool`, `heat_cool`, `auto`, `dry`, `fan_only` |
| `cover` | Blinds, shutters, awnings, curtains | `open`, `close`, `stop`, `set_position` | `open`, `opening`, `closed`, `closing`, `stopped` |
| `gate` | **Garage doors, gates and motor doors: everything that lets somebody in.** Never `cover` | `open`, `close` | `open`, `opening`, `closed`, `closing`, `stopped` |
| `lock` | Door locks; `open` pulls the latch | `lock`, `unlock`, `open` | `locked`, `unlocked`, `locking`, `unlocking`, `jammed`, `open`, `opening` |
| `alarm` | Alarm systems | `arm`, `disarm` | `disarmed`, `armed_home`, `armed_away`, `armed_night`, `armed_vacation`, `armed_custom_bypass`, `arming`, `disarming`, `pending`, `triggered` |
| `media` | Speakers, televisions | `turn_on`, `turn_off`, `play`, `pause`, `set_volume` | `off`, `on`, `idle`, `standby`, `playing`, `paused`, `buffering` |
| `scene` | Scenes | `activate` | free |
| `script` | Scripts | `run` | free |
| `sensor` | Everything that only measures | none | free: the measured value as a text |
| `camera` | Cameras | none | free |
| `other` | Everything else | none | free |

`read` is an action of every category, but never a command: the core answers it from the states you
report. An agent may also ask for `snapshot` of a `camera` and `set` of `other`; the core refuses both
and never sends them.

- **Not served yet:** `fan`, `valve`, `vacuum`, `siren`, `number`, `select`. They are in the
  specification, so the directory takes them, but every command for them is refused and agents see no
  state. Report such a device as `other`, or as `switch` if on and off is all it does and that is
  harmless.
- To open a `gate`, to unlock or open a `lock`, to disarm an `alarm`, to activate a `scene` and to run
  a `script` are critical actions in the specification, with stricter rules. To open a `cover` is not.
  That is why the category must be right.

The parameters of these actions are in [section 7](#parameters).

### What makes a directory invalid

The core uses the function `platform.Check`, and you can use it too, for example in your tests. It
needs a `platform.Vocabulary`: a small type of yours that knows the categories and actions of the
table above ([section 16](#16-testing)). One bad device is left out,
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
you hear of and with every loss, and it never goes down.

- `Rev` in a snapshot: this contains every change up to number `Rev`.
- `Behind` in a status: I have heard of change number `Behind`. The core decides nothing until a
  directory with at least this `Rev` comes.
- `Missed` in a status: I may have missed changes up to this number. The core decides nothing until a
  directory with at least this `Rev` comes, whatever `Behind` says, and it never forgets a loss. The
  difference: while you are only *behind*, agents may still read for a short time, but not if
  something was *missed*.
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

**The first directory of a connection is always a snapshot.** Until one came that you began to read on
this connection, the core refuses every update and answers `NeedFull`: the states it still has are
from before the loss. The same holds after you raised `Missed`: the next directory is a snapshot.

After that you can send what changed, as a `platform.Update` with `Host.Changed`. It goes from one
revision to the next: `From` must be the `Rev` the core has, and `To` must be higher.
A device that is new in an update, or comes with another identity or category, has no state after it:
send one with `Host.States`. Updates are worth it only for a large home with many changes. The example
always sends a snapshot. A new state is not a change of the directory: it needs no new `Rev`.

## 6. States

A state (`platform.State`) is always whole: it replaces the one before. Send the first ones in the
snapshot and later ones with `Host.States`. A device without a state is no device for an agent: a
request for it is denied. If a state goes away, name the device in `Gone` of
`platform.StateUpdate`. `Host.States` can answer `NeedFull` as well.

```go
	case d.kind == dimmer:
		st.Readings["state"] = text(map[bool]string{true: "on", false: "off"}[d.level > 0])
		st.Readings["brightness"] = platform.Reading{Quality: platform.QualityReported, Unit: "%",
			Value: platform.Value{Kind: platform.KindNumber, Number: float64(d.level) * 100 / fullLevel}}
```

- **Readings** have fixed names for each category. `platform.ReadingKind` knows them; the list is in
  [`state.go`](../platform/state.go). Every category has `state` and `class` (what kind of device it
  is). A name the gateway does not know is left out.
- **The words of `state` are fixed too**, see [the table](#categories-actions-and-words) or
  `platform.KnownStates`. Translate your platform's words. Another word is not refused, but something
  is lost without a message: the gateway writes down the state when it asks a person, and looks again
  before it sends the command. Two agents ask to open the gate, and two people press "Allow": with
  `open` the second command is not sent, as the gate is open. With `offen` that check is off, and the
  second command goes out. On a gate with one button that closes it again. Of a `climate` device, agents
  see such a word only if it is a mode of `set_mode`, such as `sleep`; otherwise they see no state.
- **Report new states at once.** That check only knows what you reported by then: if `opening` comes
  after the second command, the second command goes out. If your platform is slow with its states,
  remember the command yourself, and refuse a second `open` or `close` while the first still moves.
  Never refuse `stop` for that.
- **`position` is how far open** a cover or gate is, in readings and in commands: 100 is open. KNX
  counts how far it is closed, so turn it round.
- **Numbers** are in the units of the vocabulary: brightness in percent, not 0 to 255. Do not round
  them. **Temperatures in states are in degrees**, in the unit of the household, and `Unit` says which
  (in commands [they are not](#parameters)).
- **Quality** says how sure the value is: `platform.QualityReported` (the device said it),
  `platform.QualityAssumed` (the platform believes it, for example after its own command) or
  `platform.QualityUnknown` (nobody knows; then there is no value).
- **Caps** say what this device can do, so that no person is asked about something it cannot do. They
  are no permission. `nil` means: I do not know. Not nil means: only these actions, so list `read` too.
  The core looks at `Modes` of these actions and not at `Params` yet:

| Action | `Modes` |
|---|---|
| `light`, `set` | The color modes: one of `brightness`, `color_temp`, `hs`, `xy`, `rgb`, `rgbw`, `rgbww`, `white` for the brightness, `color_temp` for the color temperature |
| `climate`, `set_mode` | The modes it takes |
| `climate`, `set_temperature` | `setpoint` for one temperature, `setpoint_range` for a lower and an upper one |
| `alarm`, `arm` | The modes it takes |

Without `Modes` an action takes everything. So if a light has no color temperature, say so, or people
are asked about it and your adapter then refuses:

```go
		st.Caps["turn_on"], st.Caps["turn_off"] = platform.ActionCap{}, platform.ActionCap{}
		st.Caps["set"] = platform.ActionCap{Modes: []string{"brightness"}} // and no color
```

If a device cannot do `set` at all, leave it out.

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
  the answer is `platform.OutcomeRefusedByPlatform`. One exception: if a person was asked while the
  device was in reach and approves when it no longer is, the state has changed. Most actions are then
  not sent.

### What agents do not see

Agents get `state` and a few of the other readings, not everything you report. **So never report where
a person is, a code, or a text somebody wrote** as the `state` of anything. A text that is long, or
that looks like an address or a key, is left out, but that is only a net below you.

Of devices of category `other` they see the state only if the ID begins with one of a few names from
Home Assistant, such as `fan.`; expect that they see nothing. For `other` you may leave out `state` if
it is nobody's business.

## 7. Commands

A `platform.Command` is one action on one device. The core has decided it already: the mandate
allows it, a person approved it if that was needed. You do four things: check the device, translate,
check the time, send once.

```go
func (a *Adapter) Execute(ctx context.Context, c platform.Command) platform.Result {
	ctx, cancel := context.WithDeadline(ctx, c.Deadline)
	defer cancel()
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
	if ctx.Err() != nil || !time.Now().Before(c.Deadline) {
		return platform.Result{Outcome: platform.OutcomeNotSent, Detail: "its time was over"}
	}
	return resultOf(l.Write(ctx, d, level))
}
```

Here the ID is made from the serial number, and the identity is that number too. Compare the identity
all the same. The core did it just before, but the device can have changed since, and only you can see
that. An **empty** `Target.Identity` means that the core knew none: if you know one now, refuse too.

### At most once

A command is sent **once or not at all**. Never send it again: not after an error, not on the next
connection, not "to be sure". A garage door that gets the same command twice may close on a car.
The core does not send it again either, whatever you answer.

Check that your platform's client library does not repeat or queue commands by itself. Many do.
Switch that off.

### The deadline

After `Deadline`, or after the context ended, nothing is sent. So check the time last, right before you
send, and again after every wait, such as a queue of yours. Look at the clock too: the context of a
busy machine can end late.

The core waits a quarter of a second longer than the deadline. In that time it takes only answers that
say that nothing was sent. An "it is done" that comes too late counts as unknown, and so does no answer.

### The outcomes

Say what you **know**, not what you hope:

| Outcome | When to use it | May it have been sent? |
|---|---|---|
| `platform.OutcomeDone` | You sent it, and the platform accepted it and said so. It does not promise that the lamp is on | Yes |
| `platform.OutcomeNotSent` | You are certain that nothing left your process: no connection, or the time was over before you began to write | No |
| `platform.OutcomeRefusedByAdapter` | You refuse it yourself and sent nothing: an unknown device, another identity or category, an action or a parameter you cannot translate exactly | No |
| `platform.OutcomeRefusedByPlatform` | You sent it, and the platform answered that it does not do it: a device out of reach, a missing right. No answer is not a refusal | Yes |
| `platform.OutcomeUnknown` | Everything else: no answer in time, the connection lost while you waited, an error while writing, an answer you do not understand | Yes |

**If in doubt, it is unknown.** A wrong "not sent" is the worst answer. People read "not executed" in
the audit log, while the door is open. The core also frees the key the agent sent with its request, so
the same request acts a second time when the agent repeats it; after "unknown" it does not. Here the
order matters: the certain cases have a name, and what is left is unknown.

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

**What counts as a confirmation?** An answer of the platform to this command: it took it, or passed it
on. That the lamp is on need not be known. On a bus it is enough that the interface reports that the
message was sent and acknowledged there. That your own write to a socket worked is not enough.

If your platform confirms nothing at all, you cannot say "done", and every command ends as unknown:
agents get the error `outcome_unknown` each time, and the checks of `adaptertest` that want
`platform.OutcomeDone` fail. Look for a confirmation first, for example a report of the new state that
only this command can have caused.

`Detail` is for the log only. Agents and people never see it.

### Parameters

Parameters come with the names and units of the vocabulary, already checked against these ranges.
Every number is a whole number:

| Action | Parameter | Values | Unit |
|---|---|---|---|
| `light`, `set` | `brightness` | 0 to 100 | percent |
| `light`, `set` | `color_temp_kelvin` | 1000 to 12000 | kelvin |
| `climate`, `set_temperature` | `temperature`, `temperature_low`, `temperature_high` | -5000 to 10000 | **hundredths** of a degree Celsius |
| `climate`, `set_temperature` | `temperature_f`, `temperature_low_f`, `temperature_high_f` | -5800 to 21200 | **hundredths** of a degree Fahrenheit |
| `climate`, `set_mode` | `mode` | `off`, `auto`, `cool`, `heat`, `emergency_heat`, `precooling`, `fan_only`, `dry`, `sleep` | |
| `cover`, `set_position` | `position` | 0 to 100 | percent open |
| `alarm`, `arm` | `mode` | `home`, `away`, `night`, `vacation`, `custom_bypass` | |
| `media`, `set_volume` | `volume` | 0 to 100 | percent |

**A temperature of 2150 is 21.5 °C.** In states temperatures are degrees, in commands hundredths of a
degree. Mix them up, and you heat to 2150 degrees or to 0.215.

- `light` `set` has one of its parameters or both.
- `set_temperature` has one temperature, or a low and a high one. The names with `_f` come in a
  household that uses Fahrenheit (`platform.UnitTemperature` in [section 8](#8-the-household)), the
  others in one that uses Celsius.
- No other action has parameters.

### Refuse, never repair

Translate a command exactly or refuse it. Do not turn an unknown mode into a similar one, do not cut
120 % to 100 %, and do not ignore a parameter you do not know: somebody approved exactly this command.
Steps of your platform are no problem: the bus of the example has 256 levels, and it takes the nearest
one, which reads back as the same percent.

`Params` belong to the core. Do not write to them, and do not keep them after `Execute` returned.
Commands for different devices can come at the same time.

## 8. The household

`platform.Home` holds the facts of the household: time zone, language, country, units and version.

```go
		a.send(l, func() {
			h.Home(platform.Home{TimeZone: s.timeZone, Language: s.language, Version: s.version,
				Units: map[string]string{platform.UnitTemperature: "°C"}})
		})
		a.send(l, func() { h.Account(platform.Account{Subject: s.account}) })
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
- `HouseholdPersons`: the **people** of the home who can be approvers, each with the account they sign
  in with and references to their devices. That account must be in `Persons`, `Active` and not
  `System`; the core leaves out everybody else.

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

### A platform without accounts

Some platforms know no people, KNX for example. The gateway still needs somebody who administers it and
somebody who approves. So your adapter has to bring them:

- a list of people in its own settings, with who is an administrator. `Persons` returns it, and it is
  the only source of administrators,
- a login for them (next section),
- these people in `HouseholdPersons` too, else nobody can be an approver,
- an account for `platform.Account` that is none of these people, such as `gateway`. List it in
  `Persons` too, with `System: true`.

Without a `Notifier`, approvers answer in the gateway's UI, and only administrators get in there. So on
such a platform **every approver has to be an administrator**.

### Sign-in

`Parts.SignIn` makes a `platform.SignIn` for a path the browser comes back to. It works like OAuth:
`SignInURL` is the platform's login page, `Complete` turns the code that comes back into a person.
It says only **who** signed in. Rights always come from `Persons`. Your duties:

- The callback is only a path. Put the gateway's public address before it. Your adapter needs that
  address as a setting; never take it from a request, or codes go to whoever wrote the request.
- The browser comes back to this address with two query parameters, each once: `code`, and `state`
  **unchanged**. The core checks it.
- A code works **once**, for a short time, and only for the callback it was made for.
- The subject is the same as in `Persons` for this person.
- Keep no token of that person, and end the platform's session if it opened one.

If your platform has no login page, you have to bring one. Then you run a small web server of your
own: with its own address, with TLS, with stored passwords that are hashed, and with a limit on tries.
The [house for tests](../platform/fake/house) has a small page that shows the steps, without any of
that protection.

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
it: the core knows which answers it waits for, and from whom. If a person removes a message without an
answer, report it with `Host.Dismissed` (`platform.Dismissal`). Both may be called from the goroutine
that reads.

- **`User` comes only from what the platform has authenticated**, never from the text or the data of
  the message: anybody could write a name there.
- An answer of somebody who was not asked ends the request as refused as well, and the core warns the
  approvers. So report only answers to messages of the gateway.
- If the platform does not say who answered, leave `User` empty. **Such an answer never approves.** It
  ends the request as refused, also if the person pressed "Allow". So a platform that can never say who
  answered should have no `Notifier`; administrators then answer in the gateway's UI.
- **Do not keep answers back.** An answer counts also while the core knows of no connection. One that
  waited in a queue of yours may be for something the person no longer wants.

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
(`platform.CheckAdapter`: no valid name, no `Executor` or no `Identity`). A valid name is one
`platform.ValidAdapterName` takes.

Never hide an error. An empty list means "there is none", and the core believes it.

## 12. Time limits

- A method with a context must return when the context ends, also if the platform says nothing. The
  core goes on without you about **one second** later, for a command a quarter of a second later.
- How long a call has, the context says. Today a command has 10 seconds, or less if its approval ends
  before; a question for people has 5, and the other calls have between 5 and 30.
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
it waits for. It cleans and cuts your texts before it logs them.

What comes **after a lost connection** is ignored only in part: the household and the account are. A
directory is taken, but nothing is decided on it before the next connection has brought its own.
Answers and dismissals count. After the end of `Run` everything is ignored.

Some things it **cannot** check. Here it relies on you alone:

- that no ID is ever given to another device, and that the identity changes when the device does,
- that the category is right, that every area is there, and that `state` has the words of the table,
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

What is outside the rules is left out, and sometimes that costs more than it seems:

- A text in a reading with a line break, a tab or another control character, or longer than
  `platform.MaxTextBytes`, is no reading. If it was `state`, agents see no state, and the check before a
  confirmed command is off.
- A device whose name is longer than `platform.MaxNameBytes` or not UTF-8 is left out as a whole. An
  area with such a name refuses the whole directory.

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

[`platform/adaptertest`](../platform/adaptertest) checks an adapter against the contract. It needs two
things from you, a `Vocabulary` and a function that makes a new adapter on a new stand-in for your
platform:

```go
func TestTheExampleKeepsTheContract(t *testing.T) {
	adaptertest.Run(t, adaptertest.Config{Vocabulary: known, New: newPlatform})
}
```

**The vocabulary** is not in the package `platform`, so write down the categories and actions your
adapter has, from [the table](#categories-actions-and-words), with `read` for each:

```go
// vocabulary are the categories and actions of the tests, a part of those the gateway knows.
type vocabulary map[string][]string

func (v vocabulary) Category(category string) bool { _, ok := v[category]; return ok }

func (v vocabulary) Action(category, action string) bool {
	for _, a := range v[category] {
		if a == action {
			return true
		}
	}
	return false
}
```

**The function** returns the adapter and hooks that make something happen on the platform:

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
		Command: platform.Command{Target: platform.Target{ID: Lamp, Identity: Lamp, Category: "light"}, Action: "set",
			Params: map[string]platform.Value{"brightness": {Kind: platform.KindNumber, Number: 40}}},
		Commands:     b.written,
		HoldCommands: func() func() { return b.hold(&b.quiet) },
		Silent:       func() func() { return b.hold(&b.silent) },
	}
```

`Command` needs at least one parameter, and its device must be in the directory. Behind the hooks the
stand-in must go away and come back, count the commands it got, and keep back its answers until it is
told otherwise. In the example these are `setAway`, `written` and `hold`, in
[`contract_test.go`](../platform/example/contract_test.go). Let `ChangeState` take a device out of reach
and back, else what you report then is not checked.

Run it with the race detector. One check works only with it:

```bash
go test -race ./...
```

Checks of parts you do not offer are skipped, and the output says so (`go test -v`). Read the list
of skipped checks once: a missing hook can also be a mistake. If you offer a part, the hooks for it
are required. Only `Silent` and `Dismiss` may be nil all the same, if the platform has nothing of the
kind; that is skipped too.

Write the stand-in like your platform really is, with its errors and its slow answers. If it is
kinder than the platform, the test proves nothing.

`adaptertest` cannot see everything. Test yourself:

- that the directory is complete, with the right categories and areas,
- that it is sent again before `platform.MaxDirectoryAge`,
- that the household and the account are read again on each connection, not sent from memory,
- that states and commands mean on the platform what they mean in the vocabulary, in both
  directions,
- that `state` has only words of `platform.KnownStates`,
- that an address used again gets another ID and another identity,
- that you notice a connection that died without a word.

[`example_test.go`](../platform/example/example_test.go) shows how to do most of it, with the package
`testing/synctest`, where hours pass in no time. That the household and the account come again on a new
connection, `adaptertest` checks; that they were *read* again, it cannot see.

Then break your adapter on purpose, for example leave out `Started`, and see that a test fails.

## 17. Check list

Connection and directory:

- [ ] The name is fixed and passes `platform.ValidAdapterName`.
- [ ] The first status comes after the events are confirmed and before anything is read.
- [ ] `Connected: false` comes at once after a loss, also while `Host.Directory` runs, and no report
      starts after it. The next connection is reported only when the reports of the old one returned.
- [ ] A connection that dies without a word is noticed.
- [ ] The household and the account are read again on every connection.
- [ ] The time zone is that of the house, not of the machine.
- [ ] The directory is not reported from the goroutine that reads, and not with a lock held.
- [ ] The first directory of every connection, and after a raised `Missed`, is a whole snapshot.
- [ ] `Directory`, `Changed` and `States` come one at a time and in order.
- [ ] `Started` is the time before the first question, and `Rev` is taken before it too.
- [ ] Every change raises the counter, and so does every loss, also of states only. The number of a loss
      goes into `Missed`, and a whole snapshot follows.
- [ ] The whole directory is sent again well before `platform.MaxDirectoryAge`.
- [ ] `NeedFull` leads to a whole snapshot, after a pause.

Devices and states:

- [ ] No ID is ever given to another device. A table of IDs is on disk before an ID is reported, and in
      the backup.
- [ ] The identity changes exactly when the device may be another one.
- [ ] An unknown kind of device is `other`; no category is guessed; a garage door is a `gate`.
- [ ] Every device has all its areas, up to the floor.
- [ ] `state` has only words of `platform.KnownStates`, and never a place of a person or a code.
- [ ] New states are reported at once, and `position` counts how far open.
- [ ] Temperatures in states are degrees, with `Unit`.
- [ ] A device out of reach has `Available: false` and an unknown `state`.

Commands:

- [ ] A command is sent at most once, and your client library does not repeat it.
- [ ] Nothing is sent after the deadline or without a connection.
- [ ] Nothing is sent between an event about the directory and its next reading.
- [ ] Another identity or category is refused, also an empty identity where you know one, and parameters
      are never repaired.
- [ ] Temperatures in commands are read as hundredths of a degree.
- [ ] Every doubt is `platform.OutcomeUnknown`.

People and messages:

- [ ] Lists of people are never old or incomplete; an error is an error.
- [ ] Every approver is in `HouseholdPersons`, with an account in `Persons` that is active and no
      service.
- [ ] The gateway's own account is no person's: it never approves.
- [ ] Without a `Notifier`, every approver is an administrator.
- [ ] A sign-in comes back to the address from your settings, with `code` and the unchanged `state`; a
      code works once and only for its callback.
- [ ] The binding of a phone is checked before every message.
- [ ] `User` of an answer comes from the platform's login, never from the message.
- [ ] No answer is kept back or sent from memory.

Everything:

- [ ] Every call returns when its context ends, and those of [section 12](#12-time-limits) without a
      context answer at once.
- [ ] No goroutine of yours can panic on a strange message.
- [ ] Secrets are in `platform.Secret`, and your own log lines contain none.
- [ ] `go test -race` with `adaptertest` is green, and you know every skipped check.
