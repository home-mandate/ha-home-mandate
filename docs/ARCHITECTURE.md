# Home-Mandate – Architecture v0.1

As of: 2026-10-01

## 1. Purpose

Home-Mandate sits between AI agents and Home Assistant. Every agent gets its own identity and
a **mandate**: which devices it may use with which actions, and whether that is allowed
immediately, needs a confirmation from a human, or is forbidden. Every request is logged.

Principle: **The decision is made by a fixed rule set outside the language model.**
No agent can read or change its own permissions, or "talk itself into" more.

## 2. Overview

```
 AI agent (Claude Code, local LLM, n8n, OpenClaw …)
        │  MCP over HTTPS · OAuth token per agent
        ▼
 ┌──────────────────────────── Home-Mandate (one Go binary) ────────────────────────────┐
 │                                                                                      │
 │  oauth ──► mcp (PEP) ──► pdp (AuthZEN endpoint) ──► mandate store                    │
 │               │  allow           │ ask                                               │
 │               │                  ▼                                                   │
 │               │            approval ──► HA push to approvers ──► answer/timeout      │
 │               ▼                                                                      │
 │            ha client ──► Home Assistant (WebSocket API)                              │
 │                                                                                      │
 │  audit (hash-chained) · ratelimit · ui (Ingress, or direct mode on the MCP port)     │
 └──────────────────────────────────────────────────────────────────────────────────────┘
        │
        ▼
 Home Assistant ──► devices
```

PEP = Policy Enforcement Point (enforces), PDP = Policy Decision Point (decides).
Both run in the same process but talk to each other **through the AuthZEN interface**.
This lets other gateways (Paperless, Immich, Nextcloud) use the same decision point later
without restructuring.

## 3. Components (Go packages)

| Package | Responsibility |
|---|---|
| `cmd/home-mandate` | The program: version, signals, and Home Assistant as the platform of the gateway. `internal/hassconfig` gives it the configuration and the adapter, `server` runs both or one of the administration commands |
| `server` | The gateway: it wires the core to one `platform.Adapter`, takes what the adapter reports (`coreHost`), bounds the calls into it (`guard`) and keeps the order of the stop (`New`, `Run`); its own configuration (`Config`, read from its `HM_*` variables by `LoadConfig`); the administration commands (`CommandLine`). It knows only `platform`, and no exported name uses a type of an internal package ([Boundaries](#boundaries)) |
| `internal/hassconfig` | The part of the configuration that is Home Assistant's: tells app mode and container mode apart, reads `/data/options.json` or the `HM_HA_*` and `HM_INGRESS_*` variables, asks the Supervisor, checks the address the UI serves and makes the adapter (`Connect`) |
| `internal/hass` | Client for the HA WebSocket API: states, entity/device/area registry, service calls, notifications, event subscriptions. The Home Assistant adapter as one `platform.Adapter` (`hass.Adapter`, #238 step 7a): `Parts` hands out what follows, `Run` connects, subscribes the events, tells the core of the connection once the required ones are confirmed, and then reads the household (`get_config`), the gateway's own account (`auth/current_user`) and the directory, each until Home Assistant answers. `hass.Supervisor` asks, in app mode, for the addresses of the sign-in and the app's slug. Its directory adapter (`hass.Directory`) maps entities, areas and floors to `platform` snapshots (category from the domain and, for covers, the class in the entity registry, registry ID as identity, `floor:` areas), counts the changes it learns of from events and the connection, and runs the refresh loop; after every connection it first waits until Home Assistant has finished starting (`get_config` state, at most five minutes), so that it never takes a part of the household's entities. It sends the states the same way (`hass.StateOf`): in the snapshot and, between fetches, as state updates from `state_changed` events, with the gone ones of removed entities. Its executor (`hass.Executor`) carries out the core's commands: allowlist, the target checked against the last fetch, one service call each, the client's errors as outcomes. `hass.Push` delivers the core's messages to the Companion App (`notify.mobile_app_*`, each choice a button that requires unlocking, the key as tag), `hass.Bell` is the board (persistent notifications), `hass.Phones` the channel directory (the phones of the Companion App: devices of the device registry with a `mobile_app` identifier, each with the notify service Home Assistant derives from its registered name and its registry ID as the binding, its owner by the device trackers of the household the core hands it, critical requests suggested for iOS; `hass.CheckChannel` admits only `notify.mobile_app_*` services; see [Which phone a service is](#which-phone-a-service-is)), `hass.Identity` the people (`config/auth/list` as persons with the one administrator rule, the persons `person.*` of one `get_states` as the household with their device trackers), `hass.SignIn` the sign-in of humans through Home Assistant's OAuth (code exchange at `/auth/token`, `auth/current_user` with the human's token, the refresh token revoked at once: the core never sees a human's token), `hass.Ingress` the user Ingress names (`X-Remote-User-Id`), and `hass.Answers` and `hass.Dismissals` read `mobile_app_notification_action` and `_cleared` events as answers and dismissals for the core |
| `platform` | The contract between the gateway's core and its platform adapters: neutral types and interfaces, standard library only. An `Adapter` is a name, its `Parts` (executor and people required, the rest optional) and `Run`, which reports to the core's `Host` until it is stopped or ends with an error (`ErrCredentialsRefused`: for good); #238 step 7a. The `Host` takes the connection, the directory, the household's facts in one message (`Home`: time zone, language, country, units, version; `CheckHome`), the gateway's own account (`Account`), answers, dismissals and a hint that the channels changed. The directory, the states and commands: an adapter reports every resource and area as a snapshot, then what changed as an update with revision numbers; `Check` and `Apply` are the rules both sides use. States travel in the snapshot and as state updates, each in full: readings under neutral names fixed per category (numbers in the vocabulary's units, temperatures in degrees of the household's unit with that unit), their quality (reported, assumed, unknown), availability, and the caps of each action; `Check` and `CheckStates` leave out invalid readings, invalid caps and states of resources the directory does not have. The catalog takes them (#238 step 2b). A command is one action on one resource, with the identity the decision used, parameters in the vocabulary's names and units (whole numbers) and a deadline; an `Executor` sends it at most once and answers with an outcome (done, not sent, refused by the adapter, refused by the platform, unknown); `CheckCommand` checks its shape; `Dispatch`, the only way the core calls an adapter, hands it a private copy, bounds the call by the deadline, counts a panic or a missing answer as unknown and reads the answer with `Interpret`. The core sends every action this way (#238 step 3b); the Home Assistant adapter's executor is `hass.Executor`. Notifications (#238 step 5a): the core sends a message (title, body, up to three choices, a key, a link) to a person's channel (adapter, kind `push`, the device's address) through a `Notifier` and clears it by its key; an optional `Board` shows a hint without a person in the platform's interface; the adapter reports a choice as an `Answer` and a message removed unanswered as a `Dismissal` to the core's `Inbox`, which counts an answer only from an adapter the request went out over; `CheckChannel`, `CheckMessage` and `ValidLink` hold the limits. Every sender of the core goes through it: approvals, the certificate monitoring, the notices of audit mode, the test notification and the checkpoints. An adapter's `ChannelDirectory` (#238 step 5b) lists the channels it offers for people's settings as `ChannelCandidate`s (channel, name, whether to suggest critical requests, the platform's user who owns it, found in the household the core hands it; `CheckCandidate`) and checks a channel the core is to store. People (#238 step 6a): an adapter's `Identity` reports every account as a `Person` (subject, name, administrator now, active, system account) and the people of the household as `HouseholdPerson`s (subject, name, the adapter's opaque references to their devices); `CheckPerson`, `CheckHouseholdPerson` and `ValidSubject` (1 to 64 of `A-Z a-z 0-9 _ -`, the one ID pattern of the core) hold the limits. An optional `SignIn` signs a human in with the platform (sign-in URL, `Complete` with the code returns who signed in, never their rights), an optional `Frontend` names the user of a request behind the platform's own interface; whether a request comes from the platform's proxy stays the core's configuration. `Secret` holds a credential and never formats, logs or encodes its value. `platform/textfold` folds text ignoring case and accents, for the core's search and the adapter's names; `platform/textclean` makes text somebody else chose fit for a person or a log. `platform/fake` is an adapter for tests, also a hostile one (messages and every part), that passes every message through JSON, records messages and hints and reports answers, and reports people (switching administrators, failing), signs in by code and names a request's user; `platform/adaptertest` checks an adapter against the contract. The catalog is the core's host of the directory |
| `internal/catalog` | The resource directory as the PEP sees it: takes the directory from an adapter as a `platform.DirectoryHost` (checked with `platform.Check`, refused snapshots keep the last one and the catalog not ready), keeps the states it gets with the snapshot and as state updates (checked with `platform.CheckStates`), keeps the household's critical marks, reports renamed entities (by their identity) and devices that changed their areas. `Ready` tells whether actions can be decided on it, `Readable` whether it can be read: also while a registry change is fetched, for at most a minute, never on a directory from before the newest connection (#285) |
| `internal/people` | The gateway's persons in the store (#238 step 6b, `Store`: `Ensure` on first sighting, the logins of the sign-in source of a request's approvers, whether an ID is a person; [Boundaries](#boundaries)) and the platform's people for the core (#238 step 6a): the accounts of the adapter's `platform.Identity` kept 30 s (asked with a timeout of 5 s, after a failure nobody is an administrator and the platform is asked again after 3 s at the earliest, never answered from an older list), `IsAdmin` by the one rule (S6-F2: what the adapter reports, for an active account; Home Assistant's: active, and the owner or in `system-admin`) for the UI, direct mode, the authorization server, the approvals and the certificate monitoring, `OtherAdmin`, `Name`, and the household that can be approvers: active accounts that are neither system accounts nor Home-Mandate's own, the account's name where the person has none, one read of the household per list; an account or person the contract refuses (its subject, an inactive administrator, a device) is left out, a name it refuses is dropped and the account kept, all logged by the field; one refresh serves all callers waiting and outlives the one that started it; `IsAdminNow` asks the platform afresh for the authorization server |
| `internal/mandate` | Storing, versioning and validating mandates; issues every version with issuer and version (SPEC-v0 section 3.5); returns the candidates for the selection. The **evaluation** comes from the reference library `home-mandate/spec/evaluator` (Go module, pinned version) |
| `internal/pdp` | Selects the mandate (SPEC-v0 section 4.3) and evaluates; AuthZEN endpoint `POST /access/v1/evaluation`, bound to loopback only |
| `internal/mcp` | MCP server (Streamable HTTP), own tools, calls the PDP before every action |
| `internal/oauth` | Authorization server for agents: Authorization Code + PKCE, Device Authorization Grant (pairing code), token management. Humans sign in with the platform (`platform.SignIn`); only an administrator by `internal/people` may admit agents, checked afresh (`IsAdminNow`, not the cache) at the sign-in, before a consent and before a pairing code is taken |
| `internal/approval` | Approval requests via actionable notifications (`platform.Notifier`), waiting for the answer (`platform.Inbox`), timeout |
| `internal/audit` | Audit log, hash-chained, 30 days retention; archives a log of an earlier format at start-up |
| `home-mandate/spec/ratelimit` | At most N requests of an agent in every 3600 s, counted per mandate; restored from the audit log on start |
| `internal/store` | SQLite (pure Go, no CGO), migrations |
| `internal/removal` | Removing revoked agents and mandates for a human and for the retention, deleting their data once no audit entry refers to them (tombstones) |
| `internal/api` | JSON API for the UI (only for signed-in HA admins), CSRF protection, strict input validation |
| `internal/i18n` | Translations for texts generated by the server (approval notifications, error messages in the UI) |
| `internal/webui` | Serves the embedded UI (`embed.FS`) with a strict Content Security Policy |
| `web/` | Local UI: Svelte 5 + Vite 8, embedded into the binary at build time (section 12) |
| `internal/boundary` | Checks the [boundaries](#boundaries) between core, adapter and `platform` on every test run |
| `tools/conformance` | Test interface of SPEC-v0 section 10 on top of `internal/pdp` for `mandate-conformance`; development only, never part of the binary (a test checks the dependencies) |

### Boundaries

The gateway becomes a platform-neutral core with adapters (#238), later two modules. A test
(`internal/boundary`, part of `go test ./...`) reads the imports of every Go file, test files
and every build tag included, and holds these rules:

- **R1:** only `internal/hass` itself, `cmd/`, `e2e/` and `tools/` import `internal/hass`, and
  no package of the core does, tests included, nor does one import `cmd/`, `e2e/` or `tools/`. `server` belongs to the core. The same holds for
  `internal/hassconfig`. The core uses `platform` instead, and its tests `platform/fake`.
- **R3:** `platform` and the packages below it import only the standard library and each other.
- **R4:** `internal/hass` imports no package of the core, only `platform`; its tests may also
  run it under `server`.
- **R5:** `cmd/home-mandate` and `internal/hassconfig` use the core through `server` and
  `platform` alone, tests included, as they will have to once the core is another module.
- **R6:** nothing imports a package below `testdata` or a directory that begins with `_` or `.`:
  Go builds it, but the test does not read its imports.
- **R7:** the directories below `e2e/` and `tools/` that belong to the core (`e2e/core`,
  `tools/fakegateway`) import neither `internal/hass` nor anything that may import it.
- **R8:** only test files import `platform/adaptertest`, which needs `testing`, and
  `platform/example`, the adapter of the guide: no program contains them.

A second check there reads every string in the Go code of the core: none names Home Assistant. What
the core logs or returns as an error speaks of "the platform" or names the adapter, as it does
not know which one it runs on. The message catalogs for people (`internal/i18n`) are not part of
the check: their texts still name Home Assistant. The codes of the audit log (`ha_*`) stay until a new audit
version.

R2 watched over a list of files excepted from R1; it went with the list in step 7c.

Since step 5a no sender of notifications and no answer path of the core imports the adapter:
the approvals, the certificate monitoring and the API's notices go through the notification
contract of `platform`. Since step 5b the approvers' devices are channels of an adapter
(`platform.Channel`) in the store as well, checked by the adapter they belong to
(`ChannelDirectory.CheckChannel`, `hass.CheckChannel` for the Companion App), and the
candidates for them come from the adapter's channel directory (`hass.Phones`):
`internal/approval/approvers.go` and `internal/api/approvers.go` left the list.

Since step 6a the core learns its people from the adapter (`platform.Identity`,
`hass.Identity`) through `internal/people`: who is an administrator now, names, and the
household that can be approvers. One list of candidates reads Home Assistant's states once:
the core hands the household it took to the channel directory, which finds the devices'
owners in it (`ChannelDirectory.Channels`). One administrator rule holds everywhere
(S6-F2): the consent and pairing pages of the authorization server no longer take Home
Assistant's `is_admin` of `auth/current_user`, which counts a deactivated owner, but the
list's rule the UI always used, asked afresh at the sign-in and again before a consent or
a pairing code is carried out, so rights taken a moment ago count there at once. A name
the contract does not take keeps nobody out: only the subject decides. The sign-in of humans (`hass.SignIn`) and the user Ingress
names (`hass.Ingress`) are the adapter's; the core never sees a human's Home Assistant
token. The configuration's secrets are `platform.Secret`, and the core checks every user ID
with `platform.ValidSubject` instead of its own patterns. `api.go`, `auth.go`, `direct.go`,
`people.go` and their tests, and `internal/oauth` left the list. What stays has other
reasons: `internal/api/harness_test.go` runs the API's tests on the real adapter over a fake Home
Assistant, and the tests of `internal/catalog` and `internal/mcp` use the adapter's
directory and executor.

Since step 6b the persons are the gateway's own and in the store (`persons`,
`person_logins`, migration 0027; `people.Store`, S6-F3). A person has logins, each an
account of a source (an adapter's sign-in: its name and the platform's subject), once per
source and subject; a login never moves to another person. A person of Home Assistant
keeps the Home Assistant user ID as their ID (G-E5: `people.LegacySource`, the source of
the logins the migration made for every approver); a person of any other source gets an ID
the gateway makes (`hm-person-` and 32 hexadecimal digits). Inside the gateway, in mandates,
in the API and in the log a person is always named by this ID; the platform is asked by the
subject (`people.Store.SignInSubject`), so that approvers and admissions work for a source
of any name (step 8a). Someone who is refused (an answer of someone who may not
answer, a sign-in without administrator rights) is named the same way in the audit log, but
a refusal makes nobody a person: an account of no person is `account:` and its subject, which
no person's ID can be (`people.Store.ActorID`). Home-Mandate's own account on the platform
never approves, whichever person holds it (`people.Store.HoldsSignIn`, one check for
requests, answers, the approvers' list and the certificate monitoring); of whom it cannot be
told counts as the own account. The command line does not know that account, as it runs
without the platform: an approver it adds is refused when they are asked or answer. Persons appear on first sighting: an administrator the
sign-in names for a request of the UI (Ingress and direct mode) or who signs in at the
authorization server, the household listed as candidates for approvers, an approver
added (API and `approver add`); every approver is a person (foreign key). The gateway has
one sign-in source (AN-F1), the name of its adapter, Home Assistant's: it is not stored, as
it cannot change yet; choosing or changing it (gateway#21) will need it stored. Answers and
dismissals are bound to persons (S6-F4):
when a request or a confirmation goes out, the logins of the sign-in source of its
approvers are read with it, and an answer counts only if its adapter and user are one of
them, the person it names is an approver of the request and the request went out over that
adapter (S5-F4, kept: a nonce delivered only over another adapter is not answered over this
one). The match is in memory, never a query on an adapter's read loop, and holds for a
login made by another process (the command line) as well. The admitting human of a
template's `$approvers` is added when they are a person with a login of the sign-in source
(`people.Store.IsPerson`, read from the store, no call to the platform): an administrator
who signed in is one, the command line's actor is none. Its ID (`people.CommandLine`,
`local-admin`) is reserved: `Ensure` refuses it, an approver cannot have it and `IsPerson`
is false for it even if a row of it exists (made by hand or before it was reserved). An
admitting user left out of `$approvers` because they are no person is logged (warning with
`user_id`), the command line's actor is not; so is an approver with devices but no login of
the sign-in source when a request or a confirmation goes out, as their answers by push
cannot count. A known login is answered from memory or by a plain read: only a login
missing from the store takes the write lock (an immediate transaction that looks again
before it writes), so after a restart requests of the UI, the emergency stop included, are
not held up by a writer. The sighting of an approver added is written in the transaction
of the approver, after the check of the list's version: a refused change makes no person.
A failure to store a person is an internal error (500), at the authorization server's
sign-in too, logged with `user_id`; an approver whose login belongs to a person of another
ID is refused on `/user_id`. The match of an answer to an approver is one function
(`approval.Answerer`) for approvals and certificate confirmations: the login is mapped to
its person first, and that person must be an approver. Answers in the UI name the user of
the request (Ingress or direct mode), which is the person under the one sign-in source of
Home Assistant (G-E5).

Since step 7a the running gateway knows its platform as one `platform.Adapter`.
The gateway takes the adapter, refuses one without an executor or without people, or whose
name is not the sign-in source, and does without every part that is missing: without
notifications approvers answer in the UI, without a sign-in OAuth is off. What the adapter
reports goes to `coreHost` (`server/host.go`), which keeps this order:

- A connection counts from its first connected status, which the adapter sends once its
  subscriptions are confirmed and before it reads anything. Requests made before it ask
  their approvers again, once, when the directory is back; requests made since do not.
- The household is one message: whoever sees its time zone sees its units. Together with
  the own account and the directory it is what decisions wait for, on every connection. The
  account of an earlier connection stays known, so that it never approves, but does not count
  for decisions; what waits for a connection starts only with a usable time zone.
- The end of a connection takes the time zone at once, so nothing is decided; language,
  country, units and version stay for the UI. A household or an account that comes without
  a connection is dropped.
- Facts outside the contract are logged by field and left out: no valid time zone, no
  decisions; of language, country and version the last valid one stays. The UI learns of a
  refused time zone or account, and the log says that requests are refused.
- An answer or a dismissal in the name of another adapter is dropped with a warning.
- The first directory of a connection is a whole snapshot that was begun on it. Before it the
  catalog refuses every update and asks for a snapshot: an update would keep the states of
  before the loss (`Catalog.Changed`).
- While it takes a snapshot or an update the core may ask the adapter for its people and
  channels and send messages; an adapter therefore never hands them over from the goroutine
  that reads its platform's answers. No other message leads back into the adapter.
- Answers, dismissals and statuses never wait for a slow read or for the database.

Every call into the adapter that asks the platform ends for the core at most a second after
its context or the adapter (`guard.go`); once the adapter has ended none is made. The others
(`Parts.SignIn`, `Parts.Page`, `SignInURL`, `CheckChannel`, `RequestUser`) are not bounded:
the contract wants them answered at once, without the platform. A panic in any of these
calls is an error of that one call, logged with the adapter's stack: the command counts as
`outcome_unknown`, the message as not delivered, nobody is signed in or an administrator.
One broken part therefore ends neither the gateway nor, by a message owed after a restart,
the next start. A panic in `Run`, `Name`, `Parts`, a goroutine the adapter started or a method
of an error it returned (`Is`, `As`, `Unwrap`) ends the process. How a call the core stopped
waiting for ends is logged. While 32 of these calls left
behind have not returned the core makes no new one, and a command counts as not sent;
removing messages has a reserve of 32 more. Calls still waited for do not count, so an
adapter that hangs can hold 32 plus the calls under way at that moment. At the stop the executions under way settle (at most five seconds) and
the notifications of ended requests are cleared (two) while the adapter runs. Everything
after shares five seconds: the adapter is stopped and waited for, at most one second; the
host is closed, so that nothing the adapter still sends reaches the core; commands without
an answer are recorded as `outcome_unknown`, beside the end of the servers; then everything
ends that uses the database. An adapter that ends by itself ends the gateway with a failure.

At the start one line of the log names the optional parts the platform lacks. The API shows
the operations the adapter names (`Parts.Operations`), and `internal/api/system.go` left the
list.

Since step 7b the gateway is the package `server`, and the configuration has two parts:

- `server.Config` is the gateway's own: data directory, TLS, listeners, proxy, public URL,
  approval times, log level, DPoP and Certificate Transparency. `server.LoadConfig` reads
  its `HM_*` variables. `Run` holds every `Config` to the same rules before it opens
  anything, wherever it comes from, and an empty field gets the default of `LoadConfig`,
  except `CTWatch`. `Config` has no field of Home Assistant's and no token of the
  platform; a test over its fields holds that. The mode is a text for the UI; what depends
  on it is `InPlatform`: the platform runs the gateway as one of its apps.
- `internal/hassconfig` is Home Assistant's: the address and the token of the connection, the
  browser URL, `SUPERVISOR_TOKEN` and the app's `options.json`. It hands the options of the
  gateway to `server.LoadConfig` as if they were its variables, so both modes hold them to
  the same rules; in app mode the variables themselves do not count, except
  `HM_AUDIT_KEY_FILE`. `LoadConfig` returns every setting that cannot be used, and
  `internal/hassconfig` picks the one to report by one order for both parts.

`Config.UIProxy` is the one address the UI's listener serves; the zero address serves
nobody. `internal/hassconfig` sets it in app mode only while the Supervisor is at its fixed
address, so the UI is locked otherwise. The adapter is made before the database is opened
and connects only in `Run`, which a gateway does once. A stop during the start is no
failure: every step looks at the context before it looks at its error. The administration
commands get the adapter's name and its check of a channel, not the adapter; their data
directory and the key of the audit log must be the gateway's (`CommandLine.DataDir`). Why
`approver add` refuses a device is the text of that check: the core does not know what the
platform's devices are called.

Since step 7c no test of the core runs on the adapter of Home Assistant. A test has its place
by what it proves:

- What the core does with what a platform reports is tested on `platform/fake`, or on a small
  adapter of the package's own tests, in the terms of `platform`.
- What Home Assistant's data means in these terms, and which service call a command becomes,
  is tested in `internal/hass` against `platform` types.
- What only both together show, such as a start against a Home Assistant that is not ready, runs
  `server.New` with the adapter over a replica of Home Assistant in `internal/hassconfig`, seen
  from outside through the UI's API and the log.

Two records tie the first two together. `platform/fake/recorded` holds a household and the
service calls of commands: `internal/hass` proves that the adapter reports and makes them, the
tests of `internal/mcp` start from them. The core's behaviour of before the commands is frozen
in `oldcall_test.go`: `mcp.FuzzVocabularyParams` proves which command stands for an old call,
`hass.FuzzCommandCalls` that the adapter makes that call of it.

Since step 8a the whole gateway also runs without Home Assistant, as a process
([docs/TESTING.md](TESTING.md), section 3, "Without Home Assistant"). `platform/fake/house` is
a complete adapter with a name of its own (`house`) and a house with a memory: lamps, a lock, a
garage door, a blind, a thermostat, a camera and a player, three people with a phone each, the
board and a sign-in page; a command changes the state, and the new state is reported back.
`tools/fakegateway` is the program: `server` on that house, with the command line of
`home-mandate` and a control port on loopback for the test. No release contains it: its test
checks the dependencies of `cmd/home-mandate`, the image and the release workflow. `e2e/core`
starts it and tests it over the network.

Since step 8b an adapter can prove that it keeps the contract: its tests call
`adaptertest.Run` (`platform/adaptertest`) with what makes its platform do something. The
adapter of Home Assistant passes it, and so does the house for tests. The other side, that the core stays
safe with an adapter that does not, is tested on the whole gateway with the hostile scripts of
`platform/fake` ([docs/TESTING.md](TESTING.md), section 4, "Hostile adapter"). What an adapter
says of a resource, a device or a failure is cleaned and cut before it is logged, and its
messages about the connection, the household and the account start at most one goroutine at a
time that announces the change (`announcer`).

Since step 8c there is a guide for people who write an adapter, [adapters.md](adapters.md). Its
code is that of `platform/example`, a small adapter on a simulated bus that passes `adaptertest`
and runs under `server` in a test; a test compares the two, and the names the guide uses with the
contract. Its tables of categories, actions, words and parameters are compared with `internal/mcp`.

The end-to-end tests and the tools stay where they are until the core is a module of its own.
What they import of the core, and the side they then belong to:

| Files | Imports of the core | Side |
|---|---|---|
| `e2e/ct_test.go` | `internal/ctwatch` (`ParseCert`, `Digest`: the digest of a certificate as the gateway shows it) | Adapter: the tests run the released program against a real Home Assistant. They need a digest of their own, computed from the certificate |
| `e2e/dpop_test.go` | `internal/dpop/dpoptest` (keys, proofs, the client's transport) | Adapter; `dpoptest` has to become a package both sides can import, or be copied |
| `e2e/ha_test.go`, `e2e/resend_test.go` | none (time limits of their own since 7c) | Adapter |
| `e2e/core` | `internal/testwait`; `platform`, `platform/fake/house` | Core (R7): the gateway without Home Assistant |
| `tools/fakegateway` | `server`; `platform`, `platform/fake/house`; its tests `internal/testwait` | Core (R7), with the check that no release contains it; the check of `cmd/home-mandate` and the image goes to the adapter's side too |
| `tools/conformance` | `internal/pdp`, `internal/catalog`, `internal/mandate`; its test lists the dependencies of `cmd/home-mandate` | Core: it is the test interface of the decision point. The check that the released program does not contain it goes to the adapter's side |
| `tools/ctserver` | `internal/ctwatch` (`ParseCert`, `Covers`, in its test the two sources) | Core: a stand-in for the CT log services `internal/ctwatch` asks. The end-to-end tests build and run it, as a program |
| `tools/cimdserver` | none (time limit of its own since 7c) | Adapter: only the end-to-end tests run it |

## 4. MCP tools in v0.1

Home-Mandate offers **its own tools** and does not proxy Home Assistant's MCP server.
Reason: only this way can every request be mapped unambiguously to a device and an action.

| Tool | Action in the mandate | Purpose |
|---|---|---|
| `list_devices` | `read` | Lists only devices the agent has at least read access to; filters (`area`, `category`, `search`), pages of at most 500 devices, and on the first page without filters the areas and categories with their counts |
| `get_state` | `read` | State of a device; with the decision *ask* after a human's confirmation (section 7) |
| `perform_action` | depends on the category, e.g. `turn_on`, `unlock` | Performs an action, after the decision; optional `idempotency_key` ties repeated calls to one approval request or one execution (section 7) |
| `list_my_permissions` | – | Shows the agent what it may do (helps models avoid pointless requests), grouped by category and identical permissions, filtered and paged like `list_devices`; an action allowed only within limits is listed with them (`evaluator.Mandate.Limits`, in the agent's units; a refusal outside them names them too; SPEC-v0 section 11.5). Never shows other agents' rules. |
| `approval_status` | – (no action) | Outcome of the agent's own request that waits for a human, by its approval ID: executed, the refusal, or still pending (section 7) |
| `approval_cancel` | – (no action) | Withdraws the agent's own open request (`cancelled`, `cause: withdrawn`); never an answer (section 7) |

**Output schemas are open:** every tool advertises an `outputSchema` inferred from its Go
type, but without `additionalProperties: false` on its objects (`mcp.addTool`). Clients
cache `tools/list` across server updates and validate `structuredContent` against the
cached schema (MCP: clients SHOULD validate); a closed schema made a result with a new
optional field fail in Claude Desktop until it reloaded the tools (acceptance test
2026-10-10). New output fields are therefore always optional. Input schemas stay strict.
Error results (`isError`) that carry structured content (`retry_after`, `retry_at`)
conform to the same schema, and their text says everything on its own. The one exception
before v0.1.0: `list_my_permissions` returns `groups` instead of `devices` (issue #36), so a
client that cached the old schema has to reload the tools once.

Each page of a list is one request under `max_actions_per_hour` (SPEC-v0 section 11.2).
The cursor is the last entity ID of a page and only a position in the order of entity IDs:
a cursor, filter or search that names a device the agent may not read gives the same
answer as one naming a device that does not exist.

Devices an agent has no read access to do not exist for that agent (no hint of their
existence in lists or error messages): `list_devices` lists only devices it may read
(`allow`), `list_my_permissions` none whose `read` is denied, also when the mandate allows
other actions on it, and every refusal on such a device, `ask` included (nobody is asked),
is `not_found`, as for a device that does not exist. An action the mandate allows on it is
still performed for an agent that knows the ID: the household granted it, and its result
tells no more than the grant. Its parameters are checked as for any other device.

## 5. Request flow

1. The agent calls `perform_action(entity_id="lock.front_door", action="unlock")`.
2. `mcp` checks the token (valid, not revoked, issued for this resource).
3. Availability: Home Assistant connected, the resource directory ready, and the
   household's time zone (`get_config`) and Home-Mandate's own Home Assistant user
   (`auth/current_user`) known; otherwise every tool, the lists included, answers
   `unavailable`. Without the time zone, time windows would be evaluated in the host's
   zone; without its own user, Home-Mandate could not leave it out of the approvers. Both
   are read at every connection and, if Home Assistant cannot answer yet, again after 1,
   2, 4 … seconds (at most every minute) until it does or the connection ends.
   The clock is checked against the audit log, then the rate limit, counted per mandate
   (SPEC-v0 section 11.2). Exceeded → refusal, logged.
4. `catalog` resolves the entity exactly as Home Assistant spells it: category `lock`, areas
   `hallway` and `floor:ground_floor`, and whether the household marked it as critical. An entity it does not know
   is denied with `unknown_resource`.
5. `mcp` derives the parameters of the action in the types and units of the vocabulary
   (brightness in percent, temperature in hundredths of a degree Celsius, position,
   volume; the HVAC mode as `mode`, where `heat_cool` and `auto` both become `auto` per
   the Home Assistant profile, and the requested mode is executed) and refuses a
   call that sets the same quantity twice or a value that is no integer in that unit
   (0.335 as a volume, 21.555 °C), before the decision and also under a rule without a
   limit (SPEC-v0 section 4.5): `invalid_params` naming the parameter, but only for a
   device the agent may read; for any other it is `not_found`, logged as `failed` /
   `invalid_params` without an evaluation. Numbers are read from the arguments as the agent
   sent them, by their exact decimal value (the MCP SDK decodes them through floating point
   first, so `params` is read again from the raw arguments): 19.99 °C are 1999 hundredths,
   50.00000000000000000001 % is no whole percent and refused; exponents beyond two digits
   are refused. What is evaluated is exactly what is executed.
   A temperature is evaluated in the household's unit and as exactly one parameter (spec
   #21 part B): `temperature` (0.01 °C) in a °C household, `temperature_f` (0.01 °F) in a
   °F household, never converted; its range is −50 to 100 °C or −58 to 212 °F. A rule
   limiting the other unit does not match. Any other unit is refused; while the
   household's unit is not known yet, a request with a temperature is `unavailable`
   (`temperature_unit_unknown`), never checked as °C.
6. `pdp` selects the agent's mandate among its candidates (SPEC-v0 section 4.3) and
   evaluates it. Result: `allow`, `ask` or `deny`.
7. On `ask`: `approval` sends an actionable notification to all approvers and waits at most
   until the timeout (default 2 minutes). No answer or a negative answer → `deny`.
8. On `allow`: `ha` calls the service.
9. `audit` writes an entry with agent, action, resource, decision, reason, duration.
10. The agent receives the result or a clear refusal with a reason code, without internal details.

### Resource directory

The evaluation is only as good as the directory it gets category, area and the critical
mark from (SPEC-v0 sections 3.4 and 4). The Home Assistant adapter (`hass.Directory`)
reads Home Assistant's states and registries and sends them to the catalog as a whole
`platform` snapshot; the catalog checks it (`platform.Check`): a resource that breaks the
rules is left out and logged, a snapshot that names an ID or identity twice, has invalid
areas or no time is refused as a whole, the last one stays and nothing is decided until a
valid snapshot arrives. The states take the same path: adapter => `platform` => catalog
(#238 step 2b). A device is a resource that has a state. The snapshot carries the states of
its fetch; between fetches the adapter sends a state update for each `state_changed` event
of a resource it has sent, and names a resource whose entity was removed as gone. Events
that come while a fetch reads are put on top of what it read, and those that come while
the snapshot is on its way are sent after it, in one state update, so a state never goes
back. The contract (`platform.State`, `Host.States`, `platform.CheckStates`): capabilities
travel with the state, reading names are neutral and fixed per category, numbers are in
the vocabulary's units (#238 step 4b: the adapter turns Home Assistant's brightness of 0 to
255 and volume of 0 to 1 into percent, unrounded; positions are percent and color
temperatures kelvin already; temperatures stay degrees of the household's unit, with the
unit), so the core knows no platform's scale, and each reading has a quality (reported, assumed, unknown)
apart from availability; invalid caps are dropped as a whole, which is safe because they
only keep people from being asked for what a device cannot do. Text and units carry no
control or format characters. A resource that comes back under its ID with another
identity or category has no state until the adapter sends one. A state update that is
refused as a whole makes the catalog not ready; the adapter counts it as a change and
fetches. States left out of one are dropped, and logged as a warning when the rejections
of a resource change. A unit the contract refuses is dropped by the adapter, the reading
stays. The core (`internal/mcp`) reads only readings and caps. Agents read the names and
units of the vocabulary (#238 step 4b), the same as the parameters they send since step
4a: one table in `internal/mcp/agentnames.go` gives the attributes per category, whole
percent, whole kelvin and whole hundredths of a degree under the names of
`set_temperature` (`_f` in a °F household, none while the unit is unknown), a thermostat's
mode and modes as the vocabulary's (docs/agents.md "What read returns"); every other state
word stays the platform's. They are told the household's temperature unit, and read keeps
to the listed domains of category other in the core as well. Names of devices and areas
reach agents cleaned by the Specification's display text list and cut to 64 code points
(`internal/mcp/names.go`); entity IDs and areas follow SPEC-v0 section 3.4. Until
the first load, and
after a lost connection until a fetch after the next one, the catalog is not ready and
every request is denied.

Commands take the same path the other way: core => `platform.Command` => adapter (#238
step 3). Agents send the parameters by the names and in the units of the vocabulary, as
whole numbers (#238 step 4): `brightness` and `volume` in percent, `temperature`,
`temperature_low`, `temperature_high` in hundredths of a degree Celsius, or their `_f`
forms in hundredths of a degree Fahrenheit in a household that uses it, `mode`. The core
takes the parameters, their ranges and the permitted texts from the vocabulary file of the
Specification (`internal/mcp/vocabparams.go`, which adds only what the file does not say:
the unit as agents are told it, and a range for a temperature); there is no translation
table between agents, the evaluation and the command any more. A name agents used before
(`brightness_pct`, `target_temp_low`, `hvac_mode`, `volume_level`) is refused with the new
one, a number in the old unit with an example (`internal/mcp/paramtexts.go`). The core
checks an action against the vocabulary and makes a command of it
(`internal/mcp/command.go`), the values as they were evaluated; a command ID is random, the deadline is the end of the call
timeout or of the grant, whichever comes first (a call timeout above two minutes is
lowered to two minutes at the start). The core checks the command with
`platform.CheckCommand` and does not send one that fails. The Home Assistant adapter
(`hass.Executor`) holds the allowlist of categories and actions and the mapping to one
service call each (`light.set` => `light.turn_on`, `alarm.arm` => `alarm_arm_<mode>`,
`volume` => `volume_level`, ...) with the text values it passes (the modes `off`, `heat`,
`cool`, `auto`, `dry`, `fan_only`, `auto` sent as `heat_cool` to an entity whose caps last
sent to the core offer `heat_cool` (`Directory.Modes`), else as `auto`; so a thermostat
that offers both cannot be set to Home Assistant's `auto` until home-mandate/spec#263; the
modes `emergency_heat`, `precooling`, `sleep` have no HVAC mode and are refused; the modes
of arming `home`, `away`,
`night`, `vacation`, `custom_bypass`; any other text is refused, the detail does not repeat
it), checks that the entity is in the directory's last fetch with the category and identity
of the command, and translates the client's errors into
outcomes: not connected, cancelled or past the deadline => not sent; the client's own
refusal (`ErrCommandNotAllowed`, `ErrNotEncodable`) => refused by the adapter; an error
of Home Assistant => refused by the platform; `ErrOutcomeUnknown` => unknown. The core
reads the outcome into the audit codes it had: not sent => `ha_unavailable`, refused by
the adapter or the platform => `ha_error` (sent only for the platform), unknown =>
`outcome_unknown`, not sent after the agent gave up => `abandoned`. A command names exactly one target with the identity the
decision used, an action, parameters in the names and units of the vocabulary, every
number a whole number of its unit within 2^53-1 (what I-JSON and JavaScript hold exactly),
and a deadline at most two minutes ahead. The adapter sends it at most once and never
after the deadline or the end of its context; it may only narrow: it refuses what it does
not allow, a target whose identity or category is not the one it has now (or that has an
identity now where the core knew none), and what it cannot put in the platform's terms,
and sends nothing then. The core compares the identity with its directory right before the
call as well (`mcp/recheck.go`): another device under the ID is gone for it, as `not_found`.
The adapter's check is for what changed since. So the Home Assistant adapter refuses
(`ha_error`, nothing sent) a temperature when Home Assistant's temperature unit changed between the request and the
call, and a target for the short moment in which the directory already has a newer
identity than the catalog (fail-closed). An entity without identity (no entry in the entity
registry) that is replaced under the same ID is not noticed by the identity check, as
before commands. The outcome is a code: done (the platform acknowledged it, not
that the device did it), refused by the platform and unknown may have been sent; not sent
(only when the adapter is certain nothing left its process) and refused by the adapter
were not. The core never sends a command again, whatever the outcome. It calls an adapter
only through `platform.Dispatch`: the adapter gets a private copy of the command, in a
goroutine of its own with a context that ends at the deadline; a panic, an adapter that
ends its goroutine and no answer by the deadline count as unknown; an answer within
250 ms after the deadline or the end of the context is taken only if it says the command
was not sent (the adapter learns of the end through the same context and answers at that
moment), any other late answer counts as unknown, and
an adapter that ignores its context leaks only its own goroutine. Every answer is read
with `platform.Interpret`: an outcome the contract does not know counts as unknown and
stays in the detail, the detail is cleaned and cut for a log, where it is one quoted
attribute, and never shown to agents or people. A wire between processes, later, must
match answers to command IDs itself. Ranges and parameter rules stay in the core;
`platform.CheckCommand` checks the shape only.

Home Assistant has no revisions, so the adapter counts the changes it learns of and
reports them as its status: every `*_registry_updated` event, a lost and a new connection,
a malformed `state_changed` event, more state events during a fetch than the adapter
keeps, and a removal during a fetch that a state of the same entity replaced. All but the
registry events may have lost events; the status names the newest of them as `Missed`. Only these may change a decision. A category comes from the domain and the entity
registry only, so a `state_changed` event never changes it: a cover's new class comes
with `entity_registry_updated`, which counts. A `state_changed` event for an entity the
directory does not have yet, or one that removes an entity, does not count: the new
entity is no device before the next snapshot, and a removed one has no state and is
denied anyway; both only request a fetch, as a new name does. A snapshot carries the count from when its fetch started; while the
count is ahead of it, no action is decided and every action is refused as `unavailable`.
Reads that need no human (`list_devices`, `list_my_permissions`, `get_state` allowed or
denied by the mandate) go on on the last snapshot for at most a minute
(`catalog.StaleReadMax`), so that agents are not cut off while a registry change is
fetched (#285). The last snapshot decides them as well: a device that has just moved is
read in its old area, and a read rule by area applies as it did a moment ago. Nothing is
read from a snapshot older than `Missed`, the newest lost events (also a lost connection),
until a newer one is taken: its states may be old. Nor while behind after a resource of
the last snapshot lost its state: another entity may have taken its ID, and its states
would go to the old resource. A read a human is asked for is refused as an action is: the
request outlives the call. `get_state` answers only for the device it decided on; one
that took the ID since is `not_found`.
Each change requests a fetch (0.5 s later, retried at
growing intervals up to every 5 s while it fails, up to every minute while the catalog
refuses it; a request in between waits for the current interval). The adapter fetches once
when it starts. The registries
are also read anew every 10 minutes, and a directory older than 30 minutes is not decided
on: events cannot tell that none was missed.

- **Category** comes from the domain and, for covers, the class in the entity registry
  (#276): only `awning`, `blind`, `curtain`, `damper`, `shade`, `shutter` and `window`,
  exactly so, are `cover`; every other cover is `gate`, whose `open` is critical:
  `garage`, `gate`, `door`, no class at all (cover groups and many template covers), and
  every class the list does not name, also an unknown or differently cased one. So a
  household that allows `cover` for its blinds does not let an agent open a front door
  modelled as a cover. The class is the registry entry's `device_class` (the user's
  setting in the Home Assistant UI), else its `original_device_class` (the integration's),
  read with `config/entity_registry/get_entries` for the covers of each fetch, at most
  256 per call (`config/entity_registry/list` leaves the classes out); a failure fails
  the fetch, which is retried. The `device_class` of the state attributes never counts,
  neither in a snapshot nor in a `state_changed` event: whatever writes states
  (integrations, MQTT discovery, templates, `POST /api/states`) can set it. A cover
  without a registry entry has no class and is `gate`. The reading `class` of a cover
  comes from the registry as well. A new class comes with `entity_registry_updated` and
  the fetch after it. Whoever can change the registry in Home Assistant can still move a
  cover between `cover` and `gate`; Home Assistant administrators are trusted.

  The entity registry is the trust anchor for the class, but it cannot be relied on
  blindly: integrations set `original_device_class`, MQTT discovery among them, so
  whoever can publish a discovery message can name a garage door a shutter. The user's
  setting (`device_class`) wins over it. A household that has devices like these marks
  the critical ones explicitly (critical marks, below), which holds whatever the class.
  The gateway logs which covers are gates without a gate class and why, and every change
  of a cover's category between two fetches (`covers counted as gates`,
  `cover category changed`, at Info).
- **Critical marks.** The household marks entities as critical in the settings
  (`critical_entities`): every action on them except `read` is critical, whatever their
  category. Home-Mandate proposes candidates (names with door, gate, garage; covers of the
  class window) but marks nothing by itself. Every change is an
  audit entry (`directory.changed`), written in the same transaction as the change.
- **Renames.** Rules and marks name entities by their ID. Home-Mandate finds a rename,
  also after an outage or a restart, by comparing the identity of every resource in a
  snapshot (for Home Assistant the registry ID; an entity without one is identified by its
  entity ID and cannot be renamed) with the entity ID it last saw for it
  (`entity_registry_ids`). After the registry event of a rename nothing is decided until
  the snapshot arrives; the rename takes effect in memory before the new ID can be decided
  on and is stored after the snapshot (`entity_renames`). Until a human
  resolves it, a rule on the former ID keeps applying to the renamed entity: for a
  mandate that names the former ID, a request is evaluated with both IDs and the stricter
  decision wins (deny over ask over allow), so a `deny` or `ask` rule keeps protecting the
  device (fail closed). The mandate list shows the open renames: **take over** stores a
  new version of every affected mandate with the current ID (a rule that allows critical
  actions without approval needs the separate confirmation, checked for all mandates
  before any is changed); **don't take over** keeps the mandates and lets the rules on
  the former ID go, after an inline confirmation. A rename back undoes the rename. The
  critical mark moves along (the old ID keeps it), and `stale_references` of a mandate
  name the entity a device was renamed to. A rename that affects a mandate (one
  names its old ID or an ID before it), every rename taken over or dismissed and every
  carried mark is a `directory.changed` audit entry, written with the change; renames of
  entities no mandate names are kept but not recorded. The filter by device of the audit
  log finds the entries by the current and the former ID.
- **Robustness.** After every refresh, the first one after a start included, the critical
  mark is carried along every unresolved rename, so a mark that could not be stored once
  is made up for. At most 1000 renames wait in memory while they cannot be stored; beyond,
  the catalog is not ready and every request is denied. When storing has failed for two
  minutes, the UI says so. More than 50 renames in an hour hint at a broken integration:
  the UI shows a notice and the approvers get a notification, at most once an hour.
- **Areas.** A device has a set of areas (SPEC-v0 section 3.4, Home Assistant profile): the
  area of the entity, otherwise of its device, and `floor:` with the floor ID if that area
  is on a floor, always prefixed, as area and floor IDs come from separate registries. An
  area or floor ID that is no area identifier (SPEC-v0 section 3.4: too long, or with
  characters other than printable ASCII) is never left out: it keeps its printable ASCII
  beginning, cut so that it fits, and ends in `~` and 16 hex digits of the SHA-256 of the
  whole ID, the same in every fetch; the log counts them per fetch, without the IDs. An area
  and a floor (or two such IDs) that end up the same are not told apart: the snapshot is
  refused. An area an entity names that the area registry does not list still counts,
  named by its ID. A
  rule names one area or one floor and covers the devices that are in it now. A removed area
  is reported like a renamed device; a device moved out of an area leaves the area's rules,
  which the editor points out at every `deny` or `ask` rule that names only an area. Every
  refresh compares the sets with those last seen (`directory_areas`); a device that left or
  entered an area that a rule of an active mandate names is shown in the mandate list with
  the affected mandates (`area_moves`) until a human marks it as seen. A new device enters its
  areas; the first refresh of a household only records them.
- **Saving.** A rule that names a device together with a category the device does not have
  is refused (it could never apply); a device the directory does not know is stored and
  reported.
- **Audit mode** (SPEC-v0 sections 4.6 and 11.6). A mandate with `"enforce": false` is
  tried: a deny by its rules (`no_match` or a deny rule) of an action that is not critical
  is executed as an allow and recorded with `enforced: false` (and `request.resource.critical`
  stated); critical actions, `ask`, the rate limit and the emergency stop stay enforced. The
  agent learns nothing: answers, `list_devices`, `list_my_permissions` and `approval_status`
  treat such a deny as an allow. If a matching rule decides `ask` as well, the deny still
  requires a confirmation (`confirm: true`, SPEC-v0 `v0.1.0-rc.4`, spec issue #59): the
  gateway asks the approvers with the approval settings of that `ask` exactly as for an
  `ask`, and the agent sees an `ask`. The push and the approval card (`would_deny_rule`)
  tell the approver that the mandate would deny the request and by which rule; the agent
  is never told. The entry carries `confirm: true` with `approval_timeout` and the
  approval as for an `ask`; the AuthZEN response carries `confirm: true` with
  `approval_timeout` and `approvers`. A confirmed `ask` that is a deny when evaluated
  again is not executed, enforced or not; a confirmed deny with `confirm: true` is executed
  only if the evaluation again gives `allow`, `ask` or a deny with `confirm: true` on the
  same mandate digest, and is otherwise recorded as `denied_by: mandate` with the
  evaluation that was confirmed (`mcp.executableAfterConfirmation`). For an entity with a
  former ID, a deny that is not enforced weighs less than an `ask`, and one with
  `confirm: true` more (`pdp.strictness`). Switching audit mode on (`evaluator.EntersAuditMode`) is
  possible only in the editor of an existing mandate: the new version waits in
  `mandate_pending` and the version in force stays until a human of the household confirms
  it with its digest (`POST api/mandates/{id}/audit-mode/confirm`); every other version
  that takes effect, a revocation or `…/discard` ends the proposal, and so does its end
  24 hours after it was proposed (`mandate.ProposalLifetime`, checked every 5 minutes and
  before every read). Each proposal is recorded with `mandate.proposed` and each end other
  than its confirmation with `mandate.discarded` and its cause (`superseded`, `revoked`,
  `rejected`, `expired`). Where another administrator exists, the one who proposed it cannot
  confirm it (`own_proposal`); Home-Mandate's own user does not count. A new mandate, a
  template (which never carries `enforce`) or any other path that would switch it on is
  refused. A mandate in audit mode tells its agent no limits (`pdp.Snapshot.Limits`): an
  agent that succeeds outside them would learn that the mandate does not enforce. Every approver the mandate names gets a notification when it is proposed and
  when it takes effect. Switching it off takes effect at once. The mandate list marks
  mandates in audit mode and waiting proposals, the editor says what audit mode does and
  that reading is never protected by it, and the log filters the requests that were not
  enforced (`decision=not_enforced`).

### Selection and versions of the mandate

- The store returns the active mandates of an active agent as candidates; the PDP selects
  with `evaluator.SelectAndEvaluate`. A revoked mandate is no candidate, so an agent whose
  only mandate is revoked has `no_mandate`. A stored version that no longer parses (the
  specification became stricter) or whose content no longer has its digest stays a
  candidate and denies with `invalid_mandate`; `home-mandate mandate check` lists them.
- At most one mandate per agent is active (unique index), so two current candidates
  (`ambiguous_mandate`) cannot arise from the UI.
- Home-Mandate issues every version it stores (SPEC-v0 section 3.5): `issuer` is the
  installation (`urn:uuid:…`, created once, setting `mandate_issuer`), `version` counts
  up per mandate, also when a version restores an earlier one. The highest version issued
  is kept per mandate after a revocation (`mandates.highest_version`); an older version
  offered again is refused. Mandates stored before keep working and get version 1 with
  their next change. Mandates of another issuer, signed ones included, are refused until
  importing them is needed.
- **Removal (issue #21, SPEC-v0 section 11.3).** Only a revoked mandate or agent is
  removed (`removed_at`, `removed_by`); triggers refuse a removed row that is not revoked
(insert or status change) and clearing `removed_at` or `purged_at` once set. Removed ones
  are hidden from the lists of the UI (a switch shows them, read-only) and stay readable,
  versions included, while audit entries refer to them. Removing records
  `mandate.removed` (with the digest of the current version) or `agent.removed`, with the
  human as actor (the UI user, `local-admin` on the command line); revoking and removing in
  one step records the revocations first; removing an agent removes its mandates only when
  asked, each with its own entry. The retention (daily, after the audit log was truncated)
  deletes the data of a removed mandate (its versions) or agent (its tokens, OAuth client,
  redirect URIs and who admitted, revoked and removed it) once no audit entry refers to
  it (`audit_log.mandate_id`, `audit_log.client_id`), its removal entry included, and sets
  `purged_at`. The row stays as a tombstone with ID, display name, agent and
  `highest_version`: `Get` and `List` leave it out, but a document with its ID is still
  refused (a revoked mandate takes no new version), and the audit view still names it.
  Revoked agents and mandates nobody removed are removed by the retention as the system
  (actor `system`, ID `retention`) once no entry refers to them; their data goes with a
  later run, after that entry expired too, because a removal entry refers to the digest of
  the last version (SPEC-v0 section 9.3). One a human removed is not recorded again.

## 6. Onboarding agents

Two ways, both standard OAuth, both require a confirmation inside the household:

**a) Browser-capable agents** (Authorization Code + PKCE, OAuth 2.1)
- The agent discovers Home-Mandate via Protected Resource Metadata (RFC 9728) and
  Authorization Server Metadata (RFC 8414), as specified by MCP.
- Client identification via Client ID Metadata Documents (CIMD). Open dynamic client
  registration is **off**.
- The human signs in with their Home Assistant account (HA as identity provider via its OAuth
  for external applications) and picks the mandate for the new agent: a mandate template
  that becomes the agent's mandate. Each template shows in plain words what it allows,
  where it asks and what it never allows.
- Only HA administrators may admit agents: active, and the owner or in `system-admin`, the
  rule of the UI (section 11, U2), not `is_admin` of `auth/current_user`.

**b) Agents without a browser** (Device Authorization Grant, RFC 8628) – the "pairing code"
- The agent requests a code and displays it.
- The human signs in at `/pair` (HA account, administrators only), enters the code and picks
  the mandate template.

Agent, mandate and first tokens are created in one transaction when the agent redeems the
human's decision; codes, pairings and browser sessions live in memory only.

**Reconnecting after an emergency stop (issue #22, SPEC-v0 section 11.3).** The emergency
stop blocks requests and leaves tokens valid, so that agents carry on after it is lifted and
can tell during it why they are refused (`denied: emergency_stop`; refresh tokens rotate as
usual). Who suspects a stolen token also revokes all access with it
(`agent.Store.WithdrawAllTokens`); lifting the stop restores none of those. An agent that signs in again
brings only its OAuth client ID, which several agents share (every Claude Desktop with
`mcp-remote`). So the consent page and the pairing step (the `/pair` page and the UI) offer
"Reconnect an existing agent" only for the active agents admitted with the same OAuth
client (`agents.oauth_client` equal to the client ID, `client_verified` equal) that hold no
valid token (no unrevoked, unexpired access token and no unused refresh token), with their
mandate and admission date. Nothing is preselected; admitting a new agent stays the
default, in its own form. Choosing an agent is checked again against the offer and, when
the code is redeemed, in the transaction that issues the new tokens
(`agent.Store.ReconnectTx`): same client, still no valid token, not revoked, no emergency
stop, actor a human. The agent keeps its client ID, mandates and history; the withdrawn
tokens stay invalid; `agent.reconnected` records the human. The UI shows agents without a
valid token as "Not signed in"; leftovers are revoked and removed in one step.

**Mandate templates.** A template is a mandate without principal, agent, issue times and
validity; admission fills them in.
- **Base templates** ship with Home-Mandate, so a new installation can admit an agent at
  once: `hm-read-only` (reads everything), `hm-light-climate` (reads everything, switches
  lights, sets temperatures, moves covers such as blinds; garage doors, gates, doors and
  covers without a class are the category `gate` and not included) and
  `hm-voice-cautious` (as `hm-light-climate` without covers, locks only with approval,
  never cameras or disarming the alarm). They cannot be
  changed or removed, only used, loaded into the editor and saved under a new name, and
  hidden: a hidden base template is neither offered nor accepted at admission. Names
  starting with `hm-` are reserved for them.
- **Approvers as a placeholder.** In a template, the approver `$approvers` stands for the
  human who admits the agent (if they are a person with a login of the sign-in source,
  gateway step 6b; the command line is none) plus every approver set up in Home-Mandate,
  without duplicates; admission replaces it. Without anyone to put there, admission is refused. A
  mandate never contains a value starting with `$`: storing one is refused, so no mandate
  can exist that nobody may approve. The placeholder is Home-Mandate's for now; a template
  format of the specification is planned to take it over unchanged.
- **Who may approve, shown at admission.** The consent page and the pairing step in the UI
  (`GET api/templates/{name}/approvers`) list, for each template, the people its approvers
  will be (the placeholder expanded for the signed-in human, and approvers named in the
  template) with names from Home Assistant, mark who has no channel, and warn when nobody
  can answer the ordinary or the critical requests the template's rules can lead to
  (critical per the vocabulary; resources the household marks as critical are not known
  at that point). Home-Mandate's own Home Assistant user never counts; when Home Assistant
  cannot be asked, reach is shown as unknown, never as reachable. The warning never blocks
  the admission.
- **Next steps after the admission (#35).** Both ways to connect end with the same view:
  the agent, its mandate, and the next steps (check the mandate, approvers, a first request
  such as asking for its permissions). The browser sign-in page watches the agent list
  (`agents.changed`) and shows an agent admitted through it while the page is open; agents
  there before and agents paired by code are not shown there. Whether approval requests of
  the stored mandate reach anyone comes from `GET api/mandates/{id}/approvers`, computed
  like the preview above from the lists the mandate keeps; unknown is never shown as
  reachable.
- Templates of the household are edited in the UI (Mandates → Templates) with the mandate
  editor and its preview; changing one names the version it started from, as for
  mandates.
- **Audit.** Every template stored (new or changed), removed, hidden or shown again is a
  `template.changed` audit entry with the human as actor (the UI user, `local-admin` on the
  command line), the template's name and digest (SPEC-v0 section 3.2, over the stored
  template) and, for a change, the digest it replaced; never its content. Adding someone
  to the approvers or removing them is an `approver.changed` entry with their user ID;
  changing their channels is a local setting. Both are written in the transaction of the
  change: a change that cannot be recorded is not made, and a save that changes nothing
  records nothing.

**Tokens:** opaque random values (256 bits), stored in the database only as a hash.
Access tokens 10 minutes, refresh tokens 30 days with rotation and reuse detection (reusing an
old refresh token revokes the whole chain, unless it comes within 10 seconds of its rotation:
then it yields another pair in the chain, for clients that retry or refresh concurrently).
Tokens are bound to the Home-Mandate resource
(Resource Indicators, RFC 8707).
Revoking an agent or the emergency stop takes effect immediately, because the token and
the stop are checked on every request.

## 7. Approval requests ("ask")

- Reading with *ask* (issue #46) is asked for like an action: the request says that the
  agent wants to read the state, never shows the state and keeps none in the journal. One
  confirmation covers one read; there is no replay window for reads, a repeat while the
  request is open attaches to it. After the confirmation the same checks as before an
  execution run (emergency stop, token, mandate, availability, validity), then the state is
  read from the directory, recorded as executed with the approval, and returned:
  `get_state` gives it directly within the wait, otherwise `approval_status` gives it in
  `read`, and only while reading is not denied now (a mandate revoked or changed meanwhile:
  `denied: mandate_changed`). The state is kept only in memory with the request's result (15 minutes); after
  that, or after a restart, `approval_status` answers `failed: result_gone` and the agent
  reads again, which asks again. Devices whose read is *ask* stay out of `list_devices`.
  A read and an action share what is per agent and device: at most one open request (an
  open read refuses an action on the device with `approval_pending`, and the other way
  round), the wait after a refusal, and the agent's two open requests.

- Sent via `notify.mobile_app_<device>` (nothing else: the Home Assistant client, the
  adapter's check of every channel the approvers store takes, and `approver add` refuse
  other notify services, which could reach people who are no approvers) to every device (up to 5) of the approvers selected
  in the settings: phones, tablets, the Companion App on a Mac. Each device has its own switch
  for critical requests; critical requests go only to devices where it is on. The UI
  proposes on only for iOS devices of the person themselves and off for everything else
  (Android, the Mac app, unknown or someone else's devices: no unlocking, see below).
  Switching it on without that proposal, or for answering in the UI, needs a confirmation;
  so does a change after which critical requests would reach nobody.
- Reach is reported per kind of request and channel: by push to a device, only in the UI
  (seen only while Home-Mandate is open), or not at all. The settings warn when a kind of
  request reaches nobody by push.
- Action identifiers contain a random nonce (128 bits): `HM_APPROVE_<nonce>`, `HM_DENY_<nonce>`.

### Which phone a service is

An approver's phone is stored as a channel of the Home Assistant adapter: the notify
service as its address and, since migration 0028, the ID of its device in Home Assistant's
device registry as its binding (`platform.Channel.Binding`, opaque to the core; the version
of the approvers ignores it, so binding a device changes no version). Issue #297:

- **A phone is a device of the Companion App:** a device of the registry with a
  `mobile_app` identifier. Devices of other integrations never count, whatever their
  names. Its notify service is the one Home Assistant derives: `mobile_app_` and the slug
  of the name the app registered (`name`, not the name a user gives the device in Home
  Assistant, `name_by_user`, which changes no service). `internal/hass/slug.go` does what
  Home Assistant 2026.9's `slugify` does: python-slugify's steps (apostrophes to
  separators, NFKD with its order of combining marks, the transliteration table of
  text-unidecode, HTML entities decoded as python-slugify decodes them, named, decimal
  and hex, generated quotes removed before a comma between digits goes), with tables
  generated from Home Assistant's image by `tools/hassslug` and checked against a corpus
  of 3000 names Home Assistant derived. Every name is derived, in time linear in its
  length; characters without a text (emoji and other characters outside the Basic
  Multilingual Plane without a decomposition) drop out, as in Home Assistant. A phone
  whose derived service Home Assistant does not offer (`get_services`) is not trusted
  (`unsupported`), and it blocks the services with the same letters and digits.
- **Bound at the first resolution only (F5):** a stored device without a binding (stored
  by 0.1.x, or by `approver add`, which runs without Home Assistant) is bound at its first
  resolution after it was stored (for devices of 0.1.x the first start after the update)
  if exactly one phone derives its service, logged as "approver's device bound" with the
  binding. If no phone or more than one may have it then, the device waits for an
  administrator's choice for good (`needs_choice`, stored in migration 0028): it is never
  bound by itself later, a warning names the state and the registry ID of a phone in the
  way. A resolution the adapter could not answer (in five seconds) does not count. Of
  two lists that resolve a device at the same time one stores its result, and the other
  takes what is stored.
- **While Home Assistant starts** its registry is complete, but the notify services of the
  phones may not be offered yet. Every read therefore asks for the state first
  (`get_config`; a read of which any part fails is none). Until Home Assistant has started
  an unbound device is `unknown`, which is no resolution: nothing is stored or marked. A
  bound phone whose service is not offered yet is `unknown` too, without a warning per
  phone; one whose service is offered and unambiguous is sent to. While it starts the
  gateway looks again every 5 seconds by itself, and 30 seconds after a read that failed
  on a connection.
- **A changed phone is not followed (F3):** the registry ID alone does not prove whose
  phone it is. When a bound phone derives another service now (renamed in the app, or
  otherwise changed), its device is `changed`, with the new name; nothing is sent to it,
  neither to the stored nor to the new service, the stored device stays as it is, and the
  gateway warns once with the approver, the binding and the old and the new service. A
  phone whose service changes is not trusted until an administrator chooses it again:
  saving the candidate stores the new service with its binding. The state is found anew
  each time: a phone that has its stored service again (renamed back) is `ok` again.
- **Checked before every send (F4):** `hass.Push` sends only to a bound channel and checks
  the phone again before every message and every clearing (requests, sending again, the
  journal's notices after a restart, the certificate alarm and its confirmation, test
  notifications, checkpoints) against a view of the registry and the notify services that
  is at most 30 seconds old (5 seconds if Home Assistant was starting or a phone's service
  was not offered: a service registered later fires no event of the registry), shared by
  callers at the same time, dropped at every `device_registry_updated` event and every
  reconnection (again once the subscriptions are back). No caller gets a view older than a
  change: if one came in during the read, it reads again, with growing pauses, and fails
  after 10 seconds. Nothing is sent, and a warning
  "nothing sent to the phone" with the service, the reason, the binding and the registry
  ID of a phone in the way (`blocked_by`, never a name) is logged, unless the state is
  `ok`. The journal's rows of 0.1.x have no bindings: their notices after the update take
  the binding the approver's device has after its first resolution; if the approvers
  cannot be read, that is logged. A clearing refused because the device is not reachable
  is tried as often as any other, then given up with one log line; a refusal because the
  phone could not be checked (`platform.ErrUncheckedChannel`: state `unknown`, or the
  registry not read) uses up no try.
- **States in the API:** every stored device carries its state, its `binding` (opaque, left
  out if there is none) and the phone's name as Home Assistant shows it, null if there is
  none or the contract refuses it (`platform.CheckCandidate`: too long, not UTF-8): `ok` (sent to), `missing` (the bound phone is gone or
  disabled), `ambiguous` (another phone has or may have the service; `blocked_by` is the
  registry ID of one), `changed` (the bound phone has another service now, also one
  Home-Mandate does not send to), `no_device` (no phone has the service), `unsupported`
  (Home Assistant does not offer the phone's service), `needs_choice` (no binding, and its
  first resolution found no single phone), `unknown` (the adapter could not be asked, or
  Home Assistant is still starting).
  Only `ok` counts as reachable by push in the reach and the admission's preview;
  a device that is `unknown` makes the reach unknown, never reachable, if nothing else
  (another device, the UI) reaches the person; the settings say that the devices cannot be
  checked and count the person as not reached, since nothing is sent to them. A list whose caller went away says nothing about the
  adapter: no warning, nothing stored. A service several phones may have
  is offered once as a candidate, marked `ambiguous`, without owner or suggestion, and
  cannot be chosen. The test notification tells each device's state and whether it went
  out, and if none did, why (`not_reachable`, `delivery_failed`).
- **Only a choice changes a phone:** a candidate that can be chosen carries its `binding`
  (opaque). In a change (`PUT api/approvers/{id}`) a device takes `service`, `critical`
  and optionally `binding`, nothing else. Without `binding` a device the person has stays
  exactly as it is stored, binding and mark included, whatever has its service now and
  also if nothing has; only `critical` changes. A device the person does not have yet is
  added as its candidate, with the candidate's phone. With `binding` the administrator
  chooses the phone: it must be the one the candidate has now, else a conflict. It
  replaces another phone stored for the service only if that device is `missing`,
  `changed` or `needs_choice` (a replacement phone of the same name); otherwise, e.g.
  while it is `unknown`, the editor's view is stale: a conflict. A replaced phone is
  logged at info with the old and the new binding, never with a name. One phone is stored
  once per person. The settings send the candidate's `binding` with every choice. A phone
  chosen in a device's place is one change that leaves the old device out: with the same
  phone (`changed`, "Use again") `critical` stays, with another one it starts as for an
  added device. If the changed phone now has the service of another device of the person
  that is `missing`, the same change leaves that one out too; both have to be as they were
  when the question was asked.
- **Looked at after changes:** after a change of the registry and after each connection
  the gateway lists the approvers (at most once every two seconds), so that devices are
  bound and turns for the worse are warned of before the next request. Each device that
  turns bad is warned of once; an adapter that cannot answer once until it answers again.
  A read after a change that misses a phone's service is followed by four more looks, about
  5, 15, 35 and 75 seconds after the change, until no service is missing: Home Assistant
  registers the service of a new name after the name, without an event. The end of the
  connection ends them, and a new change starts them anew; a phone that never gets a
  service causes no further look.
- **Told to the UI:** a look that finds another state, name or binding of a device than
  the look before publishes `approvers.changed`. So do other phones to choose: a new one,
  one that is gone, or a renamed one under its new service or name; also while no approver
  has a device, since the settings offer them at any time. They are not looked at only while
  a device is `unknown` and none waits for a phone. A look that fails changes nothing of what
  was seen and is repeated after 15 seconds, without a connection only by the next one. The
  settings then read the list again and keep an
  open question or choice. Reading the list publishes nothing, or the two would go in
  circles.
  The first look after a start may publish once. The status holds no reach, so
  `system` is not sent.
- **Home Assistant gone:** `GET api/approvers` needs it for people and phones and answers
  503. The settings then keep the list last read with every device as `unknown` and reach
  by push as `unknown`, and offer nothing to choose. When the connection ends or is back,
  `system` and `approvers.changed` come; a list that still fails is read again after 2
  seconds, then ever less often, at most every 30, and so is a first load that failed.
  A `PUT` that stored its change answers 204 if the list cannot be read after it, for which
  it waits at most three seconds; the settings then show the change on the list they have,
  with the person's devices as `unknown`, until a read works (#314).
- **No audit event (F8):** binding, the need of a choice and refusing are logged only.
- Handling of the `mobile_app_notification_action` event: the Home Assistant adapter reads
  it as an answer (`hass.Answers`: the button and `context.user_id`, as sent); the nonce must
  be open and the user must be an approver; otherwise the answer is discarded and logged.
  An answer with an open nonce from anyone else (also Home-Mandate's own HA user, no user,
  an adapter the request did not go out over, or no login of the gateway's sign-in source
  of an approver: another adapter with a user ID that looks like the approver's) ends the
  request as `invalid_response` and warns the approvers (decision W8, 2026-10-02; S5-F4,
  S6-F4); an answer from no login is logged with `reason=unknown_login`, a dismissal from
  one is ignored and logged. The adapters a request goes out over
  are recorded before sending, so a message that arrived although its sending reported an
  error can still be answered; an answer over another adapter is logged with the adapter
  and `reason=adapter_not_used`, both as plain terms or `unknown`. The confirmation of a
  certificate acknowledgement holds the same rules and ends unconfirmed.
- A tap on the notification (issues #49, #53) opens where the request can be answered:
  `data.url` (iOS) and `data.clickAction` (Android) are the request's own page in direct
  mode (`<public URL>/ui/requests/<request ID>`, section 12), in the app the panel with
  the request in its route (`/app/<slug>/requests/<request ID>`, the slug from the
  Supervisor's `/addons/self/info`; `/app/<slug>` opens also when the panel is not in the
  sidebar, `/hassio/ingress/<slug>` does not), and absent otherwise. Home Assistant's
  frontend loads the UI at the Ingress address alone and hands the rest of the route to an
  app that subscribes (`home-assistant/subscribe-properties`); the UI follows it only from
  its parent window of the same origin and only to a well-formed request ID. The link carries at most the UI's random request ID, which is no secret
  (the page checks who opens it), and never the nonce; answering in the UI needs the UI
  channel as everywhere. On Android the notification is `sticky`, so a
  tap does not dismiss it. When the Companion App reports it cleared
  (`mobile_app_notification_cleared`, Android only) while the request is open, the same
  notification (same tag, same buttons) is sent again after 5 seconds, once per request
  and person, only to the devices that had it, and only if the request is still open then:
  pressing a button also clears it, and the answer ends the request first. The
  notification itself keeps the nonce in memory for that; it is never stored or logged.
- On iOS, `authenticationRequired: true` is set (unlocking required). Android and the
  Companion App on a Mac have no such step: whoever has the unlocked device can answer.
- The "reason" supplied by the agent is explicitly marked in the message as the agent's claim,
  not as a fact. The message also shows the service data that will be executed, and when
  the alarm is armed the mode (`mode=night`; the agent must name one), which is
  part of the service, not of the data; the UI shows the same.
- Timeout: the mandate's `approval.timeout`, capped by `HM_APPROVAL_TIMEOUT` (default
  2 minutes, at most 10) → `deny`; the agent's call waits only `HM_APPROVAL_WAIT` of it
  (below). Every nonce is valid
  exactly once and lives only in memory (as a hash); the request itself is also in the
  approval journal (below).
- **Notification tag:** every request's notifications carry a Companion App `data.tag`, a
  random value of its own (`hm_request_…`, neither the nonce nor the request ID). However
  the request ends (answered on any channel, timeout, invalid answer, revocation,
  emergency stop), the gateway sends `message: clear_notification` with that tag to every
  device the request reached, which removes the notification and its buttons on iOS (app
  2021.5 or later) and Android; the Companion App may need to have been used recently for
  that (a platform limit), and Home-Mandate never sends critical notifications, which iOS
  would not clear. Clearing runs in the background, so an approved action does not wait
  for it; failures are logged. On a stop the gateway waits up to 2 seconds for removals
  still being sent before Home Assistant's client stops.
- **Waiting of the agent (decision 2026-10-10, issue #27):** clients cut tool calls off
  long before the timeout (Claude Desktop reportedly after about 60 s, also through
  `mcp-remote`; remote connectors after about 4 minutes), and the MCP Tasks extension has
  no client support yet. Therefore the request is **decoupled from the tool call**:
  - `approval.Service.Start` enters, notifies and returns; the request ends only by an
    answer, its timeout, a revocation, the emergency stop or a withdrawal, never with the
    context of the agent's call (an abandoned or cut-off call leaves it open).
  - The gateway follows every request in the background (`mcp.follow`) with a context of
    its own: when it ends, the outcome is recorded and, after a confirmation, the checks
    below run and the action is executed **once, when the confirmation arrives** (SPEC-v0
    11.1 item 5), journal `executing` first as below; never when the agent fetches the
    result.
  - `perform_action` waits for the outcome at most `HM_APPROVAL_WAIT` (app option
    `approval_wait_seconds`, 5–55 s, default 45; a request whose timeout is shorter ends
    within the call). An answer within it gives the result as before (the call also waits
    for an execution that started within it). Without an answer the agent gets a normal
    result (no error), `{"status": "pending", "approval_id", "open_until", "next":
    "approval_status", "poll_again": true}`, whose text begins "NOT EXECUTED YET", tells the
    model not to report success, and says in short imperative words to keep calling
    `approval_status` with the approval ID until the status is no longer pending or
    `open_until` has passed (each call waits up to the bound), and not to call
    `perform_action` again. Every pending answer of `approval_status` says the same and has
    `poll_again: true`; a final one has no `poll_again`.
  - `approval_status(approval_id)` waits up to the same bound and returns what
    `perform_action` would have: `executed`, the refusal as the same error (e.g. `denied:
    approval_rejected`), or `pending` again. The exact result stays in memory 15 minutes
    after the end; after that, and after a restart, the journal answers for 24 hours
    (`executed`, `denied: <reason>` derived from the stored approval and result,
    `failed: outcome_unknown`, `denied: approval_interrupted`).
  - `approval_cancel(approval_id)` withdraws an open request: `cancelled`, `cause:
    withdrawn`, `denied_by: approval`, notifications cleared, journal ended. It is no answer
    (SPEC-v0 11.1 item 4); a request already answered or ended keeps its outcome
    (`conflict`).
  - The **approval ID** (`apr_` + 128 random bits) is a value of its own, neither the
    nonce, the UI's request ID nor the tag; it is stored in the journal (`agent_ref`) and
    found only together with the agent's `client_id`, so only that agent, with a valid
    token, can use it. Unknown, foreign and expired IDs give the same `not_found`.
  - A request counts towards the limit of 2 until it **ends** (the follow releases it once
    the outcome is final), not until the call returns; a third is denied without asking
    anyone. After a restart nothing is open (recovery), so the count starts at 0 as the
    journal does.
  - Status and cancel calls are **no actions** (SPEC-v0 section 9.2: `decision` is for
    requests to act): no audit entry, not counted towards `max_actions_per_hour`; they are
    limited to 120 per hour per agent together (`rate_limited`). A withdrawal is recorded
    in the decision entry of the request it ends.
  - A pending result has `phase: waiting` (nobody answered) or `phase: answered` (an
    answer came within the wait but the execution took longer than the 10-second grace);
    the text of the latter says the request was confirmed and is not finished yet, never
    that nothing has happened.
  - The daily token purge keeps expired tokens for the approval timeout plus 15 minutes,
    so that the token of an open request is still there for the check below.
  - The check after a late answer asks whether the token that made the request still
    counts (`agent.Store.StillAuthorized`): not revoked (token, family, agent), no
    emergency stop, same resource. Its expiry after 10 minutes does not count (decision
    2026-10-10): access tokens live 10 minutes, a request up to 10 minutes plus the
    agent's polling, and a confirmation given after the agent stopped polling must still
    execute once; expiry limits how long a stolen token can be used for new requests, not
    whether a request made with a valid token may finish. Every revocation still stops it.
  - **Shutdown:** `mcp.Gateway.Close` first closes the door (`approval.Service.StopAnswers`,
    under the lock answers are taken with): from then on an answer on a phone or in the UI
    is discarded and logged like one to a request that is no longer open. It then waits (5
    seconds, while Home Assistant's client still runs) until every request that was
    answered before is settled, executed after a confirmation. Requests still open are
    recorded at the next start as `cancelled`/`interrupted`, which then is true: nobody's
    answer was accepted (SPEC-v0 11.1 item 8). An execution still under way when the
    process ends becomes `outcome_unknown` at the next start.
  - **Recording before executing (SPEC-v0 section 9):** nothing is dispatched to Home
    Assistant before its intent is durable. For a confirmed action the journal row in state
    `executing` is the intent; a direct action (an `allow`) enters `execution_intents`
    (`internal/intent`) and is committed before the call, and the log has to accept the
    entry in a transaction that is rolled back (`audit.Log.Recordable`). The call itself runs
    outside any transaction. Home Assistant answers when the device is done, and every
    transaction takes the database's one write lock: a call inside one would hold up every
    other request and the emergency stop. The stop is read once more right before the call,
    without that lock. The entry that records the result,
    `executed` or `failed`, deletes the row in its transaction (`audit.Entry.Also`). At
    start, before the gateway exists, every row left by a previous process is recorded as
    `failed`/`outcome_unknown` and deleted, each with its entry in one transaction, so a
    crash during the start leaves no duplicate. A `read` has no intent: it changes nothing
    and its entry is written in the transaction that returns the state, as before.
  - **One command per device, checked right before the call** (`mcp/recheck.go`): a
    command waits for its device's turn (one command per device at a time, whichever
    agent; at most the call timeout of 10 seconds, and one waiting command per agent and device), then
    the emergency stop, the token, availability, the clock, the mandate, the device
    (removed or renamed, or another device under its ID, told by the identity:
    `failed`/`not_found`, direct or confirmed; for a confirmed request
    another category or newly critical: `approval_stale`), the household's temperature unit
    (changed: `failed`/`temperature_unit_changed`, the agent gets `unavailable`, direct or
    confirmed) and for a confirmed request the state that was shown are checked again, with
    reads bounded by 5 seconds. A direct command whose device changed its category meanwhile
    is refused (`mandate_changed`), never sent on the decision for what the device was. A
    command that gets no turn sends nothing and is `failed`/`device_busy` (an agent that may
    not read the device gets `failed: not_executed`); one whose agent gave up while it
    waited for its turn or for its idempotency key, or after the checks but before the
    command was written to Home Assistant, is `failed`/`abandoned` (once written:
    `outcome_unknown`); a failure of the call itself is kept like a denial while the log
    cannot be written.
  - **Denied by the audit log:** when the intent or the entry cannot be written (disk full,
    read-only storage), the action is not executed and the request is recorded as `denied`
    with `denied_by: audit` and the cause as `error`: `log_unwritable`, or
    `journal_unavailable` when the journal row of a confirmed action could not be marked
    `executing` or ended (the row is its intent); the agent gets `unavailable`. A denial the
    log cannot take yet is kept in memory, at most the newest 64, oldest first; a new denial
    waits behind the kept ones, so that they are written in order, and one flusher writes
    them before the next entry that succeeds, outside the queue's mutex, so a slow write
    blocks no other request. A kept denial whose row or intent cannot be ended in its
    transaction is written without that and the row or intent ended on its own; one the log
    refuses as invalid is dropped and logged, so nothing blocks the ones behind it. The
    oldest denial beyond the bound is lost, its intent ended if that still works; a denial
    still kept when the process ends gets one more attempt in `Close`, and whatever is lost
    is recorded at the next start as `outcome_unknown` from its intent, conservative but
    not an execution. Denials by authentication, the emergency stop and the rate limit come
    first and keep their `denied_by`. Only the journal of a request that reached nobody or
    could not be read before the decision still answers `failed`/`journal_unavailable`:
    that is not the log.
  - The HTTP write timeout of the MCP listener is the agent's wait plus 10 seconds of grace
    plus 30 seconds (85 s by default), no longer derived from the approval timeout.
  - **MCP Tasks:** a client that declares the extension would get a task bound to the
    same waiting request instead of the pending result (`mcp.await`); not built.
- **Repeated requests (issue #27, part C):** clients give up after about a minute and
  call again (observed with Claude Desktop: two requests, both confirmed, the light
  switched twice). The gateway cannot see that a client gave up, only that the same thing
  is asked again. The fingerprint of a call is the digest of the command the core decided
  (`params_digest`: entity, category, action and the parameters in the vocabulary's names
  after the parameter check, RFC 8785, SHA-256; not the identity), so `50` and `50.0` or
  another key order are the same call. A number counts in whole steps of the vocabulary's
  unit, as in the specification: 21.5 degrees is `2150`, a volume level of 0.4 is `40`, so
  the canonical form holds integers only. Up to v0.1.6 it was the digest of Home
  Assistant's service call (domain, service, entity, data); FuzzFingerprint holds that the
  same calls are the same under both. At the update to the first version with commands,
  keys and journal rows of the previous version name other calls once: a repeat with an
  old idempotency key is `idempotency_conflict` (nothing sent), and an old confirmation is
  not replayed: the call is checked and, if needed, asked anew. The checks
  and the creation of a request run under a lock per agent and device (and per idempotency key),
  so concurrent identical calls make one request. The device locks are a fixed set of 256,
  chosen by hash; a key lock is one per exact key of an agent (`mcp/locks.go`), kept only
  while a call holds or waits for it, so agent-chosen keys neither share a lock nor make
  the set grow beyond the requests under way, and a wait for it ends with the call.
  1. **One open request per agent and device:** while a request of the agent for the
     resolved device is open or executing, the same call asks nobody: it attaches to that
     request and behaves like `approval_status` of it (same approval ID, same pending
     result, the same outcome after the confirmation; one execution). Another action or
     other parameters: `denied: approval_pending`, naming the open request's approval ID,
     nobody notified. No silent replacement: the human may be tapping the old one now.
  2. **Replay window:** after a request of the agent for the device was executed after a
     confirmation, the same call within the request's timeout plus 5 minutes gets a
     normal result `{"status": "already_executed", "approval_id", "confirmed_at"}` ("ALREADY
     EXECUTED … NOT executed again"), no new request. It comes from the journal, so it
     holds across a restart. It holds only while the effect does: for an action with a
     state check, a device no longer in the target state (closed by hand, or by another
     call) is asked for again. Within the window a repeat of the same call is **not
     executed again, also for stateless actions** (script, scene, `lock.open`); a second
     execution needs the window to pass, or a human acts directly in Home Assistant. A
     request that ended `outcome_unknown` is not replayed (decision 2026-10-10): the human
     is asked again and sees the current state. A rejection, a timeout and a withdrawal are covered by the
     cooldown. The price: an intended second execution within the window is refused; it
     cannot be told from a retry ("once too few rather than once too many"); the human can
     act directly in Home Assistant.
  3. **The state that was shown (SPEC-v0 11.1 item 10):** the device's state when the
     request is made is recorded in the journal and shown in the push and the UI ("Garage
     door (closed): open"); unknown or unavailable → not shown and no check for that
     request. After the confirmation, with the other checks: the target state already
     reached → not executed, `failed`, `error: already_in_state`; the state otherwise
     different from the one shown → not executed, `failed`, `state_changed`; unchanged →
     executed. A call whose target state is reached already when the request would be
     made asks nobody: `failed`, `already_in_state`. A light has no such refusal: Home
     Assistant can report one wrongly (KNX: "off" after a restart until the actuator
     answers), and sending the same command once more does no harm; a switch stays strict,
     as a pulse relay can sit behind one. **No state oracle:** for an agent that
     may not read the device (decision `read` not `allow`) there is no such shortcut (the
     human is asked and sees the state), and a refusal by the check reaches it as the
     generic `failed: not_executed`, also through `approval_status`; the audit entry keeps
     the precise code. Only states of the category's known set (on/off, open/opening/
     closed/closing/stopped, locked/unlocked/locking/unlocking/jammed, disarmed/armed_*/
     arming/…, playing/paused/idle/…, HVAC modes) are recorded and shown; anything else
     (unknown, unavailable, a scene's timestamp) means no state shown and no check. The
     state never appears in text an agent sees. While Home Assistant is disconnected or the
     directory is being reloaded there is no shortcut and no check either (the human is
     asked; an execution then fails anyway). A rule by the state alone (`turn_on`,
     `open`, …) applies only to a call without data: a light turned on at another
     brightness is not "already on". The comparison is with the whole state (decision
     2026-10-10): a `set_temperature` is refused if only the HVAC mode changed meanwhile. This catches what layers 1 and 2
     cannot see: two agents, or someone who
     operated the device meanwhile (a garage door on a pulse relay toggles on every
     `open_cover`). Target states (`mcp/state.go`):

     | Category | Action | Already reached when |
     |---|---|---|
     | light, switch | `turn_on` / `turn_off` | state `on` / `off` |
     | light | `set` | no check: brightness and colour temperature are converted and rounded by Home Assistant |
     | climate | `set_mode` | state, as a mode of the vocabulary (`heat_cool` and `auto` are `auto`), equals `mode` |
     | climate | `set_temperature` | reading `setpoint` equals `temperature` (`temperature_f`); for a range, `setpoint_low` and `setpoint_high` both equal theirs |
     | cover, gate | `open` / `close` | `open` (a cover with reading `position` only at 100), `opening` / `closed`, `closing` |
     | cover | `set_position` | reading `position` equals the value |
     | cover | `stop` | no check (acts on every call) |
     | lock | `lock` / `unlock` | `locked`, `locking` / `unlocked`, `unlocking` |
     | lock | `open` | no check (unlatches on every call) |
     | alarm | `arm` / `disarm` | `armed_<mode>` / `disarmed` |
     | media | `turn_on` / `turn_off` | `on`, `idle`, `playing`, `paused`, `buffering` / `off` |
     | media | `play` / `pause` | `playing` / `paused` |
     | media | `set_volume` | reading `volume` (percent) equals `volume`, within 0.0001 % (the tolerance of 0.000001 it had as a level of 0 to 1) |
     | scene, script | `activate`, `run` | no check (act on every call); layers 1 and 2 protect them |

     A value setter whose attribute is missing is not "already reached"; it is still
     refused as `state_changed` if the state itself changed. The check reads the
     gateway's directory, kept current by Home Assistant's state events; it is not atomic
     with the call. Residual: Home Assistant's services are not conditional, so a device
     whose state is reported late (a pulse relay whose sensor updates after a few
     seconds) can still be toggled twice by two confirmations in that gap. Two agents
     asking the same stateless action and two confirmations run it twice (two separate
     human decisions; layers 1 and 2 are per agent; decision 2026-10-10).
  4. **What the device can do (SPEC-v0 11.1 item 11, issue #89):** before anyone is asked,
     and also for an allowed action, the entity's current state tells whether it can
     carry out the call: `supported_features` per domain (lock `open`; cover open, close,
     stop, position; climate target temperature, single or range; media player on, off,
     play, pause, volume; alarm arm modes), `supported_color_modes` for a light's brightness and colour
     temperature, `hvac_modes` for a climate mode (`mcp/support.go`, profile Home
     Assistant). If it cannot: nothing is executed and nobody asked, `failed`,
     `not_supported`, no `approval`; the agent learns what the device can do instead, an
     agent that may not read it only the bare code. `list_my_permissions` offers only what
     each device can do; the UI's device catalog keeps the whole vocabulary, so the
     editor's warnings cover what a rule permits once a device can do it (features change
     at runtime). An entity that reports nothing tells nothing and is asked as before.
  5. **`idempotency_key`** (optional argument of `perform_action`, 8 to 64 of `A–Z a–z
     0–9 _ -`): the same agent with the same key is tied to the request it named for as
     long as the journal holds it (24 hours after the end), regardless of the window:
     attached while open; once ended, its outcome **marked as earlier**: an execution as
     `already_executed` with its time, a refusal or timeout as the refusal with "(earlier
     result of <time>; nothing new was asked)"; never a plain `executed`. A new intention
     needs a new key. The key is checked and registered under a lock of its
     own, so one key for two devices at once gives one request and one conflict. The same key with another device,
     action or parameters: `invalid_params: idempotency_conflict`. A direct action (an
     allow) with a key is executed once as well (`mcp/directkey.go`, table `direct_keys`):
     the key is stored as running before the call and with its outcome after it, under the
     key's lock, so concurrent calls send once; a call refused before anything was sent
     (emergency stop, changed mandate, busy device, an intent or entry that cannot be
     written) releases the key, so the same key is a new call once the cause is gone; a repeat within 24 hours of the first call
     gets `already_executed` or the earlier answer with "(earlier result of <time>;
     nothing was sent again)". A key still running at start (the process ended during the
     call) becomes `failed: outcome_unknown`, also one claimed just before a crash whose
     intent was never stored, so nothing was sent: a deliberate choice that errs on the
     safe side. One key names one call, asked for or
     executed directly. Keys go after 24 hours and with their agent when it is removed.
     For carefully built agents, not relied on for chat clients.
  - **Audit of repeated calls:** each is a request of an authenticated agent, so it is a
    `decision` entry (SPEC-v0 section 9.2) and counts towards the rate limit; it made no
    request of its own, so it has no `approval` object (section 9.1) and is `denied`,
    `denied_by: approval`, with `error` `approval_duplicate` (attached, or tied by its key),
    `already_executed` (replayed) or `idempotency_conflict` (the UI says "This call
    executed nothing itself: …"); a call refused for want of a fingerprint is `failed`,
    `call_fingerprint` (fail closed). The same shape as
    `approval_pending` and `approval_cooldown`. The request it was tied to has its own
    entry with the approval and the execution; the specification has no field that links
    the two.
- **Approval journal (issue #27, SPEC-v0 section 11.1 item 9):** every request is a row of
  `approval_journal` (section 9). The row is written, state `open`, before the first
  notification leaves; if it cannot be written the request is denied and nobody is
  notified (`failed`, `error: journal_unavailable`). After a confirmation, right before
  Home Assistant is called and after the checks below, the row is set to `executing` with
  the answer (who, channel, when) and committed in its own transaction; if that fails,
  nothing is executed (`journal_unavailable`). Every end of a request sets the row to
  `ended` with the approval outcome and the audit result in the same transaction as the
  audit entry that records the end (for an execution: the `executed` entry, written while
  Home Assistant is called), so entry and end commit together or not at all. If ending the
  row fails inside that transaction, the entry is written again without it and the row is
  ended in a transaction of its own (both logged as errors): the journal never costs an
  audit entry. An execution stays fail closed: no journal, no call, and the refusal is
  recorded (`journal_unavailable`). States only
  move forward (`open` → `executing` → `ended`, or `open` → `ended`; database triggers).
  The row holds the request ID (the one the UI knows), agent, entity, action, the digest
  of the effective call (domain, service, entity and data in whole steps, RFC 8785, SHA-256), created and
  expiry time, the tag, the devices notified with their approver and language (as
  channels, `{"user_id", "adapter", "kind", "address", "lang"}`; rows written by 0.1.x
  name only the notify service, `{"user_id", "service", "lang"}`, and are read as phones
  of Home Assistant; a device in neither form, or one with a channel the contract
  refuses, is left out and logged, the others are told; written
  as planned, then narrowed to the devices the request reached once the delivery is
  over), and the
  agent, request, mandate (ID and digest) and evaluation of the audit entry. Never the
  nonce, a token or a credential: a journal read from a backup confirms nothing. Ended
  rows are kept 24 hours (for the outcome an agent may fetch later) and then deleted, when
  a request is opened, at start and daily.
- **Restart (SPEC-v0 section 11.1 item 9):** at start, after the audit log was verified
  and before the gateway, and so the MCP endpoint, exists, every row that is not `ended`
  is closed. An `open` row gets a `decision` entry with `approval: {outcome: cancelled,
  cause: interrupted, at: <now>}` and `result: denied, denied_by: approval`; an
  `executing` row one with the approval as recorded (`approved`, `by`, `via`, `at`) and
  `result: failed, error: outcome_unknown`. Nothing is executed, reopened or accepted as an
  answer: nonces did not survive, so a tap on an old notification is discarded and logged.
  Each entry commits together with the end of its row, so a crash during this step leaves
  no duplicate. A row whose stored entry cannot be read or is refused by the schema gets a
  minimal `decision` entry from its columns (agent `client_id`, request time = created,
  `entity_id`, action; no evaluation, no approval): `denied`, `denied_by: approval`,
  `error: approval_interrupted` for an open row, `failed`, `error: outcome_unknown` for an
  executing one. Only if even that is refused does the row end without an entry (logged
  as an error), so it cannot block the start; a database error stops the start.
  Once Home Assistant is connected, each such row's notification is
  replaced on every device it went to, under the same tag and without buttons, in the
  approver's language: "Home-Mandate was restarted … nothing was executed" for a waiting
  request, "… whether it was executed is unknown; please check the device. It will not be
  repeated" for an execution under way. Once it reached a device the notice is marked
  sent in the row. One that reached nobody is owed still (#302), until a day after its
  request ended: it is tried on every connection, once Home Assistant has finished starting,
  and after every look at a change of the phones. On a connection each open request is first
  tried once to ask again; what failed of that is tried later and may come after a notice.
  Home Assistant tells nobody that a notify service appeared: after a change of the device
  registry, while a phone's service is missing, the phones are looked at four times more
  within about 75 seconds, but a service that appears later than that, once Home Assistant
  has started, waits for the next connection or change of the phones. One attempt runs at a
  time, and it ends with the connection or the stop; each device has ten seconds. From a notice's second attempt on, the adapter is asked
  first whether the phone is reachable. Failures are a warning at a notice's first failure
  per process and a debug line afterwards. Notices deleted after the day are a warning with
  their number. A delivery whose confirmation got lost counts as none: the notice may come a
  second time, in the place of the first (same tag).
  Residual: a row that could not be ended at all (the audit log and the journal both
  failing) is recorded at the next start as `interrupted` or `outcome_unknown`, although
  it may have ended otherwise (a rejection, a refusal after the answer); conservative,
  never an execution. A crash after the first notification and before the devices
  reached are recorded leaves the planned devices in the row, so the notice may also go
  to a device that never had the request.
- After an approval the PEP checks emergency stop, token and mandate again before executing.
- **Approver fatigue:** an agent has at most 2 requests waiting, and every request counts
  towards its rate limit. After a rejection, an invalid answer or a withdrawal by the agent
  (`approval_cancel`; withdrawing and asking again would otherwise notify the approvers
  again and again; not after an end by the emergency stop, a revocation or a restart), the
  same agent may not ask again for the same device for a minute; every further one doubles
  the wait up to an hour, an approval or a quiet hour after the last wait ends it. A
  timeout starts a wait only if the agent's previous request for the device also ended by
  timeout (two in a row; decision 2026-10-10, from an acceptance test with Claude Desktop:
  the human may simply not have seen the first request, and the agent asking once more
  must reach them); a timeout after a refusal leaves that refusal's wait as it is.
  Meanwhile the agent gets `denied: approval_cooldown: you may ask again for this device
  at <time> (in <N> s); asking earlier is refused without notifying anyone`, with
  `retry_after` (seconds) and `retry_at` (RFC 3339) in the structured content of the error
  result; nobody is notified, and the refusal is in the audit log (`denied_by: approval`,
  `error: approval_cooldown`). `denied: approval_pending` gives the same when the end is
  known: the timeout of the open request for the device, or the first of the agent's
  waiting requests to time out at the limit of 2. The waits live in memory.
- **Answering in the UI (decision F2, 2026-10-02):** an approver who is a Home Assistant
  administrator may also answer in the Home-Mandate UI if this is switched on for them, and
  for critical actions only with a second, separate switch (a browser session asks for no
  unlocking). The user comes from `X-Remote-User-Id` (only from the Supervisor). The UI knows
  a separate random request ID, never the nonce. Administrator rights and settings are checked
  again at the moment of the answer; a refused UI answer leaves the request open. The first
  answer on any channel counts; the audit entry records it as `approval.via` (`push`, `ui`).
  Every person needs at least one channel; the settings show who cannot be reached for
  ordinary or critical requests.
- **A page per request (issue #53):** `#/audit/requests/<request ID>` shows one request
  with large buttons, backed by `GET /api/approvals/{id}`. Only those whose answer counts
  now (the approvers asked, less those withdrawn since) see what is to be confirmed; once
  the request is answered or has ended, everyone sees its outcome from the approval
  journal and nobody's name; an approved request is shown as approved only once it was
  executed, otherwise with the reason it was not, as in the history (issue #263); anyone else, an unknown ID and one deleted after a day get
  the same `unavailable`. Every notification that links to a request leads to this page.
- **Hint in Home Assistant (B2, off by default):** a persistent notification without any
  content of the request (no agent, device, reason or nonce) and with its own
  random ID (`hm_approval_…`, not the request ID: persistent notifications are visible to
  every HA user), removed however the request ends. It says where to answer: as an app,
  with a link to the request in the panel (`/app/<slug>/requests/<request ID>`, as the
  tap), or Home-Mandate in the sidebar while the slug is unknown; in container mode, the Home-Mandate UI, with a Markdown
  link to the request's page (`<public URL>/ui/requests/<request ID>`, issue #53) only in
  direct mode (section 12), because `/ui/` exists nowhere else. The link is the configured
  address and the request's random ID, so every HA user sees that a request waits and its
  ID, nothing else: the page shows the request only to its approvers and, once it has
  ended, its outcome to every administrator. It has no buttons. At start the gateway removes such hints a crash
  left behind (`persistent_notification/get`, only IDs of this form are touched).
- **Revocation and emergency stop (decision F1, SPEC-v0 sections 11.1 item 8 and 11.3):**
  when triggered in the running gateway (UI), open requests of the agent, or all, end at
  once, no further notification goes out and the sent ones are cleared. The audit entry
  has `approval: {outcome: cancelled, cause, at}` without `by` or `via`: `cause: revoked`
  with `denied_by: authentication` when the agent was revoked (its token no longer
  counts, checked when the request ends) or `denied_by: mandate` when only its mandate
  was; `cause: emergency_stop` with `denied_by: emergency_stop`. Older logs have such
  entries without an approval; the history shows them as cancelled with the cause they
  stand for. The command line runs in a separate process and cannot reach open requests;
  there the check after the answer (above) prevents the execution. Removing an approver in
  the UI also takes them out of open requests.

## 8. Operating modes

| | App mode (Home Assistant OS) | Container mode (Home Assistant Container) |
|---|---|---|
| Start | App from its own repository | `docker run` / Podman Quadlet with the same image |
| Access to HA | `SUPERVISOR_TOKEN`, API via `http://supervisor/core/…` | Long-lived token of a dedicated HA user, URL via variable |
| UI | Ingress on port 8099 (sign-in handled by HA) | On the MCP listener under `/ui/`, signed in through Home Assistant, when a certificate or a reverse proxy (`HM_PROXY`) and `HM_PUBLIC_URL` are configured (direct mode, section 12); otherwise none, only the command line. `HM_INGRESS_ADDR` additionally opens the Ingress listener behind an own proxy that acts as the Supervisor, at the one address `HM_INGRESS_PROXY` (E2E) |
| Data | `/data` | Mounted volume |

One image, two configuration sources. Architectures: `amd64`, `aarch64`.

**Plaintext to Home Assistant** is decided by the mode, never guessed by the client. App
mode: exactly `supervisor` (WebSocket via `ws://supervisor/core/websocket`) and
`homeassistant` (HTTP API at `http://homeassistant:8123` for the sign-in of humans, since
the Supervisor proxy does not forward `/auth`), each only while it resolves into the hassio
network `172.30.32.0/23` (Core at `.1`, Supervisor at `.2`); no other host, no literal
address, not `localhost`. Container mode: loopback only (literal loopback addresses and
`localhost`), `supervisor` and `homeassistant` are refused. The resolved address is checked
right before dialing, so DNS cannot point an allowed name elsewhere.

**Who may use the UI (decision U2, checked against the Supervisor and Core sources):**
Ingress lets every signed-in Home Assistant user reach the UI; `panel_admin` only hides the
sidebar entry. Home-Mandate therefore checks itself, on every request:
1. The peer address is the Supervisor, `172.30.32.2` (IPv4-mapped too). `X-Forwarded-For`
   and `Forwarded` are never read. Anything else gets an empty 403, the UI included. The
   address is fixed in the Supervisor (hassio network `172.30.32.0/23`, Supervisor at `.2`;
   only IPv6 and MTU of that network can be configured; Ingress connects over IPv4). At
   start the gateway also resolves `supervisor`, which the Supervisor puts into every app's
   hosts file: if it does not lead to `172.30.32.2`, the UI stays locked and an error is
   logged, so a change is noticed and never followed blindly. In container mode the one
   address of the own proxy is configured (`HM_INGRESS_PROXY`, decision U2).
2. Exactly one `X-Remote-User-Id`, in the form of a Home Assistant user ID. The Supervisor
   removes client copies of this header and sets it from the session.
3. The user is an administrator now: `config/auth/list`, administrator = active, and the
   owner or in `system-admin` (Home Assistant's own rule, except that a deactivated owner
   is none either). Since gateway step 6a the same rule holds for the consent and pairing
   pages of the authorization server (`internal/people`). The answer is kept 30 seconds
   (the authorization server asks afresh at the sign-in, the consent and the pairing); when
   Home Assistant cannot be asked, nobody is an administrator (503, fail closed).

The UI runs in an iframe of Home Assistant's own origin; an XSS in it would take over Home
Assistant's frontend. Hence the strict CSP (section 12), and other apps share the origin,
which Home-Mandate cannot prevent.

## 9. Data storage

SQLite at `/data/home-mandate.db`:
`agents`, `mandates` (JSON per schema, versioned; at most one active mandate per agent, a
revoked one stays as it was; removed ones carry `removed_at`/`removed_by`, and `purged_at`
once their data is deleted and only the tombstone is left), `tokens` (hashes), `audit_log`
(hash-chained) with its search index `audit_search`, `approvers` with their devices in
`approver_devices` (since migration 0026 a channel each: `adapter`, `kind`, `address`,
and the switch `critical`, one per person, adapter, kind and address; the phones of
before became `hass`/`push` with their notify service as address; since migration 0028 a
nullable `binding`, for phones the device registry ID, and `needs_choice` for a device
without one that waits for an administrator's choice, see
[Which phone a service is](#which-phone-a-service-is); its Down drops both columns, and
with them every binding and mark), `mandate_templates`,
`settings`, `persons` and their logins in `person_logins` (since migration 0027: a person
by ID, a login by source and subject, once each, with when and how it was confirmed:
`migration`, `sign_in`, `household`, `approver`; every approver is a person, removing a
person removes their logins, their approver entry and its devices; persons are not removed
otherwise, also not with their approver entry), `approval_journal` (every approval request from before its first
notification until a day after its end, so that a restart ends waiting ones visibly;
section 7, migrations 0016 to 0018; `agent_ref` is the approval ID the agent knows,
`state_before` the device's state shown with the request, `idempotency_key` the agent's
optional key, unique per agent).

Every connection waits up to 15 seconds for a lock (`busy_timeout`). No transaction stays
open during a call to Home Assistant (section 5), so a lock is held only for as long as
the database itself works. Marking a confirmed request as executing in the journal is
bounded to 12 seconds, so a database that stays locked fails closed
(`journal_unavailable`, nothing executed) instead of holding the action.

Further tables: `critical_entities` (the household's critical marks), the settings
`mandate_issuer` and `audit_log_id`; the key of the audit checkpoints lies in
`audit-checkpoint.key` next to the database or at `HM_AUDIT_KEY_FILE`. Only `serve` creates
the key, on its first start, atomically (temporary file with mode 0600 in the same
directory, synced, renamed); the command line never does, and `audit key` fails before
that start. The key is read only from a regular file (no symbolic link) owned by the user
Home-Mandate runs as, without access for group or others. If the log has checkpoints but
the key is missing, both refuse to run instead of creating a new key that could not
verify them.

### What Home-Mandate trusts

- **Home Assistant** for the directory (category, area, names), the clock of the host and
  the authentication of users and approvers. A Home Assistant administrator can change
  everything Home-Mandate decides on; Home-Mandate does not protect against them.
- **The data directory.** Whoever can write the database can change mandates: the digest
  shows that a stored version was altered (it then denies), but a new, consistent version
  can be written. The audit log shows such changes only up to its last checkpoint that left
  the device. Mandates signed with a key outside the device (planned) remove this trust.
  Deleting the beginning of the log is accounted for by a `log.truncated` entry, which
  needs no key; Home-Mandate therefore counts a truncation only if a verified checkpoint
  covers that entry (stricter than SPEC-v0 section 9.4). Otherwise `audit verify` fails and
  prints `first_seq` and `truncation`, the UI shows the chain broken at the first remaining
  entry, and the gateway logs an error at start; if the log has checkpoints but none
  covers the truncation, it is tampering and the gateway does not start.
  A log that an earlier version wrote and that no longer verifies only because the audit
  format changed (decision entries with the single `area` of a resource, before a resource
  had a set of areas) is archived at start-up: every entry, unchanged, goes to
  `audit-archive-<time>.jsonl` in the data directory (readable only by the gateway and
  verifiable with the version that wrote it), and the log is truncated after a checkpoint,
  with `log.truncated` and another checkpoint (actor `system`, ID `upgrade`). This happens
  only if the chain of the old entries is intact; otherwise nothing is archived and the
  gateway does not start, as for any broken log.
- **The clock.** Validity periods, time windows and the audit log follow the host clock.
  While it lies more than a minute behind the latest time in the audit log, nothing is
  decided (SPEC-v0 section 11.4): requests fail with `clock_behind`, the UI shows a banner.
  If the clock ran ahead by mistake and was corrected, `home-mandate audit accept-clock`
  sets the entries with the future times aside for this check. The retention of the audit
  log (30 days, at start and daily) counts the age back from the newest entry that is not
  a `log.truncated` or `log.checkpoint`, or from the clock if that is earlier, so a clock
  that jumped ahead does not age the log; it waits while the clock is behind (warning, the
  next run tries again) and deletes at most a tenth of the entries per run.
- **Nothing from the agent** except the requested resource, action, parameters and its
  reason, which is shown as the agent's claim.

**The Home Assistant credentials are never stored (decision U8).** In app mode Home-Mandate
uses `SUPERVISOR_TOKEN`; in container mode the token comes from the file in `HM_HA_TOKEN_FILE`
(preferred; a regular file that neither group nor others can read, e.g. mode 0600 mounted
read-only, otherwise the start is refused) or from `HM_HA_TOKEN`, which Home-Mandate takes
out of its environment once read. Nothing to encrypt in the database; a test
runs the gateway with a token and checks that no file of the data directory contains it.

## 10. Cryptography

- TLS 1.3 minimum, Go default curves including **X25519MLKEM768** (hybrid post-quantum key
  agreement, default in Go since 1.24). Built with the current stable Go version.
- Signatures (audit chain, later signed decision receipts): Ed25519 for now, behind an
  interface, so that ML-DSA can be added without breaking the format once `crypto/mldsa` is
  available in the Go version in use.
- Random values exclusively from `crypto/rand`.

## 11. Decisions (resolved 2026-10-01)

Decided by the maintainer on 2026-10-01.

1. **TLS for the MCP endpoint on the LAN.** Many clients reject self-signed certificates.
   **Decision: as proposed.** Use an existing certificate from `/ssl` (common on HA OS
   installations with Let's Encrypt/DuckDNS); otherwise only `localhost` without TLS. No
   plaintext on the LAN.

   **Addition (2026-10-08): reachable from outside behind the operator's reverse proxy.**
   Self-hosters want Home-Mandate away from home and agents in the cloud must reach it, so
   "LAN only" is no goal. Home-Mandate brings no proxy of its own; it runs behind the
   operator's (Traefik, nginx, Caddy …), configured per `docs/deploy/reverse-proxy.md`.
   Either the proxy passes TLS through (nothing changes here), or it ends TLS: then
   `HM_PROXY` names its one IP address (no range, no host name), the MCP listener may
   serve plaintext beyond loopback but answers only that address (empty 403 otherwise),
   `HM_PUBLIC_URL` must be https, the UI runs in direct mode, and the sender for per-sender
   limits and the log is the last `X-Forwarded-For` entry, never a basis for access. The
   proxy may run on another machine; the plaintext leg is the operator's choice and
   documented. Not yet in app mode.

   **Addition: certificates are renewed without a restart.** The listener takes the
   certificate for each handshake from memory and looks at the files at most once a
   minute (by content). A new pair is used only if certificate and key belong together, it
   is valid now and covers the host of the public URL; otherwise the previous pair stays and
   the error is logged and shown in the UI. If the certificate does not cover that host
   at start, Home-Mandate does not start. From 14 days before the end of validity, the
   log and the UI warn.
2. **Permissions of the HA user in container mode.** **Decision: need-to-know.** A dedicated
   HA user without admin rights; admin rights only where demonstrably required, and then
   documented here.

   Checked against the Home Assistant source code (`home-assistant/core`, branch `dev`,
   as of 2026-10-01, checking `require_admin` and `SUBSCRIBE_ALLOWLIST`):

   | Home-Mandate needs to | WebSocket command | Admin required |
   |---|---|---|
   | Read states | `get_states`, `subscribe_entities` | no |
   | Catalog (entities, devices, areas, floors, labels) | `config/entity_registry/list`, `config/entity_registry/get_entries` (the device classes of covers), `config/device_registry/list`, `config/area_registry/list`, `config/floor_registry/list`, `config/label_registry/list` | no (only modifying commands require admin) |
   | Track state and registry changes | `subscribe_events` with `state_changed`, `*_registry_updated` | no (on the allowlist) |
   | Perform an action, send a notification | `call_service` (e.g. `lock.unlock`, `notify.mobile_app_*`) | no |
   | Who the signed-in human is (direct mode and the authorization server; never their rights) | `auth/current_user` with the human's token | no |
   | Household time zone, units, language | `get_config` | no |
   | Select approvers | `config/auth/list` | **yes** – replacement without admin: `person.*` entities via `get_states` (attribute `user_id`) |
   | **Receive answers to approval requests** | `subscribe_events` with `mobile_app_notification_action` (not on the allowlist); `subscribe_trigger` as the alternative also requires admin | **yes** |
   | Who is an administrator, names of users, for the UI and the authorization server's sign-in, consent and pairing (decisions U2, D15, S6-F2) | `config/auth/list` | **yes** |
   | UI only: devices with the Companion App for approvers | `get_services` (only `notify.mobile_app_*` is used) | no |
   | UI only: neutral hint in the notification bell (F2 B2) | `call_service` `persistent_notification.create`/`dismiss` (only IDs `hm_approval_<32 hex>`), `persistent_notification/get` (cleanup at start) | no |

   Result: for the agents' requests, everything except receiving the answers to approval
   requests works without admin rights. Knowing who is an administrator (`config/auth/list`)
   needs them as well, for the UI and for admitting agents.

   **Decision (maintainer, 2026-10-01): admin user.** The sole reason is the subscription to
   `mobile_app_notification_action` for the approval answers. The alternative, an HA
   automation forwarding answers to a webhook, was rejected: the proof of who approved a door
   (`context.user_id`) must come directly from Home Assistant and not depend on an automation
   that any admin can modify.

   To keep the need-to-know principle anyway:
   - A dedicated HA user only for Home-Mandate (e.g. "Home-Mandate"), not a human's user;
     sign-in via long-lived token, which is never stored (section 9).
   - `internal/hass` sends only the WebSocket commands from the table above (fixed allowlist in
     the code); any other command is rejected before it is sent. A negative test checks this,
     and the table here is the source of the list.
   - `subscribe_events` only for `state_changed`, `*_registry_updated`,
     `mobile_app_notification_action` and `mobile_app_notification_cleared` (issue #49). Approver candidates come from `person.*`;
     `config/auth/list` is read only for the UI's administrator check and for names
     (decision B1, 2026-10-03). The UI shows the enforced list under "Why admin rights?"
     (`system.ha.commands`, generated from it).
   - The reason for the admin rights is stated in the README and in the UI when setting up
     the HA access.
   - If Home Assistant lifts the restriction (event added to the allowlist), we switch to a
     user without admin rights.

   In app mode, additionally check during app packaging which permissions the supervisor token
   (`homeassistant_api`) has on the Core API, and request only the access that is needed.
3. **Write access for non-root** to `/data` in app mode. **Decision: as proposed.** Check
   whether non-root works; if not, run as root with a read-only file system and no
   additional capabilities.

   **Checked 2026-10-02 against the source code** (`home-assistant/supervisor` and
   `home-assistant/addons`, `main` branches): non-root does not work.
   - Supervisor creates the app data directory as root with mode 0755 and bind-mounts it
     to `/data` unchanged; it writes `/data/options.json` as root with mode 0600. The app
     configuration has no option for a user ID or ownership.
   - The Let's Encrypt app copies `privkey.pem` to `/ssl` as root with mode 0600 (certbot
     default); the DuckDNS app writes key and certificate with `umask 077`.

   **Result: the image runs as root in app mode**, like all official apps. It is
   `FROM scratch` with only the binary and CA certificates (no shell, no package manager),
   requests no `privileged` capabilities, and writes only to `/data`. Dropping privileges
   inside the binary after reading the key and `options.json` remains possible later; it
   would require a restart for certificate renewal.

   **Container mode runs without root** (v0.1). The image sets no `USER`, since the
   Supervisor would run it as that user too and the app configuration cannot change it;
   the operator sets the user instead (`user: "65532:65532"` in `docs/deploy/compose.yaml`).
   The data directory belongs to that user, the token, certificate and key are readable by
   it; port 8765 needs no privilege. The store's checks stay as they are (directory owned
   by the process's user and not writable by group or others, database, WAL and
   shared-memory files regular with mode 0600); a data directory of another user, as left
   by a container that ran as root, stops the start with `chown -R UID:GID` of the data
   directory, and an unreadable token, certificate or key with the UID and the `chown` to
   run. Started as root in container mode, Home-Mandate logs a warning. The E2E suite
   runs the release image unprivileged.
4. **App configuration format.** **Decision: as proposed.** Check against the current
   developer documentation (no automatic `BUILD_FROM` since Supervisor 2026.04) during app
   packaging.
5. **Language of approval notifications.** **Decision: as proposed.** Check whether an HA
   user's preferred language can be retrieved server-side (`internal/i18n`).
   Otherwise: language from the HA system configuration (`get_config`), overridable per
   approver in the Home-Mandate settings.

   **Checked 2026-10-02 against the source code** (`home-assistant/core`, `dev`): a user's
   language is stored in the frontend user data (`frontend/get_user_data`), which Home
   Assistant returns only to that user's own connection. It cannot be read for another
   user. **Result:** the language of `get_config`, overridable per approver
   (`home-mandate approver add USER_ID SERVICE de|en`).

6. **DPoP-bound tokens (2026-11-10, issues #61–#65).** A stolen access or refresh token
   works anywhere until it expires or is revoked. **Decision: DPoP (RFC 9449), off by
   default.** The app option `dpop` (`HM_DPOP`) is `off`, `optional` or `required`.
   - **Binding per agent.** The first token an agent gets with a valid proof binds its token
     family to the key's thumbprint (`tokens.dpop_jkt`), and the agent becomes `dpop`
     (`agents.binding`). Database triggers keep both from changing back. A bound agent gets
     no Bearer token any more, also after switching DPoP off; the only way back is removing
     the agent and pairing anew. Becoming bound withdraws the agent's other unbound token
     families, and such a family is never bound at a refresh: its stolen refresh token must
     not bind it to the thief's key. A client that lost its key reconnects with the
     household's consent, with a new key and only with DPoP.
   - **One rule, one place.** `agent.Store` decides the key of every family (`decideKey`)
     and checks it on every request (`Authenticate`). The token endpoint and `/mcp` only
     pass on the thumbprint that `internal/dpop` verified.
   - **Token endpoint.** A proof needs a server nonce (stateless HMAC over a timestamp, key in
     memory, rotating every 5 minutes); `dpop_jkt` binds a code (section 10). A pairing gets
     its tokens at the human's approval, so they are bound when the agent fetches them.
   - **`/mcp`.** Our middleware runs before the SDK's Bearer middleware: `DPoP <token>`
     needs a proof with `ath`; the token then goes on as Bearer, and the store compares the
     key. A bound token as Bearer gets 401 (no downgrade). Every 401 carries a `DPoP`
     challenge besides the `Bearer` one while DPoP is offered. No nonce at `/mcp`: the
     ±60 s window and the `jti` cache cover replay without an extra round trip. The `jti`
     is recorded only after the token fitted, so nobody without a token fills the cache.
   - **End of the transition.** Bearer clients (claude.ai, ChatGPT, mcp-remote in #61) keep
     working; short access tokens, rotation and the "unbound" badge are their protection. A
     constant lists the MCP protocol versions that require DPoP (empty today); a release
     adds one once MCP makes DPoP mandatory.
   - **Limits.** DPoP stops the later use of a stolen token, not a live man-in-the-middle
     who relays requests as they happen.

7. **Certificate Transparency monitoring (2026-11-13, issue #66).** Whoever controls the DNS
   of the public name can get a publicly trusted certificate for it and sit between agent
   and home. Home-Mandate cannot prevent that, but every such certificate appears in CT logs.
   **Decision: watch the public name as RELAY-v0 section 6.7 prescribes for gateways, on by
   default** (app option `ct_watch`, `HM_CT_WATCH`). `internal/ctwatch` holds the decision
   as a pure function, tested with every case of the relay's `ct-v0.json` (a pinned copy
   until a release of the spec module carries the relay cases).
   - **What is watched.** Only the host of the public URL, when it is an https name no
     public CA would refuse (not an IP address, `.local`, `.home.arpa` and the like); the
     system status says why otherwise. A wildcard covers exactly one label.
   - **Sources.** Cert Spotter (SSLMate; one query with `match_wildcards` and a cursor, an
     optional key) and crt.sh (the name and `*.<parent>`, each certificate downloaded and
     read) every 15 minutes with a jitter, over the hardened client of `internal/netx`.
     Only the public name leaves the household. A failure or a rate limit is "unknown",
     never "no certificates"; 24 hours without any successful query ring the bell once. An
     entry whose certificate cannot be read is kept from the source's listing, without a
     key, and raises an alarm (fail closed); an unknown end of validity counts as valid.
   - **Identity and own certificates.** A certificate is the SHA-256 of its TBSCertificate
     without poison and SCT list, so a precertificate and its certificate are one (checked
     against Cert Spotter's digests of real certificates). Own certificates are recognised
     by the gateway's server key: the current one, or an earlier one for certificates
     logged (earliest embedded SCT) before it was replaced; `ct_keys` keeps that history.
     The key comes from the certificate files, or from a TLS handshake with the reverse
     proxy at its configured address `HM_PROXY`, never through DNS: whoever controls the
     DNS could otherwise answer the handshake and have their certificate taken for ours.
     That certificate must be publicly trusted for the name, so that nobody on the way to
     the proxy can answer with a key of their own.
     Without either, every certificate for the name needs an acknowledgement, and the UI
     says so. Before an alarm the key is read again, so that a renewal the gateway has not
     taken over yet raises none.
   - **Alarm.** A certificate valid now or later raises an alarm; one that expired since
     monitoring began is a past exposure. The first start of monitoring takes the place
     of RELAY-v0's pairing; its first round is one inventory with one push. The approvers
     get a push (issuer, names and validity, cleaned as untrusted text), Home Assistant's
     bell shows the alarms while they last, the UI a banner and the list in Settings ›
     Certificates.
   - **"This is mine".** An administrator asks; an approver confirms it like a critical
     request (on a device that asks for unlocking, or in the UI with the right to critical
     requests). The acknowledgement names the digest only, nothing else of the certificate,
     and the approvers are told who confirmed it. A confirmation waits in memory for the
     approval timeout; after a restart the alarm stays and can be acknowledged again.
   - **No audit entry.** SPEC-v0 has no events for this yet (home-mandate/spec#40), and new
     events need a new audit version; until then the log, the notifications and the UI
     carry it. The CAA checks and the reading of the installation in section 6.7 belong to
     the relay and come with the relay client.

**Toolchain (2026-10-01):**
- Go 1.27.5 for `home-mandate`; build image `golang:1.27.5-alpine` pinned
  by digest (Dockerfile).
- HA WebSocket client: `github.com/coder/websocket`.
- Migrations: `github.com/pressly/goose/v3` with embedded SQL files, plus own guards
  (checksums of applied migrations, no downgrade).
- UI: Node 24 LTS, TypeScript 6.0 (TypeScript 7 does not yet work with `svelte-check`).
- `internal/hass` is unit-tested against a simulated HA server; the E2E environment tests
  against a real Home Assistant instance.

## 12. Local UI

**Technology:** Svelte 5 with Vite 8, built as a single-page app and embedded into the Go
binary via `embed.FS`. Inside the household, there is still exactly one binary and no Node
runtime.

**Design:** Designs are created with Claude Design. Colours, typography and spacing are
adopted as design tokens (CSS variables) in `web/src/lib/tokens/` and later shared with the
portal and the website. Components are implemented in Svelte from the designs, not taken over
as generated code.

**Specifics due to Home Assistant Ingress:**
- The UI runs under a path that HA assigns per installation. Hence Vite with `base: './'`
  (relative paths) and hash routing (`#/agents`, `#/mandates/…`), no router that must know
  the base path at build time.
- The UI talks only to its own JSON API (`internal/api`) on the same origin.
- Ingress requests are accepted only from 172.30.32.2.

**Direct mode (container mode without Ingress):** Without a Supervisor, nobody signs the
human in for Home-Mandate, so it does so itself.
- The UI is served on the MCP listener under `/ui/` (its API under `/ui/api/`): one port,
  one certificate. It exists only with a certificate and a public URL (`HM_PUBLIC_URL`,
  `https://`), because secure cookies and `Sec-Fetch-Site` need a secure origin; without
  them there is no UI, only the command line.
- Sign-in through Home Assistant, as for admitting agents (IndieAuth, the tokens from the
  exchange are used once and revoked at once); the `state` is bound to a cookie of the
  sign-in. Only administrators get a session, and the administrator check of section 8
  still runs on every request.
- `GET /ui/requests/<request ID>` is the link of a notification (issue #53): with a
  session a `303` to `/ui/#/audit/requests/<request ID>`, without one the sign-in, which
  keeps the request in its state on the server and ends on that page. Only an ID of 32
  lowercase hex digits is a target (anything else is `404`), so the link cannot lead
  anywhere else; it is limited like the sign-in and reveals nothing about whether the
  request exists.
- Session cookie `__Host-hm_ui`: `Secure`, `HttpOnly`, `SameSite=Strict`, path `/`, 256
  random bits kept only as a hash in memory; a new ID at every sign-in. A session ends
  after 30 minutes without a request, after 12 hours in any case, on sign-out (`POST`
  with the CSRF token) and with every restart. At most 5 sessions per user.
- Headers that only the Supervisor or Home Assistant may set (`X-Remote-User-Id`,
  `X-Forwarded-Host`) are never read in direct mode. The event stream's `Origin` must be
  the public URL exactly. The page may not be framed (`frame-ancestors 'none'`; behind
  Ingress `'self'`).
- The UI shares its origin with the sign-in and consent pages of the authorization
  server; both are Home-Mandate's own pages under the same CSP, with different cookies.

**Frontend security:**
- Content Security Policy without `unsafe-inline` and without `unsafe-eval`; all scripts and
  styles as files from the build.
- No external resources (no CDNs, no third-party web fonts); fonts are bundled.
- Minimal dependencies; `pnpm` with lockfile, package install scripts disabled, updates with a
  minimum release age, JavaScript dependencies included in the SBOM.
- Svelte output is escaped by default; `{@html}` is forbidden.
- Names an agent or the platform chose (agents, people, devices, areas, phones) are untrusted.
  The JSON of the UI API hands them on as they were given; the UI cleans each one before it
  shows it (`web/src/lib/untrusted.ts`: `cleanUntrusted`, `isolate` within a sentence,
  `escapeUntrusted` for what the audit log recorded). Another client of that API has to do the
  same. Messages to phones, the agents' answers and the logs are cleaned by the server.

**Emergency stop in the UI:** The header button (and the one in the settings) opens a
dialog that says what happens, with Cancel and an explicit confirmation. The design asked
for holding a button for 2 seconds; that is replaced, because a hold cannot be done with
every way of input (switch control, voice control, eye gaze, people who cannot hold). To
keep a slip from triggering it, the focus starts on Cancel and the confirmation is armed
only after 600 ms. A click beside the dialog, Escape and Cancel cancel; the window losing
focus does not.

**Editing mandates:** The editor works on a draft and shows live what it would mean (rule
notes, the "what it may do" preview, the summary before saving). That preview is computed in
the browser with a port of the evaluation rule that passes the conformance cases of
`home-mandate/spec`; it never decides anything. What is stored is checked by the server alone, in
`internal/mandate` (`Store.Update`), whatever the UI did or did not check:
- The document must be accepted by the reference evaluator and belong to this household and
  to this mandate.
- An edit names the digest of the version it started from. If that is not the current version
  any more, or the mandate is revoked, nothing is stored (conflict): nobody overwrites a
  version they have not seen.
- A rule that allows critical actions without approval (`allow_critical`) and that the current
  version does not have in exactly this form needs the separate confirmation of the human; a
  changed or renamed rule counts as new. Without it nothing is stored.
- Every version is kept. Versions are numbered from 1 per mandate and addressed by that
  number: the digest is a hash of the content and repeats when a version brings back earlier
  content.
- Restoring an earlier version stores a new version with that version's rules, approval
  settings and rate limit; the validity (valid from, valid until) and the name stay as they
  are, as when applying a template.
- A version whose rules, approval settings, rate limit and validity equal the current
  version is not stored, whatever its metadata (author, time, the order of lists such as
  actions or approvers): applying the same template twice stores one version.
- Every version keeps where its rules came from (`mandate_versions.origin`, display only,
  never evaluated): the template, by name and digest of its content, or an edit (editor,
  command line, a rename taken over). Versions stored before have no known origin. The
  UI shows the template the rules were last taken from and whether they were edited since.
- A new mandate (admission, new mandate for an agent) is named after its agent unless the
  human gives another name; renaming stores no version. Mandates named after a template
  before keep their name; applying a template proposes the agent's name while the mandate
  still carries the name of the template its rules came from.

### JSON API and live events (`internal/api`, `internal/webui`)

The UI talks only to `api/…` on its own origin (contract: `web/src/lib/api/types.ts`).
Every request goes through: Supervisor address → user → administrator (section 8) → a
request limit per user (600 per minute). Writes additionally need `Sec-Fetch-Site:
same-origin` (browsers send it only to secure origins; without it, as for Home Assistant
over plain HTTP, the `Origin` must name the host the browser asked for, `X-Forwarded-Host`
behind Ingress, or the public URL in direct mode) and the header `X-HM-CSRF` (decision U4): HMAC-SHA256 under a key that lives
only in the process, over the user and a 12-hour period; valid in its period and the next,
compared in constant time. Bodies are JSON, at most 64 KiB, no unknown fields; errors carry a
code and at most a JSON pointer, never internal details or the value sent. There is no CORS.

- **Mandates:** edits go through `Store.Update` (base digest, U9 confirmation); a draft
  with unchanged rules only renames (no version). A new mandate from a template, an applied
  template and a pairing approval need the separate confirmation too when the template
  allows critical actions without approval. Applying a template answers `updated` or
  `unchanged` and may rename the mandate in the same transaction.
- **Changed templates:** `api/templates/{name}/usage` lists the active mandates whose
  rules were last taken from a template (whether edited since, whether up to date);
  `POST api/templates/{name}/apply` takes the template as the human saw it (its digest)
  and at most 100 mandates, each with the version the human saw. Every mandate changes
  through the same path as applying a template to one, in its own transaction, with a
  `mandate.updated` entry for the human; the answer names the result per mandate
  (`updated`, `unchanged`, `conflict`, `revoked`, `not_found`, `failed`, and `skipped`
  for mandates not started because the request neared its time limit), so a refused one
  does not hold back the others. A retry reloads the list and needs a new choice: it never
  sends a version the human has not seen. One separate confirmation covers
  every mandate that would gain a rule allowing critical actions without approval;
  without it no mandate changes. Nothing is applied in the background.
- **Approvers:** the list carries a version (a hash over all approvers and their channels);
  every change and removal names the version it is based on and is checked in the same
  transaction. The first change wins; one on an older version is refused (conflict), the UI
  reloads and says so. Nobody overwrites a list they have not seen.
- **Revocation** of an agent revokes it, its tokens and its active mandate in one
  transaction, then ends its open approval requests (F1). The emergency stop ends all of them.
- **Removal** (`POST api/agents/remove` with `revoke` and `mandates`,
  `POST api/mandates/{id}/remove`, `POST api/revoked/remove`) goes through
  `internal/removal`; an active one is a conflict unless `revoke` is set. The lists carry
  `removed_at`; the UI hides removed ones unless asked. Audit entries carry the mandate's
  name (`mandate.name`, from the row or its tombstone), not part of the chain.
- **Reconnecting in the UI pairing**: the check lists `reconnect` candidates;
  `POST api/pairing/reconnect` names the pairing and the agent and is refused (conflict)
  unless the agent is offered right now.
- **Pairing in the UI** uses the same pending grants as `/pair` (`internal/oauth`): an
  opaque `pairing_id` per request, wrong codes counted per user (5 in 10 minutes) and for
  everyone (30); a lock refuses even a correct code and names the real remaining time. An
  approval admits the agent at once; its tokens wait in memory for its next poll, at most
  until the code expires.
- **Audit log:** filters on indexed columns of the entries; the search (decision B2) matches
  the folded search text of each entry (entity, area, agent name as the UI shows it, client
  ID), written with the entry in the same transaction, plus the IDs of devices and areas
  whose current name matches, as one JSON parameter (`instr`, no `LIKE`, no variable limit).
  Folding ignores case and accents (`untrusted.Fold`); client and server clean the text the
  same way (shared test vectors). Reads have a 5-second limit. The chain is verified every
  10 minutes and on request (at most every 10 seconds).
- **Live events:** WebSocket `api/events`; the first and only message of the client is its
  CSRF token (otherwise close 4419), the administrator check is repeated every 60 seconds
  (close 4403), a `system` event every 30 seconds is the heartbeat. New audit entries are
  found by reading the log every second, so changes made on the command line (another
  process) reach the UI too. A connection that cannot keep up is closed; the UI reconnects
  and reloads.
- **Defaults** (`api/settings`: approval timeout, rate limit) are what the editor starts new
  templates and mandates with; the server stores and checks them but applies them nowhere
  itself. The bell switch is read by `internal/approval` for every request.
- **Announcements** of new and ended approval requests run in one worker, in order and
  outside the agent's request; a request answered before its announcement is not announced.
- **Embedded UI:** `internal/webui` serves the build from `embed.FS` with the CSP of
  `web/scripts/serve-ingress.ts` (a test compares them), `no-store` for the page and long
  caching for hashed assets; `licenses.txt` (the npm packages and, appended at build, the Go
  modules) is plain text with `nosniff`.

### i18n and l10n

- **Library:** Paraglide JS (inlang), supported by the Svelte CLI. Translations are compiled
  at build time, type-safe; unused messages are dropped.
- **Languages at release:** German and English. From v0.2, community translations via
  Weblate (open source, can be operated in the EU).
- **Formatting** exclusively via the browser's `Intl` APIs: date, time, relative times
  ("3 minutes ago"), numbers, plural forms, lists.
- **Time zone:** times are always shown in the household's time zone from the HA
  configuration, not in the browser's. Time windows in mandates are household local time.
- **Units:** temperature and measurements from the HA unit system (°C/°F).
- **First day of the week:** from the household's country in the HA configuration
  (`country`, delivered in the session as `household.country`) together with the UI
  language: `Intl.Locale(language, { region: country })`, `getWeekInfo()` or the older
  `weekInfo`; Monday when the country is unknown or the browser cannot tell. The language
  alone is not enough (English would mean the US, while the UK starts on Monday). Every list
  of weekdays follows it: the picker of the rule form and the rule summaries ("Sun – Tue"),
  wherever they appear (editor, preview, save summary, versions, templates). Ranges are
  computed in the displayed order. Only the display follows it: rules store weekdays Monday
  first, as that order is part of a mandate's digest; the evaluation uses the household's
  time zone and is unaffected.
- **Language selection:** order: the user's setting in Home-Mandate → browser language →
  English as fallback.
- **Prepared for other scripts:** CSS uses logical properties only (`margin-inline-start`
  instead of `margin-left`), so that right-to-left languages work later without rework.
- **Stable keys:** categories, actions and reason codes from the specification remain English
  identifiers; only their display names are translated.
- **Server texts** (approval requests, error messages): own catalogs in `internal/i18n`, same
  key conventions, also maintained via Weblate.
