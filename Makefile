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

# Fuzz targets as package:target, one for every parser of input from outside and one for the
# whole gateway on a hostile adapter (docs/TESTING.md section 1); FUZZTIME each (15 s in pull
# requests, about 8 min twice a week for the corpus, longer for a release candidate).
FUZZTIME     ?= 10m
FUZZ_TARGETS := \
	internal/hass:FuzzDecodeMessage \
	internal/hass:FuzzCoverCategory \
	internal/hass:FuzzAnswerEvent \
	internal/hass:FuzzIdentity \
	internal/hass:FuzzIngressUser \
	internal/hass:FuzzServiceOfName \
	internal/hass:FuzzPhoneView \
	internal/hass:FuzzStateOf \
	internal/hass:FuzzEvents \
	internal/hass:FuzzCommandCalls \
	platform:FuzzSnapshot \
	platform:FuzzApply \
	platform:FuzzStates \
	platform:FuzzCommand \
	platform:FuzzHome \
	internal/mcp:FuzzGatewayRequest \
	internal/mcp:FuzzToolArguments \
	internal/mcp:FuzzStateEquivalence \
	internal/mcp:FuzzFingerprint \
	internal/mcp:FuzzAgentName \
	internal/mcp:FuzzAgentNameOracle \
	internal/mcp:FuzzReadView \
	internal/mcp:FuzzVocabularyParams \
	internal/api:FuzzWriteRequests \
	internal/pdp:FuzzEvaluationEndpoint \
	internal/oauth:FuzzEndpoints \
	internal/oauth:FuzzClientMetadata \
	internal/dpop:FuzzParseProof \
	internal/ctwatch:FuzzParseCert \
	internal/ctwatch:FuzzAnswers \
	internal/agent:FuzzTokens \
	internal/mandate:FuzzPut \
	internal/hassconfig:FuzzAppOptions \
	internal/catalog:FuzzEvents \
	internal/catalog:FuzzDirectory \
	internal/approval:FuzzDecodeNotified \
	internal/untrusted:FuzzClean \
	server:FuzzAdapter

# One input of these targets is a whole life of the gateway (about 0.1 s), and which code runs
# depends on the order of its goroutines too: to make each new input as small as it gets, as Go
# does by default, would take all of the time. A failing input is made smaller all the same, with
# a few tries.
FUZZ_SLOW := server:FuzzAdapter

# Coverage thresholds per package (docs/TESTING.md section 2). The strict packages are
# enforced as soon as their directory exists.
COVER_DEFAULT := 85
STRICT_PKGS   := platform internal/pdp internal/oauth internal/approval internal/audit internal/api internal/dpop internal/ctwatch
COVER_FLAGS   := -default $(COVER_DEFAULT) $(foreach p,$(STRICT_PKGS),$(if $(wildcard $(p)),-min $(p)=95))

# The parts of the Go tests on the CI (cover-part), about as long as each other: the slowest
# packages in parts 1 and 2, every other package in part 3, so a new package can't be left
# out. go test starts the packages in this order, a few at a time: the slowest comes first, as
# one that starts last runs alone at the end.
COVER_PART1 := ./server ./internal/ctwatch
COVER_PART2 := ./internal/mcp ./internal/approval ./internal/oauth
COVER_PROFILES ?= cover.out

# The parts of the E2E tests on the CI (e2e-part): the long ones and the browser tests in
# part 1, with scenario 6, whose agent the browser tests look for; every other test in part
# 2, so a new test can't be left out. TestZZLogsContainNoSecrets runs in both. make e2e-part
# refuses a name that isn't a test in e2e/, so a renamed test doesn't leave part 1 empty.
E2E_PART1_TESTS := TestOAuthInTheBrowser TestUIInTheBrowser TestUIScenario06Revoke \
	TestScenarioGarageDoorOpensOnce TestHouseholdSwitchesAfterHomeAssistantRestarts \
	TestCTMonitoring TestDirectModeTakesARenewedCertificateOver TestReconnectAsksAgain \
	TestApproverSavedInTheBrowser TestPhoneUsedAgainInTheBrowser \
	TestSettingsRecoverFromARestartInTheBrowser
E2E_LAST := TestZZLogsContainNoSecrets
e2e_alternatives = ^($(subst $(space),|,$(strip $(1))))$$

VERSION ?= dev
COMMIT  ?= $(shell git rev-parse --short=12 HEAD 2>/dev/null || echo unknown)
GOARCHES := amd64 arm64

.PHONY: check test cover cover-part covercheck vet staticcheck vulncheck actionlint secrets mutation mutation-targets conformance fuzz fuzz-targets build image webui web-install web-check web-conformance web-e2e e2e e2e-ui e2e-core e2e-core-web e2e-update slow slow-e2e e2e-part

## check: everything that must be green before a commit
check: vet staticcheck cover vulncheck actionlint secrets conformance

test:
	go test -race -timeout 15m ./...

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
	go test -race -timeout 15m -coverprofile=cover.out ./...
	$(MAKE) covercheck

## cover-part: the race tests of one part (PART=1, 2 or 3) with the profile cover-PART.out,
## as the CI runs them; make covercheck COVER_PROFILES='cover-1.out cover-2.out cover-3.out'
## checks the parts together. The limit is above the 10 minutes Go has by default, as the
## packages of a part share its CPUs, and below that of the job
cover-part:
	@case '$(PART)' in \
	1) pkgs='$(COVER_PART1)' ;; \
	2) pkgs='$(COVER_PART2)' ;; \
	3) skip=$$(go list $(COVER_PART1) $(COVER_PART2)) || exit 1; \
	   pkgs=$$(go list ./... | grep -vxF "$$skip") || exit 1 ;; \
	*) echo "usage: make cover-part PART=1|2|3" >&2; exit 2 ;; \
	esac; \
	echo go test -race -timeout 15m -coverprofile=cover-$(PART).out $$pkgs | tr '\n' ' '; echo; \
	go test -race -timeout 15m -coverprofile=cover-$(PART).out $$pkgs

## covercheck: the thresholds on the profiles COVER_PROFILES
covercheck:
	go run ./tools/covercheck $(foreach p,$(COVER_PROFILES),-profile $(p)) $(COVER_FLAGS)

## vet, staticcheck: the E2E tests as well, which only the build tag e2e shows
vet:
	go vet ./...
	go vet -tags e2e ./e2e/...

staticcheck:
	go run $(STATICCHECK) ./...
	go run $(STATICCHECK) -tags e2e ./e2e/...

vulncheck:
	go run $(GOVULNCHECK) ./...

actionlint:
	go run $(ACTIONLINT)

## secrets: gitleaks over the whole history; .gitleaksignore names the test fixtures it
## would report, each for one commit only
secrets:
	go run $(GITLEAKS) git --redact --no-banner .

## fuzz: every target for FUZZTIME, or with FUZZ_PART=k/n the k-th of n parts (every n-th
## target from the k-th), as the CI runs them; e.g. make fuzz FUZZTIME=30s FUZZ_PART=1/2
FUZZ_PART ?= 1/1
fuzz:
	@k=$(firstword $(subst /, ,$(FUZZ_PART))); n=$(lastword $(subst /, ,$(FUZZ_PART))); \
	case "$$k/$$n" in [1-9]/[1-9]) [ "$$k" -le "$$n" ] || { echo "make fuzz: FUZZ_PART=$(FUZZ_PART) is not k/n" >&2; exit 2; } ;; \
	*) echo "make fuzz: FUZZ_PART=$(FUZZ_PART) is not k/n" >&2; exit 2 ;; esac; \
	i=0; for spec in $(FUZZ_TARGETS); do \
		i=$$((i + 1)); [ $$(( (i - 1) % n + 1 )) -eq "$$k" ] || continue; \
		pkg=$${spec%%:*}; target=$${spec#*:}; few=; \
		case " $(FUZZ_SLOW) " in *" $$spec "*) few="-fuzzminimizetime 5x" ;; esac; \
		go test ./$$pkg/ -run '^$$' -fuzz "^$$target\$$" -fuzztime $(FUZZTIME) $$few || exit 1; \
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
	agent:90 admission:90 catalog:90 oauth:90 api:90 mcp:90 hass:90 hassconfig:90 platform:90 people:90 \
	server:90
# The address space each process of a mutation run may use, in KiB (ulimit -v). A mutant can make
# a loop allocate without end: with the limit its test fails and the mutant counts as killed;
# without it, it takes the machine's memory and ends the whole run. The tests themselves need
# more than 2 GiB of address space (not of memory).
MUTATION_MEMORY ?= 4194304

## mutation: the mutation tests of MUTATION_PKGS. Gremlins does not reliably enforce a threshold
## with its exit code, so awk checks the score; without a higher timeout coefficient, mutants
## time out when the build cache is warm. Every package runs; it fails at the end if any was low.
mutation:
	@ulimit -v $(MUTATION_MEMORY) || { echo "make mutation: cannot limit the memory of a process" >&2; exit 1; }; \
	failed=; for spec in $(MUTATION_PKGS); do \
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
## and Playwright's Chromium); E2E_RUN picks scenarios by name, e.g. those that drive a
## browser, with scenario 6 whose agent they look for:
## make e2e-ui E2E_RUN='UIScenario06Revoke|InTheBrowser'
E2E_RUN ?= .
E2E_UI = cd e2e && E2E_PLAYWRIGHT=1 go test -tags e2e -count=1 -timeout 30m -v
e2e-ui:
	$(E2E_UI) -run '$(E2E_RUN)' .

## e2e-core: the scenarios without Home Assistant and without a container (e2e/core): the
## gateway on a house for tests, as a process; E2E_PLAYWRIGHT=1 adds the browser (needs make
## web-install and Playwright's Chromium, builds the UI); E2E_CORE_RUN picks tests by name
E2E_CORE_RUN ?= .
E2E_CORE = cd e2e/core && go test -tags e2e -count=1 -timeout 10m -v
e2e-core:
	$(if $(E2E_PLAYWRIGHT),$(MAKE) webui)
	$(E2E_CORE) -run '$(E2E_CORE_RUN)' .

## e2e-core-web: the tests of e2e/core that load the UI, in a browser, and the checks of the
## whole run, as the CI runs them for a change to the UI alone. A test that is no longer
## there is an error: otherwise nothing would run and the check would be green.
E2E_CORE_WEB_TESTS := TestInTheBrowser TestZZLogsContainNoSecrets TestZZTheHouseKeepsTheContract
e2e-core-web:
	@for name in $(E2E_CORE_WEB_TESTS); do \
		grep -q "^func $$name(t \*testing.T)" e2e/core/*_test.go || { echo "make e2e-core-web: no test $$name in e2e/core/" >&2; exit 2; }; \
	done
	$(MAKE) webui
	E2E_PLAYWRIGHT=1 && export E2E_PLAYWRIGHT && $(E2E_CORE) -run '$(call e2e_alternatives,$(E2E_CORE_WEB_TESTS))' .

## e2e-part: make e2e-ui for one part (PART=1 or 2), as the CI runs them. Not through a
## second make: it would read the "$|" in the pattern as one of its variables.
e2e-part:
	@for name in $(E2E_PART1_TESTS) $(E2E_LAST); do \
		grep -q "^func $$name(t \*testing.T)" e2e/*_test.go || { echo "make e2e-part: no test $$name in e2e/" >&2; exit 2; }; \
	done
	@case '$(PART)' in 1|2) ;; *) echo "usage: make e2e-part PART=1|2" >&2; exit 2 ;; esac
	$(if $(filter 1,$(PART)),$(E2E_UI) -run '$(call e2e_alternatives,$(E2E_PART1_TESTS) $(E2E_LAST))' .)
	$(if $(filter 2,$(PART)),$(E2E_UI) -skip '$(call e2e_alternatives,$(E2E_PART1_TESTS))' .)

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
