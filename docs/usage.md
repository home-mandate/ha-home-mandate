# Using Home-Mandate

This guide explains the ideas behind Home-Mandate, walks through the first setup in the
UI, and describes day-to-day operation and the command line. It applies to both ways of
running Home-Mandate; where they differ, it says so. Install first:
[install-ha-os.md](install-ha-os.md) or [install-container.md](install-container.md).

- [Concepts](#concepts)
- [First steps](#first-steps)
- [Day-to-day operation](#day-to-day-operation)
- [Command line](#command-line)

## Concepts

### Agent

An AI agent that connects to Home-Mandate over MCP: Claude Desktop, Claude Code, a local
language model, a script. Every agent gets its own identity when a Home Assistant
administrator admits it, and it acts only through Home-Mandate's six tools
([agents.md](agents.md#the-tools-agents-see)). It never gets a Home Assistant token.

The name an agent gives itself is its own claim. The UI marks such names with a dotted
underline ("Stated by the agent, unverified").

### Mandate

A mandate says what one agent may do. It consists of:

- **Rules.** Each rule names devices (all devices, a category, an area, or a single
  device), actions, a **decision** and optional conditions. Decisions are **Allow** (runs
  immediately), **Ask first** (a person must confirm) and **Deny**.
- **Everything else: denied.** A request no rule covers is denied. This default cannot be
  changed.
- **The strictest rule wins.** If several rules apply, deny beats ask beats allow. The
  order of the rules does not matter; it is only for reading.
- **Approvals:** who is asked (**Approvers**) and how long Home-Mandate waits
  (**Approval timeout**). A rule with *Ask first* can have its own timeout and approvers.
- **Rate limit:** at most so many requests per hour (every request counts, reading and
  listing included).
- **Validity:** valid from, and optionally valid until (that day included).

Every agent has at most one active mandate. Every change stores a new **version**; earlier
versions stay viewable and can be restored as a new version. A mandate change applies to
the agent's next request.

Writing does not include reading: a rule that allows `turn_on` does not allow `read`.

### Categories and actions

Home-Mandate takes a device's category from Home Assistant, never from the agent:

| Category (UI) | Home Assistant entities | Actions |
|---|---|---|
| Lights | `light.*` | read, turn on, turn off, set (brightness, colour temperature) |
| Switch | `switch.*` | read, turn on, turn off |
| Climate | `climate.*` | read, set temperature (a setpoint or a range), set mode |
| Blinds | `cover.*` of the class awning, blind, curtain, damper, shade, shutter or window, and only these | read, open, close, stop, set position |
| Gate/garage | every other `cover.*`: the class garage, gate or door, **covers without a class or without an entry in Home Assistant's entity registry, and every other class** | read, **open**, close |
| Lock | `lock.*` | read, lock, **unlock**, **open** |
| Alarm | `alarm_control_panel.*` | read, arm (home, away, night, vacation, custom bypass), **disarm** |
| Camera | `camera.*` | read, **get snapshot** |
| Media | `media_player.*` | read, on, off, play, pause, volume |
| Sensor | `sensor.*`, `binary_sensor.*` | read |
| Scene | `scene.*` | read, **activate** |
| Script | `script.*` | read, **run** |
| Other | every other domain | read, **set** |

Actions in **bold** are critical (see below).

**Covers as gates.** A cover that may close an entrance (garage door, gate, door) is a
gate, and opening it is critical. Only covers of the classes awning, blind, curtain,
damper, shade, shutter and window are blinds; every other cover is a gate: one without a
device class, because cover groups and many template covers have none and could be a front
door, and one of a class Home-Mandate does not know, or written in another case. So a rule
that allows "Blinds" never lets an agent open the garage.

Home-Mandate takes a cover's class from Home Assistant's entity registry: the class you set
for the entity in the Home Assistant UI (Settings => Entities => the entity => Show as), else
the one its integration gives it. It ignores the `device_class` in the cover's state, as
anything that can write states (an integration, MQTT discovery, a template, the REST API)
can set it. A cover without an entry in the entity registry (a YAML or template cover
without `unique_id`) therefore has no class and is a gate. To manage a blind as a blind,
give it a `unique_id` if it has none, and its class (for example `blind`) in Home
Assistant.

The gateway's log tells which covers became gates and why. After a directory fetch in
which they changed, an Info line `covers counted as gates` gives their number and up to 20
of them as `entity ID=reason`, among the covers that are gates without the class garage,
gate or door: `no_registry_entry` (no entry in the entity registry), `no_class` (an entry
without a class) or `unknown_class:` with the class. A cover whose category a fetch
changes is logged as `cover category changed`, with the old and new category and its
class.

Home-Mandate reads the classes with the WebSocket command
`config/entity_registry/get_entries`. If Home Assistant does not offer it, or refuses it
for Home-Mandate's token, every directory fetch fails as long as there are covers in the
entity registry: the log shows `directory refresh failed, retrying` with the error
`hass: entity registry classes: …`, the directory is not loaded or gets stale, and
requests are refused as unavailable until a fetch succeeds.

In this version, camera snapshots and `set` on devices of the category Other are evaluated
and logged but not executed.

### Critical devices and actions

Some actions are critical by nature: unlocking or opening a lock, opening a gate or garage
door, disarming the alarm, taking a camera snapshot, activating a scene, running a script,
setting a device of the category Other. In addition, you can **mark devices as critical**
(Settings → Critical devices): on a marked device every action except reading is critical.
Home-Mandate suggests candidates by name and device class (door, gate, garage), but marks
nothing by itself.

A critical action needs an approval even where a rule allows it ("Asks because critical:
Critical action – asks first, although a rule allows it"), unless the rule explicitly says **Also
allow critical actions without approval**. Switching that on needs a separate
confirmation, and the audit log records who did it.

Critical approval requests go only to devices where **Critical requests too** is on (see
approvers below).

### Time windows, weekdays and limits

Under **Conditions (optional)** a rule can apply only within a **Time window** (also
overnight, such as 22:00 to 06:00 the next day) and on chosen **Weekdays**. Times are in
the household's time zone from Home Assistant, not your browser's.

The weekdays are listed in the order of the household's week: the first day follows the
**Country** in Home Assistant (Settings → System → General), so a household in the US starts
on Sunday, one in Germany or the UK on Monday. The rule summaries follow it too, such as
"Sun – Tue" in a household whose week starts on Sunday. Without a country the week starts on
Monday. The order only changes how weekdays are shown: a rule stores them the same way in
every household, so changing the country never makes a new version of a mandate.

An allowing rule can carry **Limits**: brightness, temperature, position or volume from
and to a value. It allows only values within the limits; other values are decided by
another rule or the default.

Temperature limits are in the unit Home Assistant uses in your household: in °C in a
metric household, in °F in a US one. The rule form offers only that unit. A limit in the
other unit (for example from a template written for another household) never applies; the
form says so, and you set the limit again in your unit.

### Templates

A template is a mandate without agent, name and validity. When you admit an agent you pick
a template, and it becomes the agent's mandate. Three **built-in templates** ship with
Home-Mandate:

| Template | Allows |
|---|---|
| Read only (`hm-read-only`) | Reading the state of every device; nothing is switched. |
| Light and climate (`hm-light-climate`) | Reading everything; switching and dimming lights; setting temperatures; opening, closing and positioning blinds. Gates, garage doors, doors and covers without a class are not included. |
| Voice assistant (cautious) (`hm-voice-cautious`) | Reading everything except cameras; switching lights; setting temperatures; unlocking and opening locks only after an approval; never cameras, never disarming the alarm. |

All three allow 60 requests per hour and wait 2 minutes for an approval. Built-in
templates cannot be changed or deleted, but you can hide them and save them as your own
template under a new name. Names starting with `hm-` are reserved for them.

In a template, the approvers are "The household's approvers and whoever admits the agent":
when an agent is admitted, they become the people set up under Settings → Approvers plus
the administrator who admits it. The mandate keeps that list: approvers you set up later
are not added to existing mandates; edit the mandate to add them.

Changing a template does not change existing mandates. After you save a template,
Home-Mandate offers to take the change over into the mandates made from it.

### Approvers and their devices

Approvers are people from Home Assistant (persons with a user account) who answer approval
requests. For each approver you choose:

- **Devices with the Home Assistant app**: up to 5 devices with the Companion app (the
  `notify.mobile_app_…` services). Other notify services (groups, messengers,
  `notify.notify`) are refused, because they could reach people who are no approvers.
  Only a phone of the person themselves is preselected; any other one you pick.
- **Critical requests too**, per device. iPhones and iPads ask for unlocking before a
  button in a notification counts, so they are suited. Android phones and the Mac app do
  not; whoever holds the unlocked device can approve. The UI proposes it only for iOS
  devices of the person themselves.
- **Notification language**: German or English; without a choice, the language of Home
  Assistant's configuration.
- **Answer in Home-Mandate** (administrators only): the person can also answer in the
  Home-Mandate UI while it is open; **Critical requests in Home-Mandate too** separately,
  because a computer asks for no unlocking.

The Companion app on an approver's device must be signed in with **that approver's own
Home Assistant account**: Home-Mandate checks who answered. An answer from anyone else is
discarded, denies the request at once and warns the approvers.

**Renaming a phone.** Home-Mandate knows each device by the phone itself, not only by its
name. If you rename the device in the Companion app (its device name in the app's
settings), Home Assistant gives it a new `notify.mobile_app_…` service. Home-Mandate does
not follow it on its own: a phone whose service changes is not trusted until an
administrator chooses it again. The settings say so at the device, with its new name, it
gets nothing, and the gateway logs a warning. Open the person in the settings and choose
**Use again** at the device: Home-Mandate names the phone and its new service and asks
you to check that it is this person's. From then on it gets the requests again, critical
ones as before. The button appears once Home Assistant offers the new service, usually a
few seconds after the rename; Home-Mandate looks for it for a little over a minute. If you
give the phone its old name back in the app instead, it gets the requests again without a
new choice. A name you give the device in Home Assistant
(Settings, Devices) changes nothing.

**Two phones with the same name.** If two devices register with the same name, for
example a new phone that took over the old one's name while the old registration is still
there, Home Assistant has one notify service for both and would send to whichever
registered last. Home-Mandate then sends nothing to that service: the device shows as
having the same name as another phone, and it cannot be chosen; the settings say which
service several phones have. Remove the old registration (Settings,
Devices, the old phone, delete it) or give one phone another device name in the app.
Emoji in a name are fine: they drop out of the service name, as in Home Assistant.
A phone without a notify service of its own (for example registered without push) also
makes a phone ambiguous whose name has the same letters and digits, such as "Pixel9" and
"Pixel 9".

**Replacing a phone.** A phone whose registration was removed from Home Assistant shows as
missing and gets nothing, even if another phone later registers under its name. To use the
new phone, also when it has the same name as the old one, choose it in the old one's
place as described below. Saving the person for another reason, for example another language, never changes
the phone. On the command line, `approver add` with the service starts the device afresh
(see below).

**Devices that wait for a choice.** A device without a known phone (one stored by
Home-Mandate 0.1, or added with `approver add`) is matched once: the first time
Home-Mandate looks it up after it was stored (for 0.1 devices the first start after the
update), it uses the device if exactly one phone has its service. If no phone or several
have it then, the device shows as needing a choice and gets nothing, even if a matching
phone appears later; choose the phone in the settings as described below. While Home
Assistant is still starting nothing is decided: Home-Mandate looks again by itself.

**Choosing a phone again.** A device in the settings that waits for you has one or both of
these buttons. Each asks first, naming the phone, its service and, if it is not this
person's, its owner; then the phone takes the device's place in one step.

- **Use again**, for a renamed phone: the same phone under its new service. Whether it gets
  critical requests stays as it was. If the person still has a device under that service
  whose phone is gone, the renamed phone takes its place as well, and only one device is
  left. If the phone of that other device is not gone, for example when two phones swapped
  their names, there is no button: remove the other device first, then choose the phone
  again.
- **Choose another phone**, for a device whose phone is gone, renamed, without
  notifications or not known: pick one of the other phones Home Assistant offers. Critical
  requests start as for a device you add: on only for the person's own iPhone or iPad.

If no other phone can be chosen, there is no button. If someone else changed the approvers
or the phone meanwhile, or the device gets requests again, nothing is saved, and the
settings show how it is now.

**What the settings say about a device.** A device that gets the requests shows nothing
special. Any other says why it gets none, and changes by itself when the phone changes,
without reloading the page:

| What it says | State in the API | What to do |
|---|---|---|
| The phone is no longer in Home Assistant, or disabled there | `missing` | Choose another phone, or switch it on again in Home Assistant |
| Another phone has the same or nearly the same name | `ambiguous` | Rename one of them in the app, or remove the old registration |
| The phone now reports a different name | `changed` | Use again |
| The service is not a Companion App phone | `no_device` | Choose another phone |
| No Companion App phone can be used for the service: there is none, or it is disabled in Home Assistant | `needs_choice` | Choose another phone, or switch it on again in Home Assistant and choose it here |
| Home Assistant offers no notifications for the phone | `unsupported` | Allow notifications in the app, or choose another phone |
| Home-Mandate could not match the device to exactly one phone | `needs_choice` | Choose another phone |
| Home Assistant is not answering or is still starting | `unknown` | Wait; Home-Mandate looks again by itself |

While Home Assistant does not answer, the settings show every device as not checkable, and
no person or phone can be added or chosen; an open question stays and can be applied
afterwards. All of it comes back by itself.

If none of a person's devices can be checked, the person shows as getting no requests right
now; removing them asks first if requests reach nobody else. The test notification says
whether all, some or none of the devices got it, and each device then shows what was found.

### Approval requests

When a request needs an approval, Home-Mandate sends a notification to every device of
every approver of the mandate. It reads "Approval needed: *agent*", says what the agent
wants to do on which device, shows the reason the agent gave as "Agent's claim, not
verified", the values it wants to set, and has two buttons: **Allow** and **Deny**.

- The first answer counts, from any channel.
- No answer within the approval timeout, a refusal, an answer from someone who may not
  approve, or no approver who can be reached means **deny**.
- The request waits for the answer until its timeout; the agent's call waits only up to
  45 seconds of it (`approval_wait_seconds` / `HM_APPROVAL_WAIT`) and then learns that the
  action is not executed yet. A mandate's timeout can only shorten the
  installation's approval timeout: the app option `approval_timeout_seconds` or
  `HM_APPROVAL_TIMEOUT`, 30 to 600 seconds, default 120. The editor offers 10 seconds up to
  that limit and names it; a longer timeout (for example one stored before the limit was
  lowered) is shown as **Capped**, and Home-Mandate waits only as long as the limit.
- After an approval Home-Mandate checks the emergency stop, the agent's token and the
  mandate again before it acts.
- An agent can have at most 2 approval requests waiting.
- **Cooldown after refusal:** after a refusal, an invalid answer, a withdrawal by the
  agent or a second unanswered request in a row, the same agent may not ask again for the
  same device for 1 minute, then 2, 4 … up to 1 hour for each further one. A single
  unanswered request starts no cooldown: the agent may ask once more. An approval ends
  the cooldown, and so does an hour without a new refusal. Nobody is notified during a
  cooldown; the agent gets `approval_cooldown` with the time it may ask again.
- A restart of Home-Mandate ends open approval requests: nothing is executed, the audit
  log records them as ended by the restart, and the notification on your phone is
  replaced by "Approval request ended".

Optionally, **Also in Home Assistant's notification bell** shows a neutral hint in Home
Assistant while a request waits, without agent, device or reason, because every Home
Assistant user can see that bell. It says where to answer: as an app, a link that opens the
request in the Home-Mandate panel; in container mode, "Open the Home-Mandate UI", with a link to the
request's page (your public URL with `/ui/requests/` and the request's random number) when
Home-Mandate serves the UI there (direct mode, see
[Troubleshooting](troubleshooting.md#the-ui)). Everyone who can sign in to Home Assistant
then sees that address, never what the request is about: only its approvers see that on the
page, and only administrators can sign in to the UI.

The hint has no buttons. To answer on your phone, register the phone as a device of the
approver (see [Approvers and their devices](#approvers-and-their-devices)); Android devices
do not get critical requests by default.

### Emergency stop

The emergency stop blocks every agent at once: pending approvals are declined, and every
request is refused with `denied: emergency_stop` until you lift it. Home Assistant itself
keeps running normally. Agents stay signed in, and after you lift it they carry on without
any further step.

If you suspect that someone stole an agent's access, tick **Also revoke all access** in
the dialog (or use `emergency-stop on --revoke-tokens`): every token is revoked as well, and
lifting the stop does not bring them back, so a stolen token stays useless. To revoke one
agent only, use **Revoke access** on its page instead. The audit log records the stop, not
whether access was revoked with it; the service log does.

After revoking all access, every agent has to sign in again (agents with a pairing code
need a new code). Until then, its entry under Agents shows **Not signed in**.

When an agent signs in again, the sign-in page (browser) or the pairing step (code) offers
**Reconnect an existing agent**, listing the agents of the same OAuth client that have no
access, with their mandate and the day they were admitted. Choose the right one and
**Reconnect**: it gets new access and keeps its entry, its mandate with all your changes,
and its history; the audit log records `agent.reconnected` with you as the actor. Nothing
is preselected and nothing is reconnected on its own, because several assistants can use
the same client (every Claude Desktop with `mcp-remote` does). With a pairing code the
client is only the name the agent gave itself; the pairing step says so and shows the
address the request came from, so check that it really is that agent. If you are not
sure, admit it as a new agent, which stays the default.

Entries left over (agents you admitted anew instead) can be cleaned up on the agent's page:
**Revoke access** with **Also remove the agent and its mandates from the lists**, see
[Removing revoked agents and mandates](#removing-revoked-agents-and-mandates).

### Audit log

Every request, decision, approval, admission, mandate change and setting that matters is
written to the audit log, together with who did it. Entries are kept for 30 days; the
daily cleanup is itself an entry.

The log is written in the format `audit/v1` of the Home-Mandate Specification v0.2. Besides
requests and changes it records:

- why a sign-in, a token or a pairing code was refused (expired, withdrawn, without the
  proof of its key, …);
- the key an agent's tokens are bound to (DPoP), and tokens withdrawn together: with the
  emergency stop, after a refresh token was used twice, or when binding ends an agent's
  unbound tokens;
- certificates for the public name that Home-Mandate did not obtain, their
  acknowledgement, and whether Certificate Transparency monitoring works (two sources,
  one, or none);
- changes of the household time zone, the checkpoint key, the public URL, access from
  outside, whether unbound tokens are refused and the trusted proxy, compared with the
  last start (the first start with this version only takes them as they are);
- every `audit export`, with the entries it contained.

A log an earlier version wrote in `audit/v0` is not rewritten: it continues in `audit/v1`,
after a checkpoint in `audit/v0` that lets tools which know only `audit/v0` verify the part
before. Going back to 0.1 on such a log is not supported: restore the backup made before the
update instead.

The log is tamper-evident:

- Every entry contains the hash of the previous one (a hash chain). Changing or deleting
  an entry in the middle breaks the chain from there on.
- Every 15 minutes, and after every cleanup, Home-Mandate signs a **checkpoint** with its
  own key. `audit verify` reports how far the log is anchored by checkpoints.
- Once a day the position and digest of the log go to the approvers' devices as a
  notification ("Home-Mandate: state of the audit log"). Those notifications cannot be
  taken back from the phones; keep them as evidence.
- The UI verifies the chain every 10 minutes and on **Verify now**.

What it cannot do: someone who can write Home-Mandate's data directory, and who also has
the checkpoint key, can write a new consistent log. Keep the key away from the data
directory if that matters to you ([install-container.md](install-container.md#backup-and-restore)).

## First steps

The UI has five sections in its header: **Overview**, **Agents**, **Mandates**, **Audit
log** and **Settings**, plus the **Emergency stop** button. The interface language follows
your browser; change it under Settings → Defaults → Interface language.

The order below avoids the most common surprise: an agent admitted before anyone can
answer approval requests gets every *Ask first* action denied.

### 1. Set up approvers

**Settings → Approvers → Add person**, choose the **Person from Home Assistant**.

1. Under **Devices with the Home Assistant app**, **Add device** for each phone or tablet of
   that person with the Companion app.
2. Leave **Critical requests too** on for an iPhone or iPad of that person, off for
   Android, computers and devices of others.
3. Choose the **Notification language** if it should differ from Home Assistant's.
4. **Send test** and check that the test notification ("Home-Mandate: test") arrives.

Add a second person if you can: with only one, the page says "Approvals go to one person
only". The section summarises whether normal and critical requests reach someone; read
that line.

Changes on this page are saved immediately.

### 2. Mark critical devices

**Settings → Critical devices.** Look at the **Suggestions** (names or device classes that
point to a door, gate or garage) and mark what really is critical. Use **Find another
device** for anything the suggestions miss, such as a smart plug that powers a door
opener. Marking is only protection once it is done; nothing is marked automatically.

### 3. Pick or adjust a template

**Mandates → Templates** lists the **Built-in templates** and **Your templates**. Each card
says what the template allows ("May", "Asks you first", "Never"; "Everything else is
forbidden").

To adapt one: **Load template …** opens it in the editor, change the rules, then **Save
as new template …** with a name of lowercase letters, digits and hyphens (for example
`guest-room`). **New template** starts from scratch. **Hide** keeps a template from being
offered when admitting agents.

The editor's **Preview** tab shows, per device, what an agent with these rules may do and
which rule decides.

### 4. Admit your first agent

**Agents → Add agent** asks "How does your agent sign in?":

- **With browser sign-in** (Claude Code, Claude Desktop with `mcp-remote`, claude.ai): the
  page shows the **MCP endpoint address** to enter in your agent. The agent opens a page in
  your browser; you sign in with your Home Assistant account, check the agent's identity,
  choose the mandate template and **Admit**. Details per agent: [agents.md](agents.md).
- **With a pairing code** (agents without a browser): the agent shows a code such as
  `BCDF-GHJK`. Enter it under **Pairing code**, **Check code**, compare the client ID
  with what your agent shows ("Is this the right agent?"), choose the mandate and
  **Approve agent**. If you did not start this pairing yourself, choose **This isn't my
  agent**.

Either way, only continue if you started the connection yourself just now. The consent and
pairing pages show **Who may approve** for the chosen template and warn if nobody can
answer approval requests yet.

The agent then appears under **Agents**, and its mandate under **Mandates**. Open the
mandate to adjust it; saving shows a summary ("Save changes?") of what changes before it
stores a new version.

### 5. Answer an approval request

When the agent asks for something with *Ask first* (for example unlocking with the
cautious voice assistant template), your phone shows the notification. Long-press or
expand it (depending on the phone) to see **Allow** and **Deny**; the notification says so
in its second line. On an iPhone, the phone asks you to unlock it first for a critical
action.

A tap on the notification itself opens the place to answer: the request's own page, in the
Home-Mandate panel in the app, or in the Home-Mandate UI in a container with its own
address (direct mode), after signing in if needed; without either, the Companion App
opens. The page shows exactly this request with large **Decline** and **Approve**
buttons, and once it is answered only how it ended. Answering there needs
**Answer in Home-Mandate** to be on for you. On Android, a tap does not remove the
notification; if you swipe it away while the request is still open, it comes back once
after a few seconds. iPhones do not report a swipe, so there it does not come back.

If you answer within 45 seconds, the agent's call gets the result directly. Later, the
agent has been told the action is not executed yet and asks again; your **Allow** still
executes it at once, exactly once, also if the agent stopped asking. Pending requests also
appear on the **Overview** under **Pending approvals**; if **Answer in Home-Mandate** is on
for you, you can answer there (**Approve** → **Yes, approve**, or **Decline**).

### 6. Try the emergency stop

Choose **Emergency stop** in the header, read the dialog and confirm **Trigger emergency
stop**. A banner "Emergency stop active" appears, and every agent's next request is
refused. Lift it with **Lift …** in the banner or **Settings → Emergency stop → Lift
emergency stop …**; the agent carries on (see [Emergency stop](#emergency-stop)).

### 7. Read the audit log

**Audit log** shows all entries of the retention period ("All (30 days)") by default. The tab
**Events** lists everything, **Approvals** only approval requests. Filter by **Period**,
**Agent**, **Decision**, **Event type**, or search by device, area or agent. Select an entry
for its details: decision, the rule that decided, the requested values, who approved, and
under **Technical details** its hash and the hash of the previous entry.

At the top, the page shows whether the chain is intact ("Audit log complete and
unaltered"); **Verify now** checks it again.

## Day-to-day operation

### Overview

The **Overview** shows the state at a glance: active agents, pending approvals, the
emergency stop and the connection to Home Assistant. Banners under the header report what
needs attention: emergency stop active, Home Assistant unreachable, a certificate that
expires, a broken audit chain, a wrong host clock, devices renamed in Home Assistant.

### Agents

**Agents** lists every admitted agent with its status and last activity. An agent's page
shows its identity, how it signed in (browser or pairing code), its mandate, its rate limit
usage and a link to its audit entries.

- **Take over rules from a template** gives the mandate a new version with the template's
  rules, approval settings and rate limit.
- **End access → Revoke access** blocks the agent immediately and permanently, revokes its
  tokens and mandate, and declines its pending approvals. To use it again, admit it anew.
  With **Also remove the agent and its mandates from the lists**, it is revoked and removed
  in one step (for entries left over after an emergency stop).
- An agent without valid access (after an emergency stop, or once its tokens expired after
  30 days without use) shows **Not signed in**; reconnect it when it signs in again.
- A revoked agent offers **Remove from the lists …** (with or without its mandates).

### Revoking a mandate

**Revoke mandate**, in the list of mandates and on a mandate's page, takes the permissions
away and keeps the agent: it stays admitted with its access and its history, and every
request is denied with `revoked` until it has a new mandate. Pending approvals are declined.
A revoked mandate can be viewed but not used again; give the agent a new one on its page.
To end the agent's access as well, use **Revoke access** on the agent's page.

### Removing revoked agents and mandates

Revoked agents and mandates stay in the lists until you remove them. Only revoked ones can
be removed; an active agent or mandate has to be revoked first.

- **One at a time:** **Remove from the lists …** on a revoked agent's page (optionally with
  its mandates) or in the banner of a revoked mandate.
- **All at once:** **Remove all revoked …** on **Agents** or **Mandates** removes every
  revoked agent with its mandates and every other revoked mandate.
- **Show removed** brings removed ones back into the list, read-only.

Removing hides; it deletes nothing you could still need. A removed agent or mandate stays
revoked for good, and the audit log keeps every entry about it; each removal is an entry of
its own (`agent.removed`, `mandate.removed`). Once the audit log no longer mentions a removed
agent or mandate (its entries expire after 30 days), Home-Mandate deletes its data and keeps
only its ID, name and, for a mandate, the highest version issued, so that an older version
of it is never accepted again. Revoked agents and mandates you never removed are removed by
Home-Mandate itself once the audit log no longer mentions them (actor `system`).

### Mandates

**Mandates** lists every mandate with its agent, rules, status and validity. Open one to
edit:

- **Basics**: display name, assigned agent, **Valid from**, **Valid until (optional)**.
- **Approvals**: **Approval timeout** and **Approvers** (at least one person).
- **Rate limit**: actions per hour.
- **Rules**: **Add rule** (new rules start with *Ask first*), then decision, category, area
  or **Single device (optional)**, actions, **Conditions (optional)** and limits.

**Review and save** shows the changed rules and their effect on permissions before it
stores a new version. **Versions** lists all versions with author and time; compare two or **Restore as
new version**.

**Renamed in Home Assistant.** If you rename an entity in Home Assistant, rules on its
former ID keep applying to it until you decide: **Take over** stores new versions of the
affected mandates with the new ID, **Don't take over** lets those rules go. Until then the
stricter decision of old and new rules wins, so a deny or ask rule keeps protecting the
device. A rule on an area covers the devices that are in that area now; a device moved
elsewhere leaves it.

### Settings

| Section | What it is for |
|---|---|
| Approvers | People, their devices, critical requests, language, answering in the UI, the notification bell, browser notifications |
| Critical devices | Devices on which every action except reading is critical |
| Defaults | Approval timeout and rate limit that new templates and mandates start with; interface language |
| Home Assistant connection | How Home-Mandate is connected (as an app, or as a container with the token of its own user), connection state, Home Assistant version, Home-Mandate's own Home Assistant user, the household's time zone, units and country from Home Assistant (the country decides the first day of the week), why it needs admin rights and the fixed command list |
| MCP endpoint | The address agents connect to; the TLS certificate or the reverse proxy |
| Retention | 30 days for the audit log |
| Emergency stop | Trigger or lift it |
| About | Version, commit, license, source code, licenses of the included packages |

## Command line

The administration commands work on the local database only. They are not reachable over
the network and need no Home Assistant credentials, only the data directory. They can run
while Home-Mandate runs; changes take effect with the next request.

Where to run them:

- **Container mode:** `docker exec home-mandate /home-mandate <command>` (add `-i` for
  commands that read standard input).
- **Home Assistant OS app:** the commands are in the app's container, which Home Assistant
  OS does not open to you by default. Everything you need day to day is in the UI.

| Command | What it does |
|---|---|
| `home-mandate -version` | Prints the version. |
| `home-mandate serve` | Runs the gateway; the default without a command. |
| `home-mandate household` | Prints the household's principal, the value of `principal` in mandates. |
| `home-mandate agent list` | Lists agents: client ID, status (`active`, `revoked` or `removed`), display name (tab-separated). |
| `home-mandate agent revoke CLIENT_ID` | Revokes an agent and all its tokens; its next request is refused. |
| `home-mandate agent remove [--with-mandates] CLIENT_ID` | Removes a revoked agent from the lists, with `--with-mandates` its mandates too; refused for an active agent. |
| `home-mandate agent remove --all-revoked` | Removes every revoked agent with its mandates and every other revoked mandate. |
| `home-mandate emergency-stop on [--revoke-tokens]` | Triggers the emergency stop: all agents blocked; with `--revoke-tokens` all tokens revoked too. |
| `home-mandate emergency-stop off` | Lifts it; agents whose tokens were revoked need new ones (reconnect them in the UI when they sign in). |
| `home-mandate emergency-stop status` | Prints `emergency stop: on` or `off`. |
| `home-mandate approver add USER_ID SERVICE[:no-critical][,SERVICE…] [de\|en]` | Adds or replaces an approver: their Home Assistant user ID, up to 5 Companion app notify services such as `mobile_app_pixel_9` (without `notify.`), `:no-critical` for devices that should not get critical requests, and optionally the language. Keeps the "answer in the UI" settings, which only the UI changes. The command runs without Home Assistant, so it cannot check the phones: the devices are stored without a known phone, also a device that had one (for example to replace a phone with one of the same name). Home-Mandate looks each service up once, the next time it runs: it uses the device if exactly one phone has the service, and otherwise shows it as needing a choice in the settings and sends nothing to it. |
| `home-mandate approver list` | Lists approvers: user ID, devices, language, UI channel. |
| `home-mandate approver remove USER_ID` | Removes an approver. |
| `home-mandate mandate import FILE` (or `-` for standard input) | Stores a mandate (JSON, validated against the Home-Mandate specification); prints `id`, `client_id` and `digest`. A rule with `limits` of its own is refused for now: Home-Mandate does not enforce them yet. |
| `home-mandate mandate list` | Lists mandates: ID, status (`active`, `revoked` or `removed`), client ID, digest. |
| `home-mandate mandate revoke ID` | Revokes a mandate. |
| `home-mandate mandate remove ID` | Removes a revoked mandate from the lists; refused for an active one. |
| `home-mandate mandate check` | Lists stored mandates and templates this version does not accept (an invalid mandate denies every request of its agent); prints `ok` if there are none. Useful after an update. |
| `home-mandate mandate template import NAME FILE` (or `-`) | Stores a template under `NAME`. |
| `home-mandate mandate template list` | Lists templates (built-in ones as `base template`, hidden ones marked). |
| `home-mandate mandate template remove NAME` | Removes a template of your own. |
| `home-mandate audit verify` | Verifies the hash chain and checkpoints. Prints `audit log valid` with `entries`, `anchored_up_to`, `first_seq`, `truncation` and `log_id`, or where the log is broken; exits with status 1 if it is broken. |
| `home-mandate audit export` | Writes the audit log as JSON Lines to standard output and records the export (`log.exported`) with the entries it contained. |
| `home-mandate audit key` | Prints the log ID and the public key of the checkpoints (JWKS). Keep them outside this device, so that anyone can verify an exported log later. Works only after the first start of `serve`, which creates the key. |
| `home-mandate audit accept-clock` | After the host clock ran ahead by mistake and was corrected: sets the entries with future times aside for the clock check, so that requests are decided again. See [troubleshooting.md](troubleshooting.md#the-clock-is-behind). |

Changes made on the command line appear in the audit log with the actor `local-admin`.
The emergency stop and revocations from the command line take effect at once; approval
requests already waiting are not ended by them, but nothing is executed after an answer
(Home-Mandate checks again before it acts).

Mandate and template files follow the Home-Mandate specification (the `home-mandate/spec`
repository). A template is a mandate whose `id`, `principal`, `agent`, `created_by`,
`created_at`, `valid_from` and `expires` are filled in when an agent is admitted. The UI
editor is the easier way; the files are for automation.
