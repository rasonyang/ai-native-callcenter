# SPDX-License-Identifier: Apache-2.0
.DEFAULT_GOAL := help
SHELL := /bin/bash

BIN     := bin/aicc
WEB     := web
COMPOSE := deploy/dev/docker-compose.yml

.PHONY: help
help: ## List targets
	@grep -hE '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk -F':.*?## ' '{printf "  %-16s %s\n", $$1, $$2}'

.PHONY: dev-up
dev-up: ## Start development PostgreSQL
	docker compose -f $(COMPOSE) up -d

.PHONY: dev-down
dev-down: ## Stop development PostgreSQL
	docker compose -f $(COMPOSE) down

STACK := deploy/docker-compose.yml

.PHONY: stack-up
stack-up: ## Start the whole product on this machine, seeded
	docker compose -f $(STACK) up -d

.PHONY: stack-config
stack-config: ## Validate the stack's compose files: the base, each overlay, and the stamped release overlay
	@set -euo pipefail; \
	export FS_EXTERNAL_IP=192.0.2.10 FS_LOCAL_IP=192.0.2.10; \
	rel=$$(mktemp -d)/compose.release.yml; \
	trap 'rm -rf "$$(dirname "$$rel")"' EXIT; \
	sed 's/@TAG@/v0.0.0/g' deploy/compose.release.yml.in > "$$rel"; \
	for os in "" deploy/compose.linux.yml deploy/compose.macos.yml; do \
	  for r in "" "$$rel"; do \
	    echo "compose config: $(STACK)$${r:+ + release}$${os:+ + $$os}"; \
	    docker compose -f $(STACK) $${r:+-f "$$r"} $${os:+-f "$$os"} config -q; \
	    docker compose -f $(STACK) $${r:+-f "$$r"} $${os:+-f "$$os"} config --format json | python3 scripts/stack-volumes-check.py; \
	    if [ -n "$$r" ]; then \
	      docker compose -f $(STACK) -f "$$r" $${os:+-f "$$os"} config --format json | python3 scripts/stack-pull-policy-check.py; \
	    fi; \
	    echo "compose config: $(STACK)$${r:+ + release}$${os:+ + $$os} + deploy/compose.carrier.yml"; \
	    PSTN_GATEWAY_HOST=203.0.113.9 PSTN_GATEWAY_PORT=5060 \
	      docker compose -f $(STACK) $${r:+-f "$$r"} $${os:+-f "$$os"} -f deploy/compose.carrier.yml config -q; \
	    PSTN_GATEWAY_HOST=203.0.113.9 PSTN_GATEWAY_PORT=5060 \
	      docker compose -f $(STACK) $${r:+-f "$$r"} $${os:+-f "$$os"} -f deploy/compose.carrier.yml config --format json | python3 scripts/stack-volumes-check.py; \
	    if [ -n "$$r" ]; then \
	      PSTN_GATEWAY_HOST=203.0.113.9 PSTN_GATEWAY_PORT=5060 \
	        docker compose -f $(STACK) -f "$$r" $${os:+-f "$$os"} -f deploy/compose.carrier.yml config --format json | python3 scripts/stack-pull-policy-check.py; \
	    fi; \
	  done; \
	done; \
	echo "compose config: the carrier overlay without PSTN_GATEWAY_HOST must be refused"; \
	if docker compose -f $(STACK) -f deploy/compose.carrier.yml config -q 2>/dev/null; then \
	  echo "stack-config: compose.carrier.yml was accepted without PSTN_GATEWAY_HOST" >&2; exit 1; \
	fi

.PHONY: installer-check
installer-check: ## Check the one-line installer: shellcheck, its unit tests, the compose files, a dry release bundle
	@command -v shellcheck >/dev/null 2>&1 || { \
	  echo "installer-check: shellcheck is not installed (apt-get install shellcheck, or brew install shellcheck)" >&2; \
	  exit 1; }
	shellcheck -s sh deploy/install.sh deploy/install_test.sh scripts/release-bundle.sh scripts/installer-smoke.sh deploy/postgres/lua-role.sh
	sh deploy/install_test.sh
	$(MAKE) stack-config
	@set -euo pipefail; \
	out=$$(mktemp -d); \
	trap 'rm -rf "$$out"' EXIT; \
	scripts/release-bundle.sh v0.0.0-check "$$out"; \
	cd "$$out"; \
	if command -v sha256sum >/dev/null 2>&1; then sha256sum -c checksums.txt; else shasum -a 256 -c checksums.txt; fi; \
	list=$$(tar -tzf aicc-deploy-v0.0.0-check.tar.gz); \
	for f in compose.carrier.yml freeswitch/examples/pstn_gateway.xml freeswitch/examples/00_pstn_gateway.xml; do \
	  echo "$$list" | grep -qx "./$$f" || { echo "installer-check: the bundle does not hold $$f" >&2; exit 1; }; \
	  echo "bundle holds $$f"; \
	done

.PHONY: stack-down
stack-down: ## Stop the stack (add ARGS=-v to discard its data)
	docker compose -f $(STACK) down $(ARGS)

.PHONY: stack-logs
stack-logs: ## Follow the stack's application log
	docker compose -f $(STACK) logs -f aicc

.PHONY: e2e-up
e2e-up: ## Start the isolated end-to-end environment (internal network, fresh database; deploy/e2e/README.md)
	deploy/e2e/e2e.sh up

.PHONY: e2e-smoke
e2e-smoke: ## Place one AI outbound call in the end-to-end environment and check the dialog and the CDR
	deploy/e2e/e2e.sh smoke

.PHONY: e2e-campaign
e2e-campaign: ## Run the campaign scenarios and probes in the end-to-end environment (two campaigns, US and CN; a few minutes)
	deploy/e2e/e2e.sh campaign

.PHONY: e2e-capacity
e2e-capacity: ## Run the capacity scenarios (bot-slot overflow, DID line limit) in the end-to-end environment, each in its own application start
	deploy/e2e/e2e.sh capacity

.PHONY: e2e-frequency
e2e-frequency: ## Run the test-number case (two campaigns in a row on a listed number, then a hold's release reported from the first read) in an application start with a 24 h frequency window
	deploy/e2e/e2e.sh frequency

.PHONY: e2e-dailycap
e2e-dailycap: ## Run the daily dial cap case (one number dialled to the cap of 3, no further) in an application start with that cap
	deploy/e2e/e2e.sh dailycap

.PHONY: e2e-refusedrun
e2e-refusedrun: ## Run the carrier-refusal breaker case (a callee that 404s the first numbers pauses the campaign; a resume dials them again) in an application start with the breaker at 3
	deploy/e2e/e2e.sh refusedrun

.PHONY: e2e-carrier-timeout
e2e-carrier-timeout: ## Run the carrier's 408 case (a ringing callee that answers 408 after 25 s) in a campaign of its own with the default 2 h NO_ANSWER interval
	deploy/e2e/e2e.sh carrier-timeout

.PHONY: e2e-callerfirst
e2e-callerfirst: ## Run the caller-first case (AI outbound calls that listen to the callee's greeting before they open) in the end-to-end environment
	deploy/e2e/e2e.sh callerfirst

.PHONY: e2e-assistant
e2e-assistant: ## Run the call-assistant case (a Chinese campaign whose scripted callee repeats a question word for word, and a control that rewords it) in the end-to-end environment
	deploy/e2e/e2e.sh assistant

.PHONY: e2e-greeting-cut
e2e-greeting-cut: ## Run the greeting-cut case (AI outbound calls whose callee says 喂 over the opening, on an engine that cuts by itself) in the end-to-end environment
	deploy/e2e/e2e.sh greeting-cut

.PHONY: e2e-conversation
e2e-conversation: ## Run the conversation case (one AI outbound call whose callee's turns follow the bot) in the end-to-end environment
	deploy/e2e/e2e.sh conversation

.PHONY: e2e-transcriptlag
e2e-transcriptlag: ## Run the late-transcript case (a caller line transcribed after the bot's reaction is marked and keeps its speaking time, #587) in the end-to-end environment
	deploy/e2e/e2e.sh transcriptlag

.PHONY: e2e-multi-up
e2e-multi-up: ## Start the two-instance overlay (two aicc and two switches, one database, S3 recordings)
	deploy/e2e/e2e.sh multi-up

.PHONY: e2e-multi-smoke
e2e-multi-smoke: ## Run the smoke against instance 1 and instance 2 of the two-instance overlay
	deploy/e2e/e2e.sh multi-smoke

.PHONY: e2e-multi-start-together
e2e-multi-start-together: ## Start both overlay instances at once on an empty database and check readiness, the one migration and refusals
	deploy/e2e/e2e.sh multi-start-together

.PHONY: e2e-multi-kill
e2e-multi-kill: ## Kill instance 2 while instance 1 has a call up, restart it, and check the post-call RUNNING boundary
	deploy/e2e/e2e.sh multi-kill

.PHONY: e2e-multi-campaign
e2e-multi-campaign: ## Run the two-instance campaign-ownership cases (two campaigns, move, crash, breaker, turning ids on)
	deploy/e2e/e2e.sh multi-campaign

.PHONY: e2e-multi-waiting
e2e-multi-waiting: ## Run the two-instance waiting-line and event-id cases (each instance answers for its own switch)
	deploy/e2e/e2e.sh multi-waiting

.PHONY: e2e-multi-queues
e2e-multi-queues: ## Run the queue cases on the two-instance overlay (a queue change reaches switch 2 through POST /queues/reload)
	deploy/e2e/e2e.sh multi-queues

.PHONY: e2e-multi-agents
e2e-multi-agents: ## Run the agent cases on the two-instance overlay (sign-in, state and sign-out through either instance read the same on both)
	deploy/e2e/e2e.sh multi-agents

.PHONY: e2e-multi-hold
e2e-multi-hold: ## Run the queue-call cases on the two-instance overlay (another switch loading mod_callcenter does not free an agent who is talking)
	deploy/e2e/e2e.sh multi-hold

.PHONY: e2e-down
e2e-down: ## Collect logs and remove the end-to-end environment, its volumes and its network
	deploy/e2e/e2e.sh down

.PHONY: image
image: ## Build the container image (VERSION=v0.1.0 stamps `aicc version`)
	docker build --build-arg VERSION=$(VERSION) -t aicc:$(if $(VERSION),$(VERSION),dev) .

.PHONY: fs-image
fs-image: ## Build the switch image locally for this machine's architecture (LOAD; VERSION defaults to dev)
	VERSION=$(if $(VERSION),$(VERSION),dev) PLATFORM=$(if $(PLATFORM),$(PLATFORM),linux/$(shell uname -m | sed -e s/x86_64/amd64/ -e s/aarch64/arm64/)) \
	LOAD=1 IMAGE=$(if $(FS_IMAGE),$(FS_IMAGE),aicc-freeswitch) freeswitch/build.sh

.PHONY: fs-push
fs-push: ## Build and push the multi-arch switch image by hand (VERSION=v0.1.0 required; refuses a dirty tree). A release is pushed by the release workflow
	VERSION=$(VERSION) freeswitch/build.sh

# The generated files name the sqlc that wrote them, so any other version
# rewrites every header. CI installs exactly this one (sqlc-install).
SQLC_VERSION := 1.31.1

.PHONY: sqlc-install
sqlc-install: ## Install the pinned sqlc (needs cgo)
	go install github.com/sqlc-dev/sqlc/cmd/sqlc@v$(SQLC_VERSION)

.PHONY: sqlc-check
sqlc-check: ## CI gate: committed sqlc code matches the migrations and queries
	@test "$$(sqlc version)" = "v$(SQLC_VERSION)" \
		|| { echo "sqlc-check: need sqlc v$(SQLC_VERSION), have $$(sqlc version 2>/dev/null || echo none) (make sqlc-install)"; exit 1; }
	sqlc generate
	git diff --exit-code -- internal/store/queries
	@untracked=$$(git ls-files --others --exclude-standard -- internal/store/queries); \
		test -z "$$untracked" || { echo "$$untracked"; echo 'untracked generated files'; exit 1; }

REDOCLY := $(WEB)/node_modules/.bin/redocly

.PHONY: api-lint
api-lint: ## Lint the API contract (docs/openapi.json)
	$(REDOCLY) lint docs/openapi.json

.PHONY: api-generate
api-generate: ## Regenerate Go + TS API code from the contract
	scripts/api-generate.sh

.PHONY: scopemap-check
scopemap-check: ## CI gate: every contract operation is in the scope map (docs/auth/scopemap.py)
	python3 docs/auth/scopemap.py

.PHONY: api-check
api-check: api-lint scopemap-check ## CI gate: contract lints, the scope map agrees with it, and committed generated code matches it
	scripts/api-generate.sh
	git diff --exit-code -- internal/api web/src/generated
	@test -z "$$(git status --porcelain -- internal/api web/src/generated)" \
		|| { git status --short -- internal/api web/src/generated; echo 'untracked generated files'; exit 1; }

.PHONY: api-docs
api-docs: ## Render the API reference a full release publishes on GitHub Pages into bin/api-docs (serve it, open /api/)
	scripts/api-docs.sh

BASE ?= main
# Breaking changes that were reviewed and accepted, one pinned line each.
API_BREAKING_IGNORE ?= .oasdiff-breaking-ignore.txt

.PHONY: api-breaking
api-breaking: ## Fail on undeclared breaking API changes vs BASE (default main)
	@base_spec=$$(mktemp); \
	if git show $(BASE):docs/openapi.json > $$base_spec 2>/dev/null; then \
		scripts/api-breaking.sh $$base_spec docs/openapi.json $(API_BREAKING_IGNORE); status=$$?; \
	else \
		echo "no contract on $(BASE); nothing to compare"; status=0; \
	fi; \
	rm -f $$base_spec; exit $$status

.PHONY: api-breaking-test
api-breaking-test: ## Unit-test scripts/api-breaking.sh (shellcheck, then scripts/api-breaking_test.sh)
	@command -v shellcheck >/dev/null 2>&1 || { \
	  echo "api-breaking-test: shellcheck is not installed (apt-get install shellcheck, or brew install shellcheck)" >&2; \
	  exit 1; }
	shellcheck -s sh scripts/api-breaking.sh scripts/api-breaking_test.sh
	sh scripts/api-breaking_test.sh

.PHONY: build
build: web-build ## Build the single executable with the SPA embedded
	go build -o $(BIN) ./cmd/aicc

.PHONY: run
run: ## Run the server (expects dev-up and a built SPA, or use the Vite dev server)
	go run ./cmd/aicc

# Without AICC_TEST_DATABASE_URL every test that calls scratchDB skips and the
# run stays green (see the comment in .github/workflows/ci.yml), so say so
# after the suite, where it is not buried, whether the suite passed or failed.
TEST_DATABASE_URL := postgres://aicc:aicc@127.0.0.1:5432/aicc?sslmode=disable

.PHONY: test
test: ## Run Go (with -race) and frontend tests, as CI does
	@status=0; \
	( set -x; go test -race ./... && cd $(WEB) && npm run test ) || status=$$?; \
	if [ -z "$${AICC_TEST_DATABASE_URL:-}" ]; then \
	  printf '%s\n' '' \
	    '************************************************************************' \
	    'WARNING: AICC_TEST_DATABASE_URL is unset, so every database test was' \
	    'SKIPPED: migrations, store, and much of seed and httpapi. CI runs them.' \
	    'To run them here, start PostgreSQL (make dev-up), then:' \
	    "  AICC_TEST_DATABASE_URL='$(TEST_DATABASE_URL)' make test" \
	    '************************************************************************' >&2; \
	fi; \
	exit $$status

# Layout tests in real Chromium (web/vitest.browser.config.ts). Not part of
# `make test`: they need a browser, installed once with the command below, and
# CI runs them in their own workflow (.github/workflows/web-layout.yml).
.PHONY: test-browser
test-browser: ## Run the web layout tests in headless Chromium (first time: cd web && npx playwright install chromium)
	cd $(WEB) && npm run test:browser

# A new or changed test with goroutines, fakes, sockets or timers runs here
# before its pull request (CONTRIBUTING.md): PKG is required and never ./...
COUNT ?= 20

.PHONY: test-stress
test-stress: ## Stress tests the way CI loads them: PKG=./internal/x [RUN=TestY] [COUNT=20] [CPU=1,2,8] [CORES=4]
	@PKG='$(PKG)' RUN='$(RUN)' COUNT='$(COUNT)' CPU='$(CPU)' CORES='$(CORES)' scripts/test-stress.sh

.PHONY: lint
lint: ## Vet Go code and lint the frontend
	go vet ./...
	gofmt -l . | grep -v node_modules && exit 1 || true
	cd $(WEB) && npx oxlint .
	scripts/check-web-lockfile.sh
	$(MAKE) changelog-check

.PHONY: changelog-preview
changelog-preview: ## Print the pending changelog entries assembled from changelog.d/
	@scripts/changelog.sh preview

.PHONY: changelog-check
changelog-check: ## Check changelog.d/ fragments and that CHANGELOG.md has no Unreleased section
	@scripts/changelog.sh check

.PHONY: changelog-test
changelog-test: ## Unit-test scripts/changelog.sh (shellcheck, then scripts/changelog_test.sh)
	@command -v shellcheck >/dev/null 2>&1 || { \
	  echo "changelog-test: shellcheck is not installed (apt-get install shellcheck, or brew install shellcheck)" >&2; \
	  exit 1; }
	shellcheck -s sh scripts/changelog.sh scripts/changelog_test.sh
	sh scripts/changelog_test.sh

.PHONY: release-notes-test
release-notes-test: ## Unit-test scripts/release-notes.sh (shellcheck, then scripts/release-notes_test.sh)
	@command -v shellcheck >/dev/null 2>&1 || { \
	  echo "release-notes-test: shellcheck is not installed (apt-get install shellcheck, or brew install shellcheck)" >&2; \
	  exit 1; }
	shellcheck -s bash scripts/release-notes.sh scripts/release-notes_test.sh
	bash scripts/release-notes_test.sh

.PHONY: web-lock-fix
web-lock-fix: ## Point web/package-lock.json back at registry.npmjs.org after an install behind a mirror (#525)
	scripts/check-web-lockfile.sh --fix

.PHONY: web-dev
web-dev: ## Run the Vite dev server (proxies /api to :8080)
	cd $(WEB) && npm run dev

.PHONY: web-build
web-build: ## Build the SPA into web/dist for embedding
	cd $(WEB) && npm run build

.PHONY: clean
clean: ## Remove build output
	rm -rf $(BIN) $(WEB)/dist/assets $(WEB)/dist/index.html
