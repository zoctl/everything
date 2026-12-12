.DEFAULT_GOAL := help
.PHONY: help build install test vet cross examples check clean

BINDIR ?= $(HOME)/.local/bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := darwin/arm64 darwin/amd64 linux/arm64 linux/amd64

help:
	@printf '%s\n' \
		'  build     build bin/everything' \
		'  install   install everything into BINDIR (default ~/.local/bin)' \
		'  test      run tests with the race detector' \
		'  vet       run go vet' \
		'  cross     compile for each of PLATFORMS, without cgo' \
		'  examples  load examples/ and print its targets' \
		'  check     gofmt, vet, test, cross and examples' \
		'  clean     remove bin/ and build/'

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/everything ./cmd/everything

install: build
	install -d "$(BINDIR)"
	install -m 0755 bin/everything "$(BINDIR)/everything"

test:
	go test -race ./...

vet:
	go vet ./...

cross:
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; echo "build $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build ./... || exit 1; \
	done

examples: build
	bin/everything -w examples/monorepo targets -o kind
	bin/everything -w examples/monorepo path //app:server @shared//proto:api

check:
	@test -z "$$(gofmt -l .)" || { gofmt -l .; echo 'gofmt needed'; exit 1; }
	$(MAKE) --no-print-directory vet test cross examples

clean:
	rm -rf bin build
