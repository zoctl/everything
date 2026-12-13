.DEFAULT_GOAL := help
.PHONY: help build install test vet cross dist examples interop pins check clean

BINDIR ?= $(HOME)/.local/bin
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X main.version=$(VERSION)
PLATFORMS := darwin/arm64 darwin/amd64 linux/arm64 linux/amd64
SHA256 = $(shell command -v sha256sum >/dev/null 2>&1 && echo sha256sum || echo shasum -a 256)

help:
	@printf '%s\n' \
		'  build     build bin/everything' \
		'  install   install everything into BINDIR (default ~/.local/bin)' \
		'  test      run tests with the race detector' \
		'  vet       run go vet' \
		'  cross     compile for each of PLATFORMS, without cgo' \
		'  dist      build everything for each of PLATFORMS into dist/, with checksums.txt' \
		'  examples  load examples/, query them and test examples/go' \
		'  pins      go.mod and examples/go name the same Go' \
		'  check     pins, gofmt, vet, test, cross and examples' \
		'  interop   check the remote side against grpc-go and the generated stubs' \
		'  clean     remove bin/, build/ and dist/'

build:
	CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o bin/everything ./cmd/everything

install: build
	install -d "$(BINDIR)"
	install -m 0755 bin/everything "$(BINDIR)/everything"

test:
	go test -race ./...

# Windows gets no sandbox and no release, and still has to compile.
vet:
	go vet ./...
	GOOS=windows go vet ./...

cross:
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; echo "build $$os/$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build ./... || exit 1; \
	done

# What a GitHub release carries (.github/workflows/release.yml).
dist:
	@rm -rf dist && mkdir -p dist
	@for p in $(PLATFORMS); do \
		os=$${p%/*}; arch=$${p#*/}; echo "dist/everything-$$os-$$arch"; \
		GOOS=$$os GOARCH=$$arch CGO_ENABLED=0 go build -trimpath -ldflags '$(LDFLAGS)' -o dist/everything-$$os-$$arch ./cmd/everything || exit 1; \
	done
	cd dist && $(SHA256) everything-* > checksums.txt

examples: build
	bin/everything -w examples/monorepo targets -o kind
	bin/everything -w examples/monorepo path //app:server @shared//proto:api
	bin/everything -w examples/go targets -o kind
	bin/everything -w examples/go deps //cmd/hello
	EVERYTHING_CACHE=$(CURDIR)/build/.cache bin/everything -w examples/go test //...

# Not in check: it downloads grpc-go and the API's stubs into interop/'s
# own module, which the rest never sees.
interop: build
	sh interop/run.sh

# go.mod's toolchain line sets the Go that CI and a release build with;
# the example pins the one its actions fetch. A Go bump moves both.
pins:
	@want=$$(sed -n 's/^toolchain go//p' go.mod); \
	for f in examples/go/everything.hcl examples/go/everything.hcl.lock; do \
		grep -q "version *= *\"$$want\"" $$f || { echo "$$f doesn't pin Go $$want, go.mod's toolchain: set it there, then bin/everything -w examples/go lock -upgrade"; exit 1; }; \
	done

check: pins
	@test -z "$$(gofmt -l $$(git ls-files -co --exclude-standard '*.go'))" || { gofmt -l $$(git ls-files -co --exclude-standard '*.go'); echo 'gofmt needed'; exit 1; }
	$(MAKE) --no-print-directory vet test cross examples

clean:
	@chmod -R u+w build 2>/dev/null || true
	rm -rf bin build dist
