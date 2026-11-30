BIN := bin
PYTHON ?= python3
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
ARTIFACTS ?= artifacts
MCP_IMAGE ?= execlet-mcp:local
MCP_EXAMPLES ?= examples/mcp
CLI ?= $(BIN)/execletctl
SERVER ?= $(BIN)/execletd
DIST ?= dist
COMMENT_PYTHON := .venv/comment-lint/bin/python
COMMENT_DEPS := .venv/comment-lint/requirements.stamp
LDFLAGS := -X main.version=$(VERSION)

.PHONY: build test vet lint comment-lint-env comment-lint comment-lint-e2e race fmt check-commit install-hooks python-build python-e2e typescript typescript-e2e clean
.PHONY: release-preflight pilot soak mcp-image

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
	golangci-lint run ./...

$(COMMENT_DEPS): scripts/comment-lint/requirements.txt scripts/python-tools.sh
	PYTHON="$(PYTHON)" bash scripts/python-tools.sh requirements .venv/comment-lint $<
	@touch $@

comment-lint-env: $(COMMENT_DEPS)

comment-lint: comment-lint-env
	$(COMMENT_PYTHON) scripts/comment-lint/check.py $(if $(COMMENT_BASE),--base "$(COMMENT_BASE)")

comment-lint-e2e: comment-lint-env
	$(COMMENT_PYTHON) scripts/comment-lint/e2e.py artifacts/comment-lint/e2e.json

fmt:
	gofmt -l -w .

check-commit:
	./scripts/check-commit-msg.sh "HEAD~1..HEAD"

install-hooks:
	git config core.hooksPath .githooks

python-build:
	PYTHON="$(PYTHON)" bash scripts/python-tools.sh dist artifacts/python-dist
	$(PYTHON) scripts/check-sdk-wheel.py artifacts/python-dist/execlet-*.whl

python-e2e:
	PYTHON=$(PYTHON) bash scripts/e2e-python.sh artifacts/python-e2e

clean:
	rm -rf $(BIN)

docs-openapi:
	$(PYTHON) scripts/sync-docs-openapi.py

docs-check:
	$(PYTHON) scripts/sync-docs-openapi.py --check

typescript:
	cd sandbox-ts && npm ci && npm run build && npm run check

typescript-e2e:
	bash scripts/e2e-typescript.sh artifacts/typescript-e2e

mcp-image:
	docker build -t "$(MCP_IMAGE)" "$(MCP_EXAMPLES)"

release-preflight:
	$(PYTHON) scripts/release-preflight.py $(if $(ARCHIVE),--archive "$(ARCHIVE)",--dist "$(DIST)") --docs docs/quickstart.md --out "$(ARTIFACTS)/release-preflight.json"

pilot:
	$(PYTHON) scripts/pilot.py --cli "$(CLI)" --server "$(SERVER)" --image "$(MCP_IMAGE)" --demo "$(MCP_EXAMPLES)/demo" --out "$(ARTIFACTS)/pilot.json"

soak:
	$(PYTHON) scripts/soak.py --server "$(SERVER)" --image "$(MCP_IMAGE)" --duration 60 --concurrency 4 --restart --out "$(ARTIFACTS)/soak.json"

.PHONY: agent
agent: internal/dockerbackend/guestbin/guest-linux-amd64 internal/dockerbackend/guestbin/guest-linux-arm64

internal/dockerbackend/guestbin/guest-linux-%: $(wildcard sandbox-agent/cmd/guest/*.go internal/guestprotocol/*.go sandbox-agent/go.*)
	cd sandbox-agent && GOFLAGS= CGO_ENABLED=0 GOOS=linux GOARCH=$* go build -trimpath -ldflags='-s -w' -o ../$@ ./cmd/guest

.PHONY: recovery-e2e feature-e2e runtime-e2e runtime-image volumes-e2e browser-e2e docs-openapi docs-check

recovery-e2e: build
	$(PYTHON) scripts/e2e-recovery.py --server $(SERVER) --out $(ARTIFACTS)/recovery/acceptance.json

feature-e2e: build typescript
	$(PYTHON) scripts/e2e-mcp.py $(ARTIFACTS)/mcp-e2e
	$(PYTHON) scripts/e2e-guest.py --samples 2 --out $(ARTIFACTS)/guest
	$(PYTHON) scripts/e2e-guest-faults.py --out $(ARTIFACTS)/guest-faults
	$(PYTHON) scripts/e2e-guest-boundaries.py --out $(ARTIFACTS)/guest-boundaries
	$(PYTHON) scripts/guest-transport-probe.py --out $(ARTIFACTS)/guest-transport
	$(PYTHON) scripts/e2e-terminal.py --out $(ARTIFACTS)/terminal
	$(PYTHON) scripts/e2e-terminal-sdks.py --out $(ARTIFACTS)/terminal-sdks
	$(PYTHON) scripts/e2e-guest-idle.py --server bin/execletd --out $(ARTIFACTS)/guest-idle/acceptance.json
	$(PYTHON) scripts/e2e-output-retention.py --out $(ARTIFACTS)/output-retention
	$(PYTHON) scripts/egress-e2e/run.py --out $(ARTIFACTS)/egress
	$(PYTHON) scripts/e2e-templates.py --out $(ARTIFACTS)/templates
	$(PYTHON) scripts/e2e-prewarm.py --samples 2 --out $(ARTIFACTS)/prewarm-e2e
	$(PYTHON) scripts/e2e-prewarm-shutdown.py --out $(ARTIFACTS)/prewarm-shutdown

runtime-image:
	docker build --target minimal -t execlet-guest:minimal -f examples/guest/Dockerfile.agent-minimal examples/guest

runtime-e2e: build runtime-image
	$(PYTHON) scripts/e2e-runtime.py --out $(ARTIFACTS)/runtime
	$(PYTHON) scripts/e2e-volumes.py --out $(ARTIFACTS)/volumes
	$(PYTHON) scripts/e2e-templates.py --runtime runsc --out $(ARTIFACTS)/runsc-template

volumes-e2e: build runtime-image
	$(PYTHON) scripts/e2e-volumes.py --out $(ARTIFACTS)/volumes

browser-e2e: build
	$(PYTHON) scripts/e2e-playwright.py --out $(ARTIFACTS)/browser
