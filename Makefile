GO ?= go
VERSION ?= dev
LDFLAGS = -X main.version=$(VERSION)

.PHONY: build test vet build-all

build:
	mkdir -p bin
	$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o bin/momos ./cmd/momos

test:
	$(GO) test -race ./...

vet:
	$(GO) vet ./...

build-all:
	mkdir -p bin
	@set -eu; for os in linux darwin windows; do \
		for arch in amd64 arm64; do \
			ext=""; if [ "$$os" = windows ]; then ext=.exe; fi; \
			GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o "bin/momos-$$os-$$arch$$ext" ./cmd/momos; \
		done; \
	done
