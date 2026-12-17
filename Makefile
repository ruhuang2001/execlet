BIN := bin
PYTHON ?= python3
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
ARTIFACTS ?= artifacts
MCP_IMAGE ?= execlet-mcp:local
MCP_EXAMPLES ?= examples/mcp
CLI ?= $(BIN)/execletctl
SERVER ?= $(BIN)/execletd
DIST ?= dist
BENCHSTAT_VERSION ?= v0.0.0-20261209194708-331cfee220ce
BENCH_LABEL ?= local
BENCH_COUNT ?= 10
BENCH_PACKAGE ?= ./internal/daemon
BENCH_PATTERN ?= RetainedSnapshot|RollingTail|OutputReaders|SSEReplay|ExecutionAdmission|HistoricalRetention|Journal|MCPWorkspaceScan
BENCHTIME ?= 1s
BEFORE ?= before
AFTER ?= after
API_BASELINE ?=
FUZZTIME ?= 5m
DOCKER_SOCKET ?= $(if $(DOCKER_HOST),$(DOCKER_HOST),$(shell docker context inspect --format '{{.Endpoints.docker.Host}}'))
GOLANGCI_LINT ?= golangci-lint
CHECK_BASE ?= $(if $(COMMENT_BASE),$(COMMENT_BASE),HEAD)
QUALITY_DEPS := .venv/quality/requirements.stamp
COMMENT_PYTHON := .venv/comment-lint/bin/python
COMMENT_DEPS := .venv/comment-lint/requirements.stamp
LDFLAGS := -X main.version=$(VERSION)

.PHONY: build test vet lint comment-lint-env comment-lint comment-lint-e2e race fmt check-commit install-hooks python-build python-e2e typescript typescript-check typescript-e2e clean bench bench-reference bench-compare bench-profile quality-tools python-quality go-fmt-check shell-check actionlint api-compatibility check verify verify-e2e
.PHONY: release-preflight pilot soak soak-extended mcp-image journal-e2e fuzz guest-test docs-contract verify-host verify-sdk verify-docker

build: agent
	go build -ldflags '$(LDFLAGS)' -o $(BIN)/execletd ./cmd/execletd
	go build -ldflags '$(LDFLAGS)' -o $(BIN)/execletctl ./cmd/execletctl

test:
	go test ./...

race:
	go test -race ./...

vet:
	go vet ./...

lint: comment-lint
	$(GOLANGCI_LINT) run ./...

$(COMMENT_DEPS): scripts/comment-lint/requirements.txt scripts/python-tools.sh scripts/comment-lint/check.py
	PYTHON="$(PYTHON)" bash scripts/python-tools.sh requirements .venv/comment-lint $<
	$(COMMENT_PYTHON) scripts/comment-lint/check.py --prefetch
	@touch $@

comment-lint-env: $(COMMENT_DEPS)

comment-lint: comment-lint-env
	$(COMMENT_PYTHON) scripts/comment-lint/check.py $(if $(COMMENT_BASE),--base "$(COMMENT_BASE)")

comment-lint-e2e: comment-lint-env
	$(COMMENT_PYTHON) scripts/comment-lint/e2e.py "$(ARTIFACTS)/comment-lint/e2e.json"

fmt:
	gofmt -l -w .

check-commit:
	./scripts/check-commit-msg.sh "HEAD~1..HEAD"

install-hooks:
	git config core.hooksPath .githooks

quality-tools:
	bash scripts/install-quality-tools.sh

$(QUALITY_DEPS): scripts/quality-tools/requirements.txt scripts/python-tools.sh
	PYTHON="$(PYTHON)" bash scripts/python-tools.sh requirements .venv/quality $<
	@touch $@

python-quality: $(QUALITY_DEPS)
	.venv/quality/bin/ruff check sandbox-python/src/execlet
	.venv/quality/bin/ruff format --check sandbox-python/src/execlet
	.venv/quality/bin/pyright -p sandbox-python

go-fmt-check:
	@set -e; unformatted_files="$$(git ls-files -z --cached --others --exclude-standard -- '*.go' | xargs -0 gofmt -l)"; \
	if [ -n "$$unformatted_files" ]; then printf '%s\n' "$$unformatted_files"; exit 1; fi

shell-check: quality-tools
	PATH="$(CURDIR)/.tools/bin:$$PATH" BASE="$(CHECK_BASE)" bash scripts/check-shell.sh

actionlint: quality-tools
	PATH="$(CURDIR)/.tools/bin:$$PATH" actionlint .github/workflows/*.yml

api-compatibility: quality-tools typescript $(QUALITY_DEPS)
	$(PYTHON) -B scripts/check-api-compatibility.py --baseline "$(API_BASELINE)" --out "$(ARTIFACTS)/compatibility"

docs-contract: docs-check
	go test ./api ./sandbox-go

.PHONY: static-checks typescript-build guest-idle-bench
static-checks: go-fmt-check shell-check actionlint comment-lint comment-lint-e2e docs-check python-quality api-compatibility

check: static-checks lint docs-contract

guest-test:
	@mkdir -p "$(ARTIFACTS)/guest-linux"
	@if [ "$$(go env GOOS)" = linux ]; then \
		go -C sandbox-agent test -count=1 -v ./...; \
	else \
		GOOS=linux GOARCH="$$(docker info --format '{{.Architecture}}' | sed -e 's/aarch64/arm64/' -e 's/x86_64/amd64/')" CGO_ENABLED=0 \
		go -C sandbox-agent test -c -o "$(abspath $(ARTIFACTS))/guest-linux/guest.test" ./cmd/guest && \
		docker run --rm --network none -v "$(abspath $(ARTIFACTS))/guest-linux/guest.test:/guest.test:ro" alpine:3.21 /guest.test -test.v; \
	fi

verify-host: static-checks lint vet race build
	go -C scripts/goleak-e2e vet ./...

verify-docker:
	bash scripts/e2e.sh "$(ARTIFACTS)/e2e"
	bash scripts/e2e-docker-backend.sh "$(ARTIFACTS)/e2e"
	bash scripts/e2e-stdin.sh "$(ARTIFACTS)/stdin-e2e"
	bash scripts/e2e-files.sh "$(ARTIFACTS)/files-e2e" "$(ARTIFACTS)/stdin-e2e"
	bash scripts/e2e-observability.sh "$(ARTIFACTS)/observability-e2e"

verify-sdk: build
	SDK_INSTALLED=0 PYTHON="$(PYTHON)" bash scripts/e2e-python.sh "$(ARTIFACTS)/python-e2e"
	"$(ARTIFACTS)/python-e2e/venv/bin/python" -B -m unittest discover -s sandbox-python/tests
	bash scripts/e2e-typescript.sh "$(ARTIFACTS)/typescript-e2e"
	node --test sandbox-ts/tests/*.test.mjs

verify-e2e: build
	$(PYTHON) -B scripts/verify-e2e.py --out "$(ARTIFACTS)" --make "$(MAKE)"

verify:
	$(MAKE) verify-host verify-e2e ARTIFACTS="$(if $(filter file,$(origin ARTIFACTS)),artifacts/verify-$(shell date -u +%Y%m%dT%H%M%SZ),$(ARTIFACTS))"

fuzz:
	bash scripts/fuzz.sh "$(ARTIFACTS)/fuzz" "$(FUZZTIME)"

bench:
	bash scripts/bench.sh "$(ARTIFACTS)" "$(BENCH_LABEL)" "$(BENCH_COUNT)" '$(BENCH_PATTERN)' "$(BENCHTIME)"

bench-reference:
	bash scripts/bench-reference.sh "$(ARTIFACTS)" "$(BENCH_LABEL)" "$(BENCH_REF)" "$(BENCH_COUNT)" '$(BENCH_PATTERN)' "$(BENCHTIME)"

bench-compare:
	bash scripts/bench-compare.sh "$(ARTIFACTS)" "$(BEFORE)" "$(AFTER)" "$(BENCHSTAT_VERSION)"

bench-profile:
	bash scripts/bench-profile.sh "$(ARTIFACTS)" "$(BENCH_LABEL)" "$(PROFILE)" '$(BENCH_PATTERN)' "$(BENCHTIME)" "$(BENCH_PACKAGE)"

python-build:
	PYTHON="$(PYTHON)" bash scripts/python-tools.sh dist "$(ARTIFACTS)/python-dist"
	$(PYTHON) scripts/check-sdk-wheel.py "$(ARTIFACTS)/python-dist"/execlet-*.whl

python-e2e:
	PYTHON=$(PYTHON) bash scripts/e2e-python.sh "$(ARTIFACTS)/python-e2e"

clean:
	rm -rf $(BIN)

docs-openapi:
	$(PYTHON) scripts/sync-docs-openapi.py

docs-check:
	$(PYTHON) scripts/sync-docs-openapi.py --check

typescript-build:
	cd sandbox-ts && npm ci && npm run build

typescript: typescript-build
	cd sandbox-ts && npm run check && npm run lint && npm run api-report

typescript-check: typescript

typescript-e2e:
	bash scripts/e2e-typescript.sh "$(ARTIFACTS)/typescript-e2e"

mcp-image:
	docker build -t "$(MCP_IMAGE)" "$(MCP_EXAMPLES)"

release-preflight:
	$(PYTHON) scripts/release-preflight.py $(if $(ARCHIVE),--archive "$(ARCHIVE)",--dist "$(DIST)") --docs docs/quickstart.md --out "$(ARTIFACTS)/release-preflight.json"

pilot:
	$(PYTHON) scripts/pilot.py --cli "$(CLI)" --server "$(SERVER)" --image "$(MCP_IMAGE)" --demo "$(MCP_EXAMPLES)/demo" --out "$(ARTIFACTS)/pilot.json"

soak: SOAK_DURATION ?= 60
soak: SOAK_CONCURRENCY ?= 4
soak-extended: SOAK_DURATION ?= 300
soak-extended: SOAK_CONCURRENCY ?= 8
soak:
	$(PYTHON) scripts/soak.py --server "$(SERVER)" --image "$(MCP_IMAGE)" --duration "$(SOAK_DURATION)" --concurrency "$(SOAK_CONCURRENCY)" --restart --out "$(ARTIFACTS)/soak.json"

soak-extended:
	$(MAKE) soak SOAK_DURATION="$(SOAK_DURATION)" SOAK_CONCURRENCY="$(SOAK_CONCURRENCY)" ARTIFACTS="$(ARTIFACTS)/extended"

.PHONY: agent
agent: internal/dockerbackend/guestbin/guest-linux-amd64 internal/dockerbackend/guestbin/guest-linux-arm64

internal/dockerbackend/guestbin/guest-linux-%: $(wildcard sandbox-agent/cmd/guest/*.go internal/guestprotocol/*.go sandbox-agent/go.*)
	cd sandbox-agent && GOFLAGS= CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -trimpath -ldflags='-s -w' -o ../$@ ./cmd/guest

.PHONY: recovery-e2e lifetime-e2e retention-e2e sse-e2e goleak-e2e feature-e2e runtime-e2e runtime-image volumes-e2e browser-e2e docs-openapi docs-check

goleak-e2e: agent
	go -C scripts/goleak-e2e run . --docker "$(DOCKER_SOCKET)" --out "$(abspath $(ARTIFACTS))/goleak-e2e/acceptance.json"
	go -C scripts/goleak-e2e run . --self-check --out "$(abspath $(ARTIFACTS))/goleak-e2e/control.json"

recovery-e2e: build
	$(PYTHON) scripts/e2e-recovery.py --server "$(SERVER)" --out "$(ARTIFACTS)"/recovery/acceptance.json

lifetime-e2e: build
	$(PYTHON) -B scripts/e2e-lifetime.py --server "$(SERVER)" --out "$(ARTIFACTS)"/lifetime

retention-e2e: build
	$(PYTHON) -B scripts/e2e-retention-reaper.py --server "$(SERVER)" --out "$(ARTIFACTS)"/retention-reaper

sse-e2e: build
	$(PYTHON) -B scripts/e2e-sse-write-deadline.py --server "$(SERVER)" --out "$(ARTIFACTS)"/sse-write-deadline

journal-e2e: build
	$(PYTHON) -B scripts/e2e-journal-performance.py --server "$(SERVER)" --out "$(ARTIFACTS)"/journal-e2e

guest-idle-bench: build
	$(PYTHON) scripts/e2e-guest-idle.py --server "$(SERVER)" --out "$(ARTIFACTS)"/bench/guest-idle.json

.PHONY: lifecycle-e2e storage-e2e mcp-e2e guest-e2e
feature-e2e: lifecycle-e2e storage-e2e mcp-e2e guest-e2e

lifecycle-e2e: lifetime-e2e retention-e2e sse-e2e

storage-e2e: journal-e2e
	$(PYTHON) scripts/e2e-output-retention.py --server "$(SERVER)" --out "$(ARTIFACTS)"/output-retention
	$(PYTHON) scripts/e2e-templates.py --out "$(ARTIFACTS)"/templates
	$(PYTHON) scripts/e2e-prewarm.py --samples 2 --out "$(ARTIFACTS)"/prewarm-e2e
	$(PYTHON) scripts/e2e-prewarm-shutdown.py --out "$(ARTIFACTS)"/prewarm-shutdown

mcp-e2e: agent
	$(PYTHON) scripts/e2e-mcp.py "$(ARTIFACTS)"/mcp-e2e

guest-e2e: build typescript-build
	$(PYTHON) scripts/e2e-guest.py --samples 2 --out "$(ARTIFACTS)"/guest
	$(PYTHON) scripts/e2e-guest-faults.py --out "$(ARTIFACTS)"/guest-faults
	$(PYTHON) scripts/e2e-guest-boundaries.py --out "$(ARTIFACTS)"/guest-boundaries
	$(PYTHON) scripts/guest-transport-probe.py --out "$(ARTIFACTS)"/guest-transport
	$(PYTHON) scripts/e2e-terminal.py --out "$(ARTIFACTS)"/terminal
	$(PYTHON) scripts/e2e-terminal-sdks.py --out "$(ARTIFACTS)"/terminal-sdks
	$(PYTHON) scripts/egress-e2e/run.py --out "$(ARTIFACTS)"/egress

runtime-image:
	docker build --target minimal -t execlet-guest:minimal -f examples/guest/Dockerfile.agent-minimal examples/guest

runtime-e2e: build runtime-image
	$(PYTHON) scripts/e2e-runtime.py --out "$(ARTIFACTS)"/runtime
	$(PYTHON) scripts/e2e-volumes.py --out "$(ARTIFACTS)"/volumes
	$(PYTHON) scripts/e2e-templates.py --runtime runsc --out "$(ARTIFACTS)"/runsc-template

volumes-e2e: build runtime-image
	$(PYTHON) scripts/e2e-volumes.py --out "$(ARTIFACTS)"/volumes

browser-e2e: build
	$(PYTHON) scripts/e2e-playwright.py --out "$(ARTIFACTS)"/browser
