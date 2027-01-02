# Development

For people who work on Home-Mandate itself. Users start with the [README](../README.md).

## Repository layout

| Path | Contents |
|---|---|
| `cmd/home-mandate` | The program: builds the gateway (`server`) with the Home Assistant adapter |
| `server/` | The gateway and its administration commands, with its own configuration; knows only `platform` |
| `platform/` | The contract between the gateway and its platform adapters; how to write one is in [adapters.md](adapters.md), with the code of `platform/example` |
| `internal/…` | Packages of the gateway: `hassconfig` (Home Assistant's part of the configuration), `hass` (Home Assistant adapter), `catalog` (device directory), `mandate`, `pdp`, `mcp`, `oauth`, `admission`, `agent`, `approval`, `audit`, `store`, `api` (JSON API of the UI), `webui`, `tlscert`, `i18n`, `untrusted`; see [ARCHITECTURE.md](ARCHITECTURE.md), section 3 |
| `web/` | The local UI: Svelte 5, Vite, Paraglide (translations in `web/messages`) |
| `e2e/` | End-to-end tests against a real Home Assistant container and the release image |
| `tools/` | Development tools: `conformance` (test interface of the specification), `covercheck`, `golicenses`, `webconformance`, `hassslug` (generates the slug table of Home Assistant's notify services), `cimdserver`, `ingressproxy` and `pushserver` (E2E helpers); never part of the binary |
| `app/` | The Home Assistant app: `config.yaml`, translations, `DOCS.md`, `CHANGELOG.md`, AppArmor profile, icons |
| `repository.yaml` | Makes this repository a Home Assistant app repository |
| `docs/` | Architecture, tests, user documentation, `deploy/` examples |
| `Dockerfile` | Multi-stage build: UI (Vite) → Go binary with the embedded UI → `FROM scratch` image |
| `.github/workflows/` | CI (`ci.yml`, `integration.yml`, `scheduled.yml`) and releases (`release.yml`) |

## Requirements

- Go 1.27.5
- Node 24 LTS with corepack (`corepack enable pnpm`)
- Podman, or Docker with `E2E_RUNTIME=docker`, for the image and the E2E tests

## Checks

```bash
make check                  # vet, staticcheck, race tests, coverage per package, govulncheck, actionlint, secret scan, conformance
make web-install web-check  # UI: lint, svelte-check, Vitest, i18n checks, build, pnpm audit
make web-e2e                # Playwright in German, English and pseudo-locale under a random Ingress path
make e2e                    # E2E scenarios against Home Assistant and the release image
make e2e-ui                 # E2E plus Playwright against the release image (needs web-install and Chromium)
make slow                   # race tests of the changed packages and their importers, 3 times on 2 CPUs (as the CI runner)
make slow-e2e E2E_IMAGE=…   # make e2e-ui on 2 CPUs
make fuzz FUZZTIME=30s      # every fuzz target (TESTING.md section 1); one: FUZZ_TARGETS=internal/pdp:FuzzEvaluationEndpoint; a part: FUZZ_PART=1/2
make cover-part PART=1      # one of the three parts of the race tests, as the CI runs them (Makefile COVER_PART1, …)
make e2e-part PART=1        # one of the two parts of make e2e-ui, as the CI runs them (Makefile E2E_PART1)
make mutation               # mutation tests, minimum per package in the Makefile (long); one: MUTATION_PKGS=pdp:90
```

Coverage thresholds and the test catalogue are in [TESTING.md](TESTING.md). Before a
push, `make slow` runs next to `make check`, and `make slow-e2e` for a change to the
gateway or the E2E tests: a test that waits for a fixed time passes on a fast machine
and fails on the runner (TESTING.md section 6).

The CI runs the race tests, the short fuzzing and the E2E tests in parts, side by side; a
job per check that is required waits for its parts and reports under the old name, and
the one for Go checks the coverage of the three parts' profiles together. A new package
lands in the last part of the race tests, a new E2E test in the second part, so neither is
left out; move packages in the Makefile so that the parts take about as long as each other. An E2E test that needs
what another did before (as the browser tests need scenario 6) belongs in its part.

Checks run against the version of the specification pinned in `go.mod` (`GOWORK=off` in
the Makefile). To develop against a local checkout of `home-mandate/spec`, create an
untracked `go.work` (`go work init . ../spec`) and pass `GOWORK=$PWD/go.work` to `make`.

UI dependencies are installed from the lockfile without install scripts and only in
versions published at least seven days ago (`web/pnpm-workspace.yaml`). Playwright's
browsers are not npm packages: `pnpm exec playwright install chromium` downloads them from
Playwright's CDN, for tests only.

## Building

```bash
make webui build            # static binaries in bin/ with the embedded UI (without webui: a placeholder page)
make image                  # image home-mandate:dev for this machine (podman; E2E_RUNTIME=docker for docker)
make image VERSION=0.1.0
```

The image sets no `USER`: in app mode the Supervisor runs it as root and creates `/data`
and the key in `/ssl` for root ([ARCHITECTURE.md](ARCHITECTURE.md), section 11, decision
3). Container mode runs it unprivileged with a user the operator sets.

## Releases

What is published and how it is tested: [RELEASING.md](../RELEASING.md), which links the rules of the organization.

## Contributing

Read the rules for contributions in [SECURITY.md](../SECURITY.md#rules-for-contributions):
never log secrets, every action goes through the decision point, deny is the default, and
new dependencies need a justification. Report vulnerabilities privately, never in a
public issue.
