GO ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X openrelay/internal/version.Version=$(VERSION)
PNPM ?= pnpm

.PHONY: build build-server build-agent test vet fmt lint web-build web-dev docker-build snapshot clean

build: build-server build-agent

build-server:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/openrelay-server ./cmd/server

build-agent:
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/openrelay-agent ./cmd/agent

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

fmt:
	$(GO) fmt ./...

lint:
	golangci-lint run

web-build:
	$(PNPM) --dir web install --frozen-lockfile
	$(PNPM) --dir web build

web-dev:
	$(PNPM) --dir web dev

docker-build:
	docker build -t openrelay/server:local --build-arg VERSION=$(VERSION) .

snapshot:
	goreleaser release --snapshot --clean

clean:
	rm -rf bin out
