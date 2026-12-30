.PHONY: build test test-integration test-e2e vet run clean build-all docker-up docker-down lint generate adr-index \
        frontend-install frontend-build build-with-ui

BINARY_NAME ?= lgb
VERSION ?= dev
COMMIT ?= $(shell git rev-parse --short HEAD 2>/dev/null || echo none)
DATE ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
# LDFLAGS injects build metadata into internal/version per MVP-FND-1.7 and design §25.
# Target: -X github.com/fgjcarlos/lgb/internal/version.{Version,Commit,Date}
LDFLAGS := -X github.com/fgjcarlos/lgb/internal/version.Version=$(VERSION) -X github.com/fgjcarlos/lgb/internal/version.Commit=$(COMMIT) -X github.com/fgjcarlos/lgb/internal/version.Date=$(DATE)

## build — produce a backend binary. The embedded SPA is whatever happens to be
## in frontend/dist/ at build time: a fresh clone has only the .gitkeep
## placeholder (server logs a warning and skips the SPA mount), while a prior
## `make build-with-ui` populates the full bundle.
build:
	mkdir -p bin
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME) ./cmd/lgb

## frontend-install — install frontend npm dependencies via `npm ci`.
## Requirements: FE-CFG-1, FE-NFR-1.
frontend-install:
	cd frontend && npm ci

## frontend-build — produce the production frontend bundle in frontend/dist.
## Requirements: FE-CFG-1, FE-NFR-1.
frontend-build:
	cd frontend && npm run build

## build-with-ui — install + build the frontend, then build the Go binary
## so the compiled SPA assets in frontend/dist are embedded.
## Failures in npm steps abort the Go build (shell `&&` chaining).
## Requirements: FE-CFG-1, FE-NFR-1.
build-with-ui: frontend-install frontend-build
	mkdir -p bin
	CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME) ./cmd/lgb

test:
	go test ./... -race -count=1
	# Skipped above: gopcua races with itself when it renews a token.
	go test ./internal/opcua -run TestChannel_TokenRenewalKeepsTheSession -count=1

# Packages holding tests with the integration build tag, found by the tag so a
# new one is never left out.
INTEGRATION_PKGS = $(sort $(dir $(shell grep -rl --include='*_test.go' '^//go:build integration' cmd internal)))

## test-integration — run the tests that need real services: a CIP simulator
## (in-process, needs ports 44818/tcp and 2222/udp free) and an MQTT broker that
## accepts anonymous clients on 127.0.0.1:1883 (or LGB_TEST_MQTT_BROKER), e.g.:
##   docker run --rm -p 127.0.0.1:1883:1883 eclipse-mosquitto:2.0 mosquitto -c /mosquitto-no-auth.conf
## The broker outage test also runs its own containers, so it needs docker.
## A missing service fails the run instead of skipping the test.
test-integration:
	LGB_TEST_REQUIRE_SERVICES=1 go test -tags integration -race -count=1 $(addprefix ./,$(INTEGRATION_PKGS))

## test-e2e — build the binary and test it as a separate process.
test-e2e: build
	go test -tags e2e -count=1 ./cmd/lgb/e2e/

vet:
	go vet ./...
	go vet -tags "integration e2e" ./...

run:
	go run ./cmd/lgb

clean:
	rm -rf bin/

# build-all cross-compiles the binary for all four target platforms.
# Used by CI and release workflows. CGO_ENABLED=0 is mandatory (ADR-0009).
# Whatever lives in frontend/dist/ at build time is embedded; .gitkeep alone
# produces a backend-only binary that skips SPA mounting at runtime.
build-all:
	mkdir -p bin
	GOOS=linux   GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME)-linux-amd64       ./cmd/lgb
	GOOS=linux   GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME)-linux-arm64       ./cmd/lgb
	GOOS=darwin  GOARCH=arm64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME)-darwin-arm64      ./cmd/lgb
	GOOS=windows GOARCH=amd64 CGO_ENABLED=0 go build -ldflags "$(LDFLAGS)" -o bin/$(BINARY_NAME)-windows-amd64.exe ./cmd/lgb

# Compose only interpolates ${VAR} from the shell or a root .env, so pass
# docker/.env.dev explicitly when it exists; shell exports still win. Both
# up and down need it: down also interpolates the required variables.
DEV_COMPOSE = docker compose -f docker-compose.dev.yml $(if $(wildcard docker/.env.dev),--env-file docker/.env.dev)

## docker-up — start the development stack (gateway + plcsim + mqtt).
## Requires LGB_AUTH_JWTSECRET and LGB_MQTT_PASSWORD in the shell or in
## docker/.env.dev. See docker/.env.dev.example. Requirements: MVP-FND-9.7.
docker-up:
	$(DEV_COMPOSE) up -d

## docker-down — stop the development stack and remove volumes.
## Requirements: MVP-FND-9.7.
docker-down:
	$(DEV_COMPOSE) down -v

## lint — run golangci-lint with the project configuration.
## Requirements: MVP-FND-9.9. Design: §19 decision #23.
lint:
	golangci-lint run

## generate — run protobuf codegen for Sparkplug B and any other .proto files.
## Requires: protoc, protoc-gen-go (go install google.golang.org/protobuf/cmd/protoc-gen-go@latest)
## Requirements: MVP-FND-1.13, SPK-1.1. Design: §2, §5 decision #6.
generate:
	@if [ -f proto/sparkplug_b.proto ]; then \
		protoc --go_out=internal/sparkplug/pb --go_opt=paths=source_relative proto/sparkplug_b.proto; \
		echo "# generated internal/sparkplug/pb/sparkplug_b.pb.go"; \
	else \
		echo "# no .proto files — skipping protobuf codegen"; \
	fi

## adr-index — list all ADRs in docs/adr/.
## Requirements: MVP-FND-1.14.
adr-index:
	@echo "Architecture Decision Records:"
	@ls docs/adr/*.md 2>/dev/null | sort | while read f; do \
		title=$$(head -1 "$$f" | sed 's/^# //'); \
		echo "  $$f — $$title"; \
	done
