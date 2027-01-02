<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/home-mandate/.github/main/profile/assets/hm-lockup-dark.svg">
  <img src="https://raw.githubusercontent.com/home-mandate/.github/main/profile/assets/hm-lockup.svg" alt="Home-Mandate – AI is coming home. Decide what it may do." width="360">
</picture>

# Home-Mandate for Home Assistant

Home-Mandate is an authorization gateway between AI agents and Home Assistant. Every agent
gets its own identity and a **mandate**: which devices it may read or control, where a
human has to approve first, and what it may never do. Approval requests go to your phone
through the Home Assistant Companion app, an emergency stop blocks every agent at once,
and every request is recorded in a tamper-evident audit log.

New here? The [guide on home-mandate.org](https://home-mandate.org/implementations/home-assistant/)
explains in a few minutes what it does and how to start; the
[Home-Mandate Specification](https://home-mandate.org/) it implements is explained there as well.

**Status: first version (0.1.6).** Expect rough edges, read the
[limits of this version](#limits-of-this-version) and keep backups.

## Why

An AI agent that holds a Home Assistant token can do everything that token can: unlock the
front door, disarm the alarm, open the garage. A prompt injection in an e-mail or a web
page the agent reads is enough to make it try. Home-Mandate keeps Home Assistant's
credentials to itself and decides every request with fixed rules outside the language
model, so no agent can talk itself into more.

## How it works

1. An agent connects to Home-Mandate's MCP endpoint (MCP over HTTPS) and signs in with
   OAuth 2.1; a Home Assistant administrator admits it and picks its mandate.
2. The agent sees six tools: list devices, read a state, perform an action, list its own
   permissions, and ask for or withdraw an action that waits for a human's approval.
3. For every request, Home-Mandate looks up the device in Home Assistant (category, area,
   critical or not) and evaluates the agent's mandate: **allow**, **ask** or **deny**.
4. *Allow* calls Home Assistant; *ask* sends a notification with **Allow** and **Deny** to
   the approvers' phones and waits; *deny*, a refusal, a timeout or no answer means no.
5. Every decision, approval and change is written to a hash-chained audit log with signed
   checkpoints.

An agent asks to unlock the front door, and its mandate says *ask*:

```mermaid
sequenceDiagram
  autonumber
  participant A as Agent<br/>(e.g. Claude)
  participant HM as Home-Mandate
  participant HA as Home Assistant
  participant P as Approver's phone<br/>(Companion app)

  A->>HM: MCP over HTTPS: tools/call perform_action<br/>lock.front_door, unlock (OAuth 2.1 token)
  HM->>HM: look up the device in its directory (category, area)<br/>and evaluate the mandate: ask
  HM->>HA: WebSocket API: notify.mobile_app_… with Allow / Deny
  HA->>P: push notification
  P->>HA: Allow
  HA->>HM: event mobile_app_notification_action
  HM->>HA: WebSocket API: call_service lock.unlock
  HM->>HM: audit log: decision, approval, result
  HM-->>A: MCP result: executed
```

The agent only ever speaks MCP with Home-Mandate; it never sees Home Assistant's
credentials. If nobody answers within 45 seconds, the agent gets `pending` and asks for the
outcome with `approval_status` ([docs/agents.md](docs/agents.md#actions-that-need-a-confirmation)).
The [overview in the specification](https://github.com/home-mandate/spec/blob/main/SPEC-v0.md#11-overview-informative)
shows which of these interfaces the Home-Mandate Specification defines and which are
choices of this implementation.

## Features

- Mandates with **allow, ask, deny** per device, area, category and action, with time
  windows, weekdays, value limits (brightness, temperature, position, volume) and a rate
  limit per hour
- Critical actions (unlocking, opening a gate or garage door, disarming the alarm, running
  scripts, activating scenes, camera snapshots) need an approval even where a rule allows
  them, unless a rule explicitly allows them without approval
- Covers count as gates unless Home Assistant's entity registry gives them a class that
  cannot close an entrance (awning, blind, curtain, damper, shade, shutter, window); garage
  doors, gates, doors, covers without a class and unknown classes are gates, and a cover's
  state cannot change that
- Approval requests on the approvers' phones (Companion app), optionally also in the
  Home-Mandate UI; cooldown after a refusal, at most two waiting requests per agent
- Emergency stop for all agents at once, revoking single agents, both effective with the
  next request; after the stop, an administrator reconnects each agent to its existing
  entry and mandate when it signs in again
- Revoked agents and mandates can be removed from the lists (one at a time or all at once);
  the audit log keeps every entry and an old mandate version is never accepted again
- Mandate templates (three built in), versioned mandates with a preview of what an agent
  may do, and a comparison of versions
- Audit log with hash chain, signed checkpoints, a daily checkpoint notification to the
  approvers, verification in the UI and on the command line, 30 days retention
- Web UI in English and German; command line administration
- Agents over MCP (Streamable HTTP) with OAuth 2.1: browser sign-in (Authorization Code with
  PKCE and Client ID Metadata Documents) or a pairing code (Device Authorization Grant);
  no open client registration
- One static binary in a `FROM scratch` image for `amd64` and `aarch64`, signed with cosign

## Installation

There are two ways to run Home-Mandate. Both use the same image.

| | Home Assistant OS app | Container mode |
|---|---|---|
| For | Home Assistant OS | Home Assistant Container (Docker or Podman Compose) |
| Install | Add this repository in Home Assistant's app store | Compose file next to Home Assistant |
| UI | Home Assistant sidebar (Ingress) | `https://<your host>/ui/`, signed in through Home Assistant |
| Access to Home Assistant | Through the Supervisor, nothing to configure | Long-lived token of a dedicated Home Assistant user |
| Guide | [docs/install-ha-os.md](docs/install-ha-os.md) | [docs/install-container.md](docs/install-container.md) |

Then continue with [docs/usage.md](docs/usage.md) to set up approvers and mandates, and
[docs/agents.md](docs/agents.md) to connect your first agent.

## Running in container mode

The complete guide is [docs/install-container.md](docs/install-container.md): the
dedicated Home Assistant user, the token file, running without root as `65532:65532`
([data directory ownership](docs/install-container.md#run-without-root)), the three ways to
expose Home-Mandate, the annotated Compose file and the
[reference of all environment variables](docs/install-container.md#environment-variables).
Error messages about file permissions point here; the fixes are in
[docs/troubleshooting.md](docs/troubleshooting.md#start-up-errors).

## Security in short

- Agents never see a Home Assistant token. They get short-lived OAuth tokens (10 minutes,
  refresh tokens 30 days, rotated) bound to Home-Mandate.
- No agent is admitted without a Home Assistant administrator who signs in through Home
  Assistant and picks the mandate.
- The decision is made by fixed rules (the reference evaluator of the Home-Mandate
  specification), never by a language model. The default is deny.
- Devices an agent may not read do not exist for it: they are neither listed nor named in
  errors.
- The UI is for Home Assistant administrators only; the check is repeated on every request.
- TLS 1.3 only; no plaintext outside `localhost`, unless you put a TLS-ending reverse proxy
  in front and name it (`HM_PROXY`, container mode).
- In container mode Home-Mandate needs a Home Assistant user with **administrator rights**.
  The only reason is that Home Assistant lets only administrators subscribe to
  `mobile_app_notification_action`, the event that carries the answers to approval
  requests. Home-Mandate sends only a fixed list of WebSocket commands
  ([docs/ARCHITECTURE.md](docs/ARCHITECTURE.md), section 11, decision 2); the UI shows
  that list under Settings → Home Assistant connection.

The threat model and how to report vulnerabilities: [SECURITY.md](SECURITY.md).

## Limits of this version

- First version. The Home Assistant OS app has seen few real installations so far; container
  mode is covered by the end-to-end tests against a real Home Assistant.
- Camera snapshots and `set` on devices of the category `other` are evaluated and logged but
  not executed: Home Assistant offers no safe way to perform them for one entity.
- An approval waits at most 10 minutes (the approval timeout setting, 30 to 600 seconds),
  although a mandate may name up to an hour. The agent's call waits up to 45 seconds and
  then gets a pending result; it learns the outcome with `approval_status`.
- A restart ends open approval requests without execution; they are recorded in the audit
  log and the notifications on the phones are replaced.
- Reconnecting after an emergency stop is offered only for agents of the same OAuth client
  without valid access, and only on the sign-in or pairing page when the agent signs in
  again; the administrator chooses the agent, Home-Mandate never matches one by itself.
- Removed agents and mandates are hidden at once; their data is deleted only once the audit
  log no longer mentions them (30 days after their last entry), not on request.
- In the Home Assistant OS app, a reverse proxy that ends TLS (`HM_PROXY`) is not available;
  agents from outside need a TLS passthrough or a port forward
  ([docs/install-ha-os.md](docs/install-ha-os.md#reaching-home-mandate-from-outside)).
- In container mode the UI needs a certificate or a reverse proxy and an `https://` public
  URL; without them only the command line manages Home-Mandate.

## Documentation

| Document | Contents |
|---|---|
| [docs/install-ha-os.md](docs/install-ha-os.md) | Install, configure, update, back up and remove the Home Assistant OS app |
| [docs/install-container.md](docs/install-container.md) | Container mode with Docker or Podman Compose, all environment variables |
| [docs/deploy/reverse-proxy.md](docs/deploy/reverse-proxy.md) | Reaching Home-Mandate from outside behind Traefik, nginx, Nginx Proxy Manager or Caddy |
| [docs/usage.md](docs/usage.md) | Concepts, first steps in the UI, approvals, emergency stop, audit log, command line |
| [docs/agents.md](docs/agents.md) | Connecting agents: Claude Desktop, Claude Code, claude.ai, other MCP clients; tools and errors |
| [docs/troubleshooting.md](docs/troubleshooting.md) | Start-up errors, sign-in, approvals, unavailable answers, rate limits |
| [SECURITY.md](SECURITY.md) | Threat model, reporting vulnerabilities |
| [docs/ARCHITECTURE.md](docs/ARCHITECTURE.md) | Architecture and design decisions (for developers and reviewers) |
| [docs/TESTING.md](docs/TESTING.md) | Test strategy (for developers and reviewers) |
| [docs/adapters.md](docs/adapters.md) | Connecting another platform: how to write an adapter (for developers; the contract is not stable yet) |
| [docs/DEVELOPMENT.md](docs/DEVELOPMENT.md) | Repository layout, development setup, checks, building the image |
| [RELEASING.md](RELEASING.md) | What is published and how it is tested; the rules are in the organization's RELEASING.md |
| [app/CHANGELOG.md](app/CHANGELOG.md) | Changes per version |

## Related repositories

| Repository | Contents | License |
|---|---|---|
| `home-mandate/spec` | Home-Mandate specification: vendor-neutral specification, schema, conformance cases, reference evaluator, test tool | CC BY 4.0 / Apache 2.0 |
| `home-mandate/ha-home-mandate` (this one) | Gateway, local UI, Home Assistant app | AGPL-3.0-or-later |

Home-Mandate embeds the reference evaluator of `home-mandate/spec` as a Go module and must
pass all its conformance cases.

## Conformance

<picture>
  <source media="(prefers-color-scheme: dark)" srcset="https://raw.githubusercontent.com/home-mandate/.github/main/marks/compatible-dark.svg">
  <img src="https://raw.githubusercontent.com/home-mandate/.github/main/marks/compatible-light.svg" alt="Home-Mandate compatible" width="96" align="left">
</picture>

Home-Mandate conforms to the Home-Mandate Specification `v0.2.0` (manifest
`conformance/manifest.json`, SHA-256
`acdcf7154a94dfd83c0ebec4657a59908c261fab70cc4463ea28f13b3a22bc94`) in these classes
(SPEC-v0 section 8.1), tested with the specification's test tool `mandate-conformance` on
every pull request and with `make conformance`. That is the state of `main`, which becomes
1.0. The v0 formats are frozen since `v0.1.0` (SPEC-v0 section 14). The reports are attached
to the release; 0.1.6, 0.1.5, 0.1.4, 0.1.3, 0.1.2, 0.1.1 and 0.1.0 conform to `v0.1.1`,
0.1.0-rc.11 conforms to `v0.1.0`, 0.1.0-rc.10 conforms to `v0.1.0-rc.5`, 0.1.0-rc.9 was tested with `v0.1.0-rc.4`, which has the same
cases, and 0.1.0-rc.8 conforms to `v0.1.0-rc.3`.
<br clear="left">

| Class | Cases | Binding |
|---|---|---|
| `evaluator` | 1044 | process (the evaluation Home-Mandate uses) |
| `selection` | 37 | process |
| `audit` | 486 | process |
| `audit-anchored` | 48 | process |
| `pdp` | 339 | HTTP (its AuthZEN endpoint) |

It does not claim the class `signatures`. It passes the 32 succession cases of that class
(SPEC-v0 section 3.5), but it does not accept signed mandates (section 7.1): it issues every
mandate itself and refuses mandates of another issuer, signed ones included. Its test
adapter therefore offers no `verify_signed`, and the test tool skips the other 97 cases. The
class follows once signed mandates can be imported.

## License

AGPL-3.0-or-later, see [LICENSE](LICENSE). The licenses of all included components are in
the UI under Settings → About → Licenses of the included packages.

### Name and logo

The license covers the code, not the name or the logo. “Home-Mandate” has been filed as a
trademark. The logo (house with key) is © 2026 Markus Mazurczak, all rights reserved; the
files are `web/public/hm-logo.svg`, `web/public/hm-logo-dark.svg`, `web/public/hm-logo-32.png`,
their copies in `internal/oauth/pages/`, `app/icon.png` and `app/logo.png`. They may be
passed on unchanged as part of Home-Mandate. A modified version under another name needs its
own name and logo (see also AGPL-3.0 section 7 e).
