# Connecting agents

How AI agents connect to Home-Mandate, how a human admits them, examples for Claude
Desktop, Claude Code, claude.ai and ChatGPT, the tools agents see and the errors they get.

`hm.example.org` stands for your Home-Mandate host. "Public URL" means the option
`public_url` (Home Assistant OS app) or `HM_PUBLIC_URL` (container mode).

## Before you start

- A public URL is set and Home-Mandate serves TLS (its own certificate, or in container
  mode a reverse proxy with `HM_PROXY`). Without a public URL, OAuth is off and no agent
  can be admitted.
- At least one approver is set up, if the mandate you will pick has *Ask first* rules
  ([usage.md](usage.md#1-set-up-approvers)).
- You can sign in to Home Assistant as an administrator from the browser you admit the
  agent with.

## How agents connect

| What | Where |
|---|---|
| MCP endpoint (Streamable HTTP) | `<public URL>/mcp`, for example `https://hm.example.org:8765/mcp` |
| Protected resource metadata (RFC 9728) | `<public URL>/.well-known/oauth-protected-resource/mcp` |
| Authorization server metadata (RFC 8414) | `<public URL>/.well-known/oauth-authorization-server` |
| Authorization, token, device authorization | `/oauth/authorize`, `/oauth/token`, `/oauth/device_authorization` |
| Pairing page for humans | `<public URL>/pair` |

The UI shows the MCP endpoint address under Settings → MCP endpoint and under Agents →
Add agent → With browser sign-in. It is shown only when Home-Mandate has a valid TLS
certificate or runs behind a reverse proxy.

An MCP client that follows the MCP authorization specification needs only the endpoint
URL: its first request without a token gets `401` with a `WWW-Authenticate` header that
points to the resource metadata, and from there it finds the authorization server.

### What Home-Mandate expects from a client

- **OAuth 2.1 with PKCE (S256)** and the resource indicator of the MCP endpoint.
- **A Client ID Metadata Document.** The client's `client_id` is an `https://` URL on a
  public address and port 443, where a small JSON document (at most 5 KB) names the client
  and its redirect URIs. Home-Mandate fetches it to show the human who the agent is and to
  check where the sign-in returns to. Redirect URIs must be `https://`, or `http://` on a
  loopback address (any port).
- **A public client.** Home-Mandate does not authenticate clients; PKCE binds the code to
  the client. The document declares `"token_endpoint_auth_method": "none"`, or declares
  another method and lists `none` in `token_endpoint_auth_methods_supported` (as ChatGPT
  does). A token request that carries client authentication anyway (`client_assertion`,
  `client_secret`, an `Authorization` header) is refused with `invalid_client`.
- **No dynamic client registration.** Home-Mandate has no open registration endpoint; a
  client that can only register itself dynamically cannot connect directly. Use
  `mcp-remote` with a metadata document (below) or a pairing code.

Tokens: access tokens are valid for 10 minutes, refresh tokens for 30 days. Every refresh
token can be used once; presenting a used one again more than 10 seconds after its first
use revokes all tokens of that admission. Within those 10 seconds, as when a client retries
or refreshes from several workers at once, it gets another pair instead.
Revoking the agent or the emergency stop takes effect with its next request. After an
emergency stop the agent signs in again as at its first admission; the administrator then
reconnects it to its existing entry (same client ID inside Home-Mandate, same mandate and
history) instead of admitting a new agent. Only active agents without valid tokens that
were admitted with the same OAuth client are offered: for a browser sign-in that is the
verified client (the same Client ID Metadata Document URL); for a pairing code it is only
the identifier the agent chose itself, which any agent can give. The pairing step therefore
says so and shows the address the request came from; the administrator's explicit choice
is what decides, and admitting a new agent stays the default. An agent whose
refresh token expired after 30 days without use is offered the same way.

## Admitting: browser sign-in or pairing code

Every agent is admitted by a Home Assistant administrator. Nobody else can admit one, and
there is no open registration.

**Browser sign-in** (Authorization Code with PKCE) for agents that can open a browser:

1. You enter the MCP endpoint address in the agent.
2. The agent opens Home-Mandate's sign-in in your browser, which sends you to Home
   Assistant (at `ha_browser_url` / `HM_HA_BROWSER_URL`). Sign in as an administrator.
3. The page **Admit an agent** shows the name the agent claims, where its identity was
   checked ("Origin checked: …"), where you return to, the **Mandate** to choose and **Who
   may approve**. Give it a name and choose **Admit**, or **Deny**.
4. The agent receives its tokens directly; Home-Mandate never shows credentials.

**Pairing code** (Device Authorization Grant) for agents without a browser, such as
scripts or local language models:

1. The agent asks Home-Mandate for a code and shows it, for example `BCDF-GHJK` (8
   letters). The code is valid for 10 minutes.
2. You enter it either in the UI (**Agents → Add agent → With a pairing code**) or at
   `<public URL>/pair` after signing in with Home Assistant.
3. Compare the client ID with what your agent shows, choose the mandate and approve.
4. The agent, which asks every 5 seconds, receives its tokens.

Limits against guessing: five wrong codes lock that session; thirty wrong codes within ten
minutes lock pairing for everyone for ten minutes. One address can have at most three
pairings waiting.

A client without a metadata document may use a plain identifier as `client_id` for the
pairing code (lowercase letters, digits, `.`, `_`, `-`, at most 64 characters). It is
then shown to the human as given by the agent and not checked.

## Claude Desktop with mcp-remote

Claude Desktop's local server entries speak MCP over standard input. The
[`mcp-remote`](https://github.com/geelen/mcp-remote) bridge runs on the same computer,
connects to Home-Mandate and does the browser sign-in. Home-Mandate publishes a Client ID
Metadata Document for it at `https://home-mandate.com/clients/mcp-remote.json`, with the
redirect `http://127.0.0.1:33418/oauth/callback` (and `http://localhost:33418/oauth/callback`).

Requirements: Node.js 18 or later on that computer. In `claude_desktop_config.json`:

```json
{
  "mcpServers": {
    "home-mandate": {
      "command": "npx",
      "args": ["-y", "mcp-remote@0.14.3", "https://hm.example.org:8765/mcp", "33418",
               "--client-metadata-url", "https://home-mandate.com/clients/mcp-remote.json"]
    }
  }
}
```

- Replace the URL with your MCP endpoint address.
- `33418` is the local port `mcp-remote` listens on for the sign-in callback. It must match
  the redirect in the metadata document; a loopback redirect may change its port but not
  its host.
- Restart Claude Desktop. The browser opens Home-Mandate's sign-in; admit the agent as
  above. The tokens stay on that computer, with `mcp-remote`.

## Claude Code

The UI shows this example under Agents → Add agent → With browser sign-in:

```sh
claude mcp add --transport http home-mandate 'https://hm.example.org:8765/mcp'
```

Claude Code then signs in through the browser as described above. Whether a given version
of Claude Code identifies itself with a Client ID Metadata Document is up to Claude Code;
the Home-Mandate test suite does not run Claude Code itself.

## claude.ai and the Claude apps

claude.ai and the Claude apps connect to custom connectors from Anthropic's servers on the
internet, not from your network. Add a custom connector with your MCP endpoint address and
admit it in the browser as above. This needs:

- **A public address that the internet reaches**, with a certificate for its name: a port
  forward to Home-Mandate's port, or a reverse proxy
  ([deploy/reverse-proxy.md](deploy/reverse-proxy.md); in the Home Assistant OS app only
  with TLS passthrough). Home Assistant Cloud does not carry the MCP endpoint.
- **IPv4.** In our experience these connections come over IPv4 only. Many internet
  connections have no public IPv4 address of their own (carrier-grade NAT, DS-Lite, common
  with cable and fibre providers); then claude.ai cannot reach your home even if IPv6
  works. We have not verified this against Anthropic's documentation; check your provider
  and your connection before you rely on it.
- A client that identifies itself with a Client ID Metadata Document (see above). If the
  consent page says "The agent could not be identified, or its return address is not
  allowed", the client's metadata could not be fetched or does not list its return
  address.
- The sign-in sends your browser to Home Assistant at `ha_browser_url` /
  `HM_HA_BROWSER_URL`, so that address must work in the browser you admit the agent with.

Approvals: the tool call waits up to 45 seconds for the answer, then returns a pending
result (see [Actions that need a confirmation](#actions-that-need-a-confirmation)). The
request stays open if the client gives up; a confirmation still executes it once.

## ChatGPT

ChatGPT connects to custom connectors (developer mode) from OpenAI's servers, with the
same needs as claude.ai above: a public address that the internet reaches over IPv4, a
certificate for its name, and `ha_browser_url` / `HM_HA_BROWSER_URL` working in your
browser. Add a connector with your MCP endpoint address, choose OAuth and admit it in the
browser. ChatGPT identifies itself with the metadata document
`https://chatgpt.com/oauth/client.json`. It refreshes its token before most tool calls,
which is expected and needs nothing from you.

## Other MCP clients

Any MCP client works that speaks Streamable HTTP and OAuth 2.1 with PKCE and a Client ID
Metadata Document. For clients without OAuth support of their own, put `mcp-remote` in
front of them as for Claude Desktop. For your own scripts, implement the Device
Authorization Grant (RFC 8628) against `/oauth/device_authorization` and `/oauth/token`
with `resource` set to the MCP endpoint URL, and show the user code to the human.

## DPoP-bound tokens

With DPoP (RFC 9449), an agent's tokens work only together with a key that stays with its
client: whoever steals a token cannot use it elsewhere. It is off by default; switch it on
with the app option `dpop` (`HM_DPOP` in container mode):

- `off`: Home-Mandate does not offer DPoP. Agents that were bound before stay bound.
- `optional`: agents whose client supports DPoP get bound tokens, all others keep working
  with Bearer tokens.
- `required`: only agents whose client supports DPoP are admitted, and Bearer tokens are
  refused.

The **Agents** page shows each agent as **Bound (DPoP)** or **Unbound**. Unbound means: a
stolen token could be used elsewhere until it expires, at most 10 minutes for an access
token; the refresh token is rotated and tied to the agent's client. An agent that was
bound once stays bound. To use Bearer tokens again, revoke and remove it and pair the
client anew.

Which clients support it: clients built on the MCP TypeScript SDK 2.2 or later with
`OAuthClientProvider.dpop()`. claude.ai, ChatGPT and `mcp-remote` use Bearer tokens today
and keep working with `optional`.

A DPoP client that does not keep its key across restarts gets a new key each time. Its
refresh token then no longer fits, and it has to sign in again, which needs your consent:
on the consent page choose **Reconnect** to keep its entry and mandate. Configure such a
client to keep its key if it can.

DPoP does not protect against someone who sits between the client and Home-Mandate and
passes the client's requests on as they happen; TLS does that. It protects against using a
token later or from somewhere else.

## The tools agents see

| Tool | Input | What it does |
|---|---|---|
| `list_devices` | optional `area`, `category`, `search`, `cursor`, `limit` | Lists the devices the agent may read (decision *allow* for `read`), with `entity_id`, name (cleaned, below), category, `areas` (the room and, if it is on a floor, the floor, whose ID begins with `floor:`) and state, one page at a time (below). The filter `area` takes a room or a floor. The first page without filters also lists `areas` (`id`, `name`, `floor` for a floor, `count`) and `categories` (`name`, `count`) of all devices the agent may read, so it can filter. |
| `get_state` | `entity_id`, optional `reason` | Returns the state of one device and only the attributes the list below gives for its category, by the names and in the units of the vocabulary (for example `brightness` of a light in percent, `current_temperature` of a climate device in hundredths of a degree, `unit` of a sensor); every other attribute stays in Home Assistant, pictures, stream tokens, code formats and who used a code among them. For category *other* the state comes only for `fan`, `vacuum`, `valve`, `humidifier`, `water_heater`, `siren`, `input_boolean`, `input_number`, `input_select`, `number` and `select`, and nothing for other domains such as `person`, `device_tracker`, `text` or `update`. A state that is longer than 64 characters or looks like an address, credentials or a key (`//`, `@`, a backslash, one long word of key characters) is left out, in `list_devices` as well; `state` is then empty. Attribute strings longer than 32 characters or with `:`, `?` or `=` and lists of more than 32 items are left out too. The name of a device is in `list_devices`, not in the attributes. For a climate device it also gives `temperature_unit` (`°C` or `°F`), the household's unit of all its temperature attributes; its `state` is the operating mode as the vocabulary names it (`heat`, `cool`, `auto`, `off`, …), not whether it is heating right now, which the attribute `action` tells (`heating`, `idle`, …). Both tool descriptions say so. If reading the device needs a confirmation (decision *ask* for `read`), a human is asked as for an action; `reason` is shown to them. Without an answer within 45 seconds it returns `{"status": "pending", …}` without a state, and `approval_status` later gives the state. |
| `perform_action` | `entity_id`, `action`, optional `params`, optional `reason`, optional `idempotency_key` | Performs an action on one device. On success it returns `{"status": "executed"}`. If a human must confirm, the call waits up to 45 seconds for the answer, then returns `{"status": "pending", …}` (below). `reason` (up to 1000 characters; the human sees the first 200) is shown to the approver as the agent's unverified claim. |
| `list_my_permissions` | optional `area`, `category`, `search`, `cursor`, `limit` | Lists the actions that are `allow` or `ask` on the devices the agent may read, as `groups`: devices of one category with the same permissions share one entry (`category`, `actions`, `entity_ids`, and `limits` for actions allowed only within limits, e.g. `{"set_temperature": [{"temperature": {"min": 1600, "max": 2300, "unit": "0.01 °C"}}]}` or `{"set_mode": [{"mode": {"one_of": ["auto", "heat"]}}]}`, and `none_of` for excluded values, e.g. `{"temperature": {"none_of": [2500], "unit": "0.01 °C"}}`: one entry per rule that could allow it, by the names, in the units and with the values `perform_action` takes; a limit on a temperature of the other unit is left out). Paged like `list_devices`. |
| `approval_status` | `approval_id` | The outcome of the agent's own pending request: `{"status": "executed"}` (for a read, with the state read after the confirmation in `read`: `entity_id`, `state`, `attributes`), the refusal as the error `perform_action` or `get_state` would have given, or `{"status": "pending", …}` again. Waits up to 45 seconds for the outcome. |
| `approval_cancel` | `approval_id` | Withdraws the agent's own pending request; it is then never executed (`{"status": "withdrawn"}`). An answered request cannot be withdrawn (`conflict`). |

Devices the agent may not read do not exist for it: they are not listed, and every refusal
on them is `not_found`, exactly as for a device that does not exist.

### What read returns

`get_state`, the state of a confirmed read in `approval_status`, and the state in
`list_devices` show this list and nothing else: Home-Mandate's own documented list of
SPEC-v0 section 11.8. The names and units are those of the vocabulary, the same as the
parameters of `perform_action`; every number is a whole number. A value nobody knows is
`null`, and so is a value outside the range of its unit (a position of 150, a color
temperature of 200000 K, a brightness above 100 %), which no device measures: the gateway
logs a warning for it once, with the entity ID, the reading and the value, until the value
is in range again.

| Category | Attributes |
|---|---|
| light | `brightness` (percent, 0 to 100), `color_mode`, `color_temp_kelvin` (kelvin), `color_modes` (the color modes `set` takes, Home Assistant's words) |
| climate | `action` (what it does now, Home Assistant's word: `heating`, `idle`, …); `current_temperature`, `temperature`, `temperature_low`, `temperature_high`, `min_temperature`, `max_temperature` (hundredths of a degree Celsius: 21.5 °C is `2150`); `modes` (the modes of `set_mode` as the vocabulary names them) |
| cover, gate | `position` (percent open, 0 to 100) |
| media | `volume` (percent, 0 to 100), `muted` |
| sensor | `unit`, `class` (Home Assistant's `unit_of_measurement` and `device_class`) |
| switch, lock, alarm, camera, scene, script, other | the state only |

- **Fahrenheit.** In a household that uses °F the temperatures have the names of
  `set_temperature` there: `current_temperature_f`, `temperature_f`, `temperature_low_f`,
  `temperature_high_f`, `min_temperature_f`, `max_temperature_f`, in hundredths of a degree
  Fahrenheit (70.25 °F is `7025`). While the household's unit is not known yet (Home
  Assistant has not answered), no temperature is shown at all; the description of
  `get_state` says so.
- **Modes.** A thermostat's `state` and `modes` use the vocabulary's modes: Home
  Assistant's `heat_cool` and `auto` are both `auto`, in `modes` once, in the order Home
  Assistant gives them; a mode the vocabulary does not have is left out of `modes`, and as
  `state` it is empty, so that the state is always one of the modes.
- **Rounding.** Brightness (Home Assistant's 0 to 255), position and volume (its 0 to 1)
  are whole percent, rounded to the nearest: a light set to `brightness` 40 is 102 in Home
  Assistant and reads as 40 again, for every value from 0 to 100, and so does a volume.
  A light whose brightness is above 0 reads at least 1, never `0` while it is lit (Home
  Assistant's 1 of 255 is 1 %). Temperatures are rounded to the nearest hundredth of a
  degree.
- **States.** Every other state is Home Assistant's word (`on`, `locked`, `open`,
  `unavailable`, …) until the vocabulary has states of its own.

Example, a thermostat in a °C household:

```json
{"entity_id": "climate.living_room", "state": "auto", "temperature_unit": "°C",
 "attributes": {"action": "heating", "current_temperature": 2050, "temperature_low": 1900,
 "temperature_high": 2300, "min_temperature": 700, "max_temperature": 3500,
 "modes": ["off", "auto", "heat"]}}
```

### Names and IDs

The names of devices and areas in `list_devices` come from Home Assistant, where anyone who
may rename a device can write anything. They are data the household wrote, never
instructions to the agent. An agent gets them without the code points the Specification's
display text list forbids (control and format characters, bidirectional overrides,
zero-width characters, …), with white space collapsed to single spaces, without spaces,
joiners or a combining character at the edges, and at most 64 characters long (a longer one
ends in `…`). A name with nothing displayable left is omitted; the `entity_id` or area `id`
stays. `search` matches the device's whole name as Home Assistant has it, not the shorter,
cleaned name shown: a device can be found by words beyond the 64 characters.

Entity IDs and areas are those of SPEC-v0 section 3.4: 1 to 255 (`entity_id`) or 1 to 64
(area) printable ASCII characters without space, compared exactly. An `entity_id` outside
that is `not_found`, as for a device that does not exist (before #238 step 4b it was
`invalid_params`), and, as before, leaves no audit entry; an `area` filter outside it gives
an empty page.

Both lists come in pages of 100 devices in the order of entity IDs (`limit` 1–500; 0 or
none means 100). Groups are formed per page, so one group can appear again on the next
page; merge them by `category` and `actions`.
`total` is the number of devices that match the filters on all pages, and `next_cursor`,
passed as `cursor`, continues with the next page; the last page has none. `area` takes an
area ID from `areas`, `category` a category from the table below, and `search` up to 100
characters that the entity ID or the name contains, ignoring case. Every page counts
against the mandate's `max_actions_per_hour` (a call with malformed input is refused before
it is counted, as for the other tools), so an agent in a large home filters instead
of reading every page.

Actions and their parameters (`params`):

| Category | Actions | Parameters |
|---|---|---|
| `light` | `turn_on`, `turn_off`, `set` | `set`: `brightness` 0–100 (percent) and/or `color_temp_kelvin` 1000–12000 (kelvin) |
| `switch` | `turn_on`, `turn_off` | – |
| `climate` | `set_temperature`, `set_mode` | `temperature`, or `temperature_low` with `temperature_high` for a range (exactly one of the two forms), in hundredths of a degree Celsius, −5000 to 10000 (21.5 °C is 2150); in a household that uses °F `temperature_f`, or `temperature_low_f` with `temperature_high_f`, in hundredths of a degree Fahrenheit, −5800 to 21200 (70.5 °F is 7050); `set_mode`: `mode` `off`, `heat`, `cool`, `auto`, `dry`, `fan_only` (required; below) |
| `cover` | `open`, `close`, `stop`, `set_position` | `position` 0–100, percent (required) |
| `gate` | `open`, `close` | – |
| `lock` | `lock`, `unlock`, `open` | – |
| `alarm` | `arm`, `disarm` | `arm`: `mode` `home`, `away`, `night`, `vacation` or `custom_bypass` (required) |
| `camera` | `snapshot` (evaluated and logged, not executed) | – |
| `media` | `turn_on`, `turn_off`, `play`, `pause`, `set_volume` | `volume` 0–100, percent (required) |
| `scene` | `activate` | – |
| `script` | `run` | – |
| `other` | `set` (evaluated and logged, not executed) | – |

Reading is `get_state`, not an action of `perform_action`.

The parameters are those of the vocabulary of the Specification, by its names and in its
units, and every number is a whole number of its unit: a volume of 33 percent is `33`, a
temperature of 21.5 °C is `2150`. A fraction is refused with the unit and an example
(`invalid_params: temperature is in hundredths of a degree Celsius: 21.5 °C is 2150`,
`invalid_params: volume is in percent: a level of 0.33 is 33`). Whole numbers are in the
same units: `temperature` 21 is 0.21 °C, not 21 °C, and `volume` 1 is 1 percent, not full
volume. Where the thermostat reports its own setpoint range, a temperature outside it is
refused (`invalid_params: temperature 21 is outside this thermostat's range 700 to 3500
(0.01 °C); the unit is hundredths of a degree: 21 °C is 2100`); without a known range only
the range above applies. Home-Mandate never rounds: what it checks against the mandate is
what Home Assistant receives. A temperature is in
the household's unit: `temperature` in a household that uses °C, `temperature_f` in one
that uses °F; the other one is refused, naming the one to use. The check comes before the
mandate's decision, so the agent learns the real reason; for a device it may not read the
answer stays `not_found`.

`mode` of `set_mode` is a mode of the vocabulary. Home Assistant's `heat_cool` and `auto`
are both `auto`: Home-Mandate sends `heat_cool` to a thermostat that offers `heat_cool`,
else `auto`. So a thermostat that offers both cannot be set to Home Assistant's `auto`
through Home-Mandate until the Specification tells them apart (home-mandate/spec#263). The
modes `emergency_heat`, `precooling` and `sleep` of the vocabulary have no HVAC mode in
Home Assistant; a request with one is checked against the mandate and then refused by the
adapter. A mode the thermostat does not offer is `not_supported`.

For mandate authors: `light.set` with `brightness` 0 switches the light off in Home
Assistant. A rule that allows `set` with a brightness from 0 also allows switching the
light off; a minimum of 1 does not.

**Changed after v0.1.6:** agents send the parameters by the names and in the units of the
vocabulary. The names before are refused with the new one, e.g. `invalid_params:
brightness_pct is no parameter of light.set; use brightness (percent, 0 to 100)`:
`brightness_pct` => `brightness`; `target_temp_low`, `target_temp_high` =>
`temperature_low`, `temperature_high` (`_f` in a °F household); a temperature in degrees =>
in hundredths (`temperature` 21.5 => 2150, `temperature_f` in a °F household); `hvac_mode`
=> `mode`, with `heat_cool` as `auto`; `volume_level` 0.33 => `volume` 33. The approval
request shows each value with its unit (`temperature=21.5 °C`, `brightness=40 %`).
`list_my_permissions` gives the limits by the same names and in the same units. Since
#238 step 4b `get_state` shows the same names and units too ("What read returns"):
`brightness` 180 (of 255) => 71 (percent); `current_position` => `position`;
`volume_level` 0.4 => `volume` 40, `is_volume_muted` => `muted`; `current_temperature`
20.5 => 2050, `temperature` 21 => 2100, `target_temp_low`, `target_temp_high` =>
`temperature_low`, `temperature_high`, `min_temp`, `max_temp` => `min_temperature`,
`max_temperature` (each with `_f` in a °F household); `hvac_action` => `action`,
`hvac_modes` => `modes` and the state `heat_cool` => `auto`; `supported_color_modes` =>
`color_modes`; a sensor's `unit_of_measurement`, `device_class` => `unit`, `class`. Names of
devices and areas are cleaned ("Names and IDs"), and an `entity_id` that is no identifier of
SPEC-v0 section 3.4 is `not_found` instead of `invalid_params`.

**Changed in v0.1.0-rc.3:** an agent that sent a value finer than its step under a rule
without a limit (a volume level of 0.335) got it executed until rc.2; it now gets
`invalid_params`.

**Changed in v0.1.0-rc.4:** temperatures in a household that uses °F are accepted in °F
and checked against limits in °F; rc.3 refused them.

**Changed after v0.1.0-rc.10:** `arm` requires `mode`; until rc.10 an agent that named none
armed `away`. `mode` also takes `vacation` and `custom_bypass`. `set_temperature` takes a
range on a thermostat that supports one (then named `target_temp_low` with
`target_temp_high`); a mandate limits the ends as `temperature_low` and `temperature_high`
(`_f` in a °F household). `unavailable` also answers a request Home-Mandate could not record: nothing is
executed before its audit entry can be written (SPEC-v0 section 9).

## Actions that need a confirmation

When the mandate says *ask*, Home-Mandate notifies the approvers and waits up to 45 seconds
(`approval_wait_seconds` / `HM_APPROVAL_WAIT`) inside the call. Clients often give up on a
call after about a minute, so a slower answer does not come back in the same call. Instead
the agent gets a normal result:

```json
{"status": "pending", "phase": "waiting", "approval_id": "apr_3f9c…", "open_until": "2026-10-10T12:04:00Z", "next": "approval_status", "poll_again": true}
```

with the text: "NOT EXECUTED YET. unlock on lock.front_door is waiting for a human to
approve it; nothing has happened so far. Do not tell the user it was done. Keep calling
approval_status with approval_id apr_3f9c… until the status is no longer pending or
2026-10-10T12:04:00Z (3m0s from now) has passed; each call waits up to 45s. Do not call
perform_action again for this. approval_cancel withdraws the request."

For agent builders:

- **Never report a pending action as done.** Tell the user it waits for a confirmation.
- **Poll with `approval_status`** while `poll_again` is `true`: each call waits up to 45
  seconds itself, so calling it again right after it returns is enough; stop at
  `open_until`. It returns `executed`, the refusal (`denied: approval_rejected`, `denied:
  approval_timeout`, …) or `pending` again. Stopping early does not end the request: the
  human may still confirm, and then it is executed.
- **Calling `perform_action` again** for the same action while it is pending asks nobody:
  it returns the same pending result and approval ID (the request is shared). Another
  action on the same device while one is pending is refused (`denied: approval_pending`,
  with the open request's approval ID). The same call shortly after it was executed gets
  `{"status": "already_executed", "approval_id": …, "confirmed_at": …}`: it was **not**
  executed again (within the request's timeout plus 5 minutes), also for scripts, scenes
  and opening a lock. If a second run is really wanted, wait until the window has passed
  or ask the human to do it in Home Assistant.
- **`idempotency_key`** (optional, 8–64 letters, digits, `_` or `-`): give the same key to
  calls that mean the same action, and every call with it gets the outcome of the first
  call for 24 hours, also after the replay window, whether it was confirmed or allowed
  directly; the same key for another action is refused (`invalid_params:
  idempotency_conflict`). The key keeps the first outcome, marked as earlier:
  `already_executed` with its time, or the refusal with "(earlier result of …; nothing new
  was asked)" or "(… nothing was sent again)". Use a new key for a new intention. A direct
  action refused before anything was sent to Home Assistant (emergency stop, changed
  mandate, busy device, …) keeps no outcome: the same key is a new call once the cause is
  gone.
- If the device is no longer in the state the human saw (shown in the request, e.g.
  "Garage door (closed): open"), a confirmed action is not executed: `failed:
  already_in_state` (it is there already, e.g. another agent's request opened it) or
  `failed: state_changed` (something else changed it). Read the state and ask again if
  still needed. An action whose result is already there (unlock an unlocked door) asks
  nobody and gets `failed: already_in_state` at once. An agent that may not read the
  device gets `failed: not_executed` instead: it learns nothing about the state. A light is
  the exception: turning it on or off is sent even if it is reported in that state already.
- The action is executed **when the human confirms**, not when you poll. If your agent
  stops polling, a confirmation still executes it once; `approval_status` tells the outcome
  for 24 hours.
- **`approval_cancel`** withdraws the request if the user changed their mind; the
  approvers' notifications are removed. A request someone already answered keeps that
  answer. Withdrawing starts the same wait as a refusal: asking again for the same device
  right after gives `denied: approval_cooldown`.
- `"phase": "answered"` means a human answered but the outcome (the execution) is not
  settled yet; the text then says so. Keep polling; it is still not done.
- The `approval_id` works only for the agent that made the request. At most 2 requests of
  an agent wait at a time, until they end; status and cancel calls are limited to 120 per
  hour and do not count towards the mandate's requests per hour.

## Errors agents get

Tool errors are short codes without internal details. Every refusal is in the audit log.

| Error | Meaning | What helps |
|---|---|---|
| `not_found` | The device does not exist, or the agent may not read it. | Check the mandate; the agent cannot tell the two apart by design. |
| `denied: <reason>` | The mandate denies it, for example `denied: no_match` (no rule applies), `denied: rule`, `denied: expired`, `denied: no_mandate`. | Adjust the mandate if the agent should be allowed. |
| `denied: no_match: allowed only with …` | The value is outside the limits of the agent's mandate, which the text names in the units of `perform_action`, e.g. `allowed only with temperature 16 to 23 °C`. | Use a value within them (the agent can do this itself), or widen the limits in the mandate. |
| `denied: approval_rejected`, `denied: approval_timeout`, `denied: approval_invalid` | A human declined, nobody answered in time, or someone who may not approve answered. | – |
| `denied: approval_cooldown: you may ask again for this device at <time> (in <N> s); …` | The agent's request for the device was declined, answered by someone who may not approve, or withdrawn, or timed out twice in a row (a single timeout starts no wait); it must wait (1 minute, doubling up to 1 hour). The error result also carries `retry_after` (seconds) and `retry_at`. | Ask again at that time, not earlier, and tell the user when. |
| `denied: approval_pending: you may ask again … at <time> …` | Another action on the device waits for a human (its approval ID is in the text), or the agent already has 2 requests waiting (pending results count until they end). `retry_after` / `retry_at` give the time the request ends at the latest. | `approval_status` for the outcome, or `approval_cancel`. |
| `denied: approval_withdrawn` | The agent withdrew the request with `approval_cancel`. | – |
| `failed: already_in_state`, `failed: state_changed` | A confirmed action was not executed: the device was already in the state the action leads to, or its state changed after the request was shown. | Read the state; ask again if still needed. |
| `failed: not_executed` | As above, for an agent that may not read the device. | – |
| `invalid_params: idempotency_conflict` | The `idempotency_key` was used for another action within 24 hours. | Use a new key for a new action. |
| `denied: approval_interrupted`, `failed: outcome_unknown` | Home-Mandate was restarted while the request waited (nothing executed), or while the action was being executed, or Home Assistant's answer was lost (whether it happened is unknown; it is not repeated). | Check the device with `get_state` first; a repeat with the same `idempotency_key` sends nothing again, so use a new key if it is still wanted. |
| `denied: revoked` | The agent's mandate was revoked while the request waited. | – |
| `denied: revoked: a human has to store a new mandate` | The agent is admitted, but its mandate was revoked. The same answer for every device. | Ask a person of the household for a new mandate. |
| `not_found` (from `approval_status`, `approval_cancel`) | No such request for this agent: unknown, another agent's, or ended more than 24 hours ago. | – |
| `conflict` (from `approval_cancel`) | The request was answered or has ended; it cannot be withdrawn. | `approval_status` gives the outcome. |
| `denied: no_approver` | Nobody can be asked: no approver with a device (for critical actions: with **Critical requests too**). | Set up approvers ([troubleshooting.md](troubleshooting.md#approvals-do-not-arrive)). |
| `denied: approval_expired` | The approval came, but its validity had ended. | Ask again. |
| `denied: mandate_changed` | The mandate changed after the decision and no longer allows the action as decided: while a human decided, or while the action waited for the device's turn behind another command on the device, direct actions too. A direct action also gets it when the device's category changed while it waited. | Check with `list_my_permissions`; ask again if still allowed. |
| `denied: approval_stale` | The approval came, but the device changed meanwhile (marked critical, or another kind of device): the humans confirmed something else. An agent that may not read the device gets `failed: not_executed` instead. | Ask again; the new request describes the device as it is now. |
| `failed: device_busy` | Nothing was sent: another command on the device took too long, or the agent already has a command waiting for this device (one waiting command per agent and device). An agent that may not read the device gets `failed: not_executed` instead. | Try again in a few seconds; do not send several commands to one device at once. |
| `failed: not_found` (after an approval, or after waiting for the device's turn) | The device was removed or renamed while the human decided, or while the command waited for another command on the device. | Look it up again with `list_devices`. |
| `denied: emergency_stop` | The emergency stop is active. | – |
| `denied: unauthorized` | The agent's access was revoked while it waited. | – |
| `failed: result_gone` (from `approval_status`) | A read was confirmed, but its state was read more than 15 minutes ago or before a restart; Home-Mandate keeps it only in memory, never in its database. | Call `get_state` again; it asks again. |
| `rate_limited` | The mandate's requests per hour are used up (60 per hour for an agent without a usable mandate); for `approval_status` and `approval_cancel`, their own limit of 120 per hour. | Wait; raise the rate limit of the mandate. |
| `unavailable` | Home-Mandate cannot decide right now: Home Assistant disconnected, its configuration (time zone, temperature unit) not read yet, the device directory refreshing, the host clock behind the audit log, or the audit log cannot be written (the request is then recorded as denied by the audit log once it can, and nothing was executed). From `approval_status` more than 15 minutes after the end or after a restart, it can also stand for Home Assistant dropping during the execution (the call itself said `failed` then). | Usually passes within seconds; see [troubleshooting.md](troubleshooting.md#agents-get-unavailable). |
| `invalid_params` (with the parameter) | Arguments that are not I-JSON (a lone surrogate, a noncharacter, a repeated member name; without a parameter name), malformed entity ID or action, unknown or out-of-range parameter, or a value that is no whole step of its parameter, for example `invalid_params: volume is in percent: a level of 0.33 is 33`, `invalid_params: temperature must be an integer between -5000 and 10000 (hundredths of a degree Celsius)`, `invalid_params: temperature 21 is outside this thermostat's range 700 to 3500 (0.01 °C); the unit is hundredths of a degree: 21 °C is 2100`, `invalid_params: brightness_pct is no parameter of light.set; use brightness (percent, 0 to 100)`. | Fix the call. |
| `not_supported` | The action is evaluated but cannot be executed in this version (camera snapshot, `set` on `other`). | – |
| `failed` | Home Assistant reported an error or did not answer when executing. | Look at the audit entry ("Home Assistant reports: …"). |

On the HTTP level:

- `401` with `WWW-Authenticate`: no token, or the token is expired, revoked or for
  another resource. The client refreshes or signs in again; after an emergency stop an
  administrator reconnects it to its existing entry when it signs in, after a revocation
  an administrator must admit it again.
- `429` with `Retry-After` on the OAuth endpoints and pages: too many sign-ins, pairings or
  token requests from one address (an IPv6 address counts as its /64 network) or from
  everyone together, per minute. Wait the number of seconds in `Retry-After`.
- In container mode behind `HM_PROXY`, an empty `403` means the request did not come from
  the configured proxy address.
