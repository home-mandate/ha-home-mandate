# SPDX-License-Identifier: AGPL-3.0-or-later

# Checks run against the pinned version of the specification from go.mod, as in CI.
# For local development against ../spec: make test GOWORK=$(CURDIR)/go.work
# (go.work is not checked in; a command-line value overrides this, an exported
# GOWORK in the shell does not). This also keeps a go.work in a parent directory out.
export GOWORK := off

STATICCHECK := honnef.co/go/tools/cmd/staticcheck@v0.8.2
GOVULNCHECK := golang.org/x/vuln/cmd/govulncheck@v1.8.0

ACTIONLINT  := github.com/rhysd/actionlint/cmd/actionlint@v1.7.12
GITLEAKS    := github.com/zricethezav/gitleaks/v8@v8.28.0
GREMLINS    := github.com/go-gremlins/gremlins/cmd/gremlins@v0.6.0

# Fuzz targets as package:target, one for every parser of input from outside (docs/TESTING.md
# section 1); FUZZTIME each (15 s in pull requests, 10 min twice a week for the corpus, longer
# for a release candidate).
FUZZTIME     ?= 10m
FUZZ_TARGETS := \
	internal/hass:FuzzDecodeMessage \
	internal/hass:FuzzCoverCategory \
	platform:FuzzSnapshot \
	platform:FuzzApply \
	platform:FuzzStates \
	platform:FuzzCommand \
	internal/mcp:FuzzGatewayRequest \
	internal/mcp:FuzzToolArguments \
	internal/mcp:FuzzStateEquivalence \
	internal/mcp:FuzzFingerprint \
	internal/mcp:FuzzAgentName \
	internal/mcp:FuzzAgentNameOracle \
	internal/mcp:FuzzReadView \
	cmd/home-mandate:FuzzVocabularyParams \
	internal/approval:FuzzHandleEvent \
	internal/api:FuzzWriteRequests \
	internal/pdp:FuzzEvaluationEndpoint \
	internal/oauth:FuzzEndpoints \
	internal/oauth:FuzzClientMetadata \
	internal/dpop:FuzzParseProof \
	internal/ctwatch:FuzzParseCert \
	internal/agent:FuzzTokens \
	internal/mandate:FuzzPut \
	internal/config:FuzzAppOptions \
	internal/catalog:FuzzEvents \
	internal/catalog:FuzzDirectory \
	internal/untrusted:FuzzClean

# Coverage thresholds per package (docs/TESTING.md section 2). The strict packages are
# enforced as soon as their directory exists.
COVER_DEFAULT := 85
STRICT_PKGS   := platform internal/pdp internal/oauth internal/approval internal/audit internal/api internal/dpop internal/ctwatch
COVER_FLAGS   := -default $(COVER_DEFAULT) $(foreach p,$(STRICT_PKGS),$(if $(wildcard $(p)),-min $(p)=95))

VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
GOARCHES := amd64 arm64

.PHONY: check test cover vet staticcheck vulncheck actionlint secrets mutation mutation-targets conformance fuzz fuzz-targets build image webui web-install web-check web-conformance web-e2e e2e e2e-ui e2e-update slow slow-e2e

## check: everything that must be green before a commit
check: vet staticcheck cover vulncheck actionlint secrets conformance

test:
	go test -race ./...

## slow: the race tests under the conditions of the CI runner (docs/TESTING.md section 6),
## before every push: two CPUs, GOMAXPROCS=2, each test SLOW_COUNT times; the packages with
## a change against SLOW_BASE and all that import them, or SLOW_PKGS. Everything if nothing
## changed, nothing if no package did.
SLOW_BASE  ?= origin/main
SLOW_COUNT ?= 3
SLOW_CPUS  ?= 0,1
SLOW_TIMEOUT ?= 60m
slow:
	@pkgs='$(SLOW_PKGS)'; \
	if [ -z "$$pkgs" ]; then pkgs=$$(go run ./tools/slowpkgs -base '$(SLOW_BASE)') || exit 1; fi; \
	if [ -z "$$pkgs" ]; then echo "make slow: no Go package changed against $(SLOW_BASE)"; exit 0; fi; \
	pin=; if command -v taskset >/dev/null 2>&1; then pin='taskset -c $(SLOW_CPUS)'; \
	else echo "make slow: taskset not found, only GOMAXPROCS=2 limits the tests" >&2; fi; \
	echo "make slow: $$pkgs" | tr '\n' ' '; echo; \
	go test -race -count=1 -run '^$$' $$pkgs >/dev/null && \
	GOMAXPROCS=2 $$pin go test -race -count=$(SLOW_COUNT) -timeout $(SLOW_TIMEOUT) $$pkgs

cover:
	go test -race -coverprofile=cover.out ./...
	go run ./tools/covercheck -profile cover.out $(COVER_FLAGS)

vet:
	go vet ./...

staticcheck:
	go run $(STATICCHECK) ./...

vulncheck:
	go run $(GOVULNCHECK) ./...

actionlint:
	go run $(ACTIONLINT)

## secrets: gitleaks over the whole history; .gitleaksignore names the test fixtures it
## would report, each for one commit only
secrets:
	go run $(GITLEAKS) git --redact --no-banner .

## fuzz: each fuzz target for FUZZTIME, e.g. make fuzz FUZZTIME=30s
fuzz:
	@for spec in $(FUZZ_TARGETS); do \
		pkg=$${spec%%:*}; target=$${spec#*:}; \
		go test ./$$pkg/ -run '^$$' -fuzz "^$$target\$$" -fuzztime $(FUZZTIME) || exit 1; \
	done

## fuzz-targets: FUZZ_TARGETS as a JSON array, for the matrix of the long runs
empty :=
space := $(empty) $(empty)
comma := ,
fuzz-targets:
	@echo '[$(subst $(space),$(comma),$(patsubst %,"%",$(strip $(FUZZ_TARGETS))))]'

## conformance: mandate-conformance against Home-Mandate's PDP over both bindings of the
## test interface (SPEC-v0 section 10); the test tool is never part of the binary
conformance:
	tools/conformance/run.sh

# Mutation tests (make mutation): gremlins changes one operator at a time and runs the package's
# tests; a mutant no test notices "lived". Each package must kill at least its minimum share of
# the covered mutants: at least 90 % per package (MUTATION_PKGS=pkg:min picks some). They run
# every Sunday (scheduled.yml) and for a release candidate (release.yml), one job per package,
# not in pull requests.
MUTATION_PKGS ?= intent:90 audit:90 mandate:90 dpop:90 pdp:90 untrusted:90 approval:90 \
	agent:90 admission:90 catalog:90 oauth:90 api:90 mcp:90 hass:90 platform:90

## mutation: the mutation tests of MUTATION_PKGS. Gremlins does not reliably enforce a threshold
## with its exit code, so awk checks the score; without a higher timeout coefficient, mutants
## time out when the build cache is warm. Every package runs; it fails at the end if any was low.
mutation:
	@failed=; for spec in $(MUTATION_PKGS); do \
		pkg=./internal/$${spec%%:*}; [ -d $$pkg ] || pkg=./$${spec%%:*}; min=$${spec#*:}; \
		GOFLAGS=-count=1 go run $(GREMLINS) unleash -S lt --timeout-coefficient 20 $$pkg | tee mutation.out; \
		awk -v min=$$min -v pkg=$$pkg '/^Test efficacy:/ { sub("%", "", $$3); found = 1; \
			if ($$3 + 0 < min) { print pkg ": mutation score " $$3 "% < " min "%"; exit 1 } else print pkg ": mutation score " $$3 "% (at least " min "%)" } \
			END { if (!found) { print pkg ": mutation score not found"; exit 1 } }' mutation.out || failed="$$failed $$pkg"; \
	done; rm -f mutation.out; \
	[ -z "$$failed" ] || { echo "mutation score below the minimum in:$$failed"; exit 1; }

## mutation-targets: MUTATION_PKGS as a JSON array, for the matrix of the scheduled and release runs
mutation-targets:
	@echo '[$(subst $(space),$(comma),$(patsubst %,"%",$(strip $(MUTATION_PKGS))))]'

## build: static binaries for all release architectures in bin/
build:
	@for arch in $(GOARCHES); do \
		CGO_ENABLED=0 GOOS=linux GOARCH=$$arch go build -trimpath -buildvcs=false \
			-ldflags="-s -w -buildid= -X main.version=$(VERSION) -X main.commit=$(COMMIT)" \
			-o bin/home-mandate-linux-$$arch ./cmd/home-mandate || exit 1; \
	done

## image: the container image for this machine's architecture, tagged home-mandate:$(VERSION)
## (podman, or docker with E2E_RUNTIME=docker)
image:
	$(or $(E2E_RUNTIME),podman) build --build-arg VERSION=$(VERSION) --build-arg COMMIT=$(COMMIT) -t home-mandate:$(VERSION) .

## webui: build the UI and put it where the binary embeds it, with the licenses of the
## Go code appended to licenses.txt (run before build for a binary with the UI)
webui:
	cd web && pnpm build
	find internal/webui/dist -mindepth 1 ! -name .keep -delete
	cp -R web/dist/. internal/webui/dist/
	go run ./tools/golicenses -file internal/webui/dist/licenses.txt

## web-install: install the UI dependencies exactly as locked (no install scripts run)
web-install:
	cd web && pnpm install --frozen-lockfile --ignore-scripts

## web-check: lint, type check, unit tests with coverage, i18n checks, build with dist
## check, audit
web-check:
	cd web && pnpm lint && pnpm typecheck && pnpm test && pnpm i18n:check && pnpm build && pnpm audit

## web-conformance: copy the evaluation cases of the specification into the UI (a Go test fails
## if the copy differs from the pinned version of the specification)
web-conformance:
	go run ./tools/webconformance

## web-e2e: Playwright in de, en and pseudo under a random Ingress path; E2E_ARGS are passed
## to Playwright, e.g. make web-e2e E2E_ARGS=--shard=1/3
web-e2e:
	cd web && pnpm e2e $(E2E_ARGS)

## e2e: scenarios of docs/TESTING.md section 3 against Home Assistant and the release
## image (podman, or docker with E2E_RUNTIME=docker)
e2e:
	cd e2e && go test -tags e2e -count=1 -timeout 25m -v .

## e2e-ui: the E2E scenarios plus Playwright (de, en) against the release image behind the
## Ingress stand-in, and on the sign-in, consent and pairing pages (needs make web-install
## and Playwright's Chromium); E2E_RUN picks scenarios by name, e.g. the two that drive a
## browser, with scenario 6 whose agent they look for:
## make e2e-ui E2E_RUN='UIScenario06Revoke|InTheBrowser'
E2E_RUN ?= .
e2e-ui:
	cd e2e && E2E_PLAYWRIGHT=1 go test -tags e2e -count=1 -timeout 30m -v -run '$(E2E_RUN)' .

## slow-e2e: make e2e-ui on two CPUs as on the CI runner, once (E2E tests do not run
## twice against one Home Assistant), before every push that changes the gateway or e2e
slow-e2e:
	@test -n "$(E2E_IMAGE)" || { echo "usage: make slow-e2e E2E_IMAGE=<image>" >&2; exit 2; }
	@command -v taskset >/dev/null 2>&1 || { echo "make slow-e2e: taskset not found" >&2; exit 2; }
	@test "$(E2E_RUNTIME)" != docker || echo "make slow-e2e: with Docker the containers are started by dockerd and not limited to two CPUs" >&2
	taskset -c $(SLOW_CPUS) $(MAKE) e2e-ui

## e2e-update: an update with existing data, from the image FROM (the previous version) to the
## image TO, against Home Assistant (RELEASING.md "How a version is tested")
e2e-update:
	@test -n "$(FROM)" && test -n "$(TO)" || { echo "usage: make e2e-update FROM=<image> TO=<image>" >&2; exit 2; }
	cd e2e && E2E_IMAGE='$(FROM)' E2E_UPDATE_IMAGE='$(TO)' go test -tags e2e -count=1 -timeout 15m -v -run '^TestUpdate' .
