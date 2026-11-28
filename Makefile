# Fleet build targets. Release builds are static (CGO_ENABLED=0) so binaries
# run on any machine without runtime dependencies.

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
LDFLAGS := -s -w -X github.com/nedanwr/fleet/internal/version.Version=$(VERSION)
GOFLAGS := -trimpath
TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64
CMDS    := fleet-plane fleet-node

export CGO_ENABLED := 0

.PHONY: all build build-all web test vet fmt-check check clean

all: check build

## build: binaries for this machine into bin/
build:
	@for c in $(CMDS); do go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o bin/$$c ./cmd/$$c || exit 1; done

## build-all: binaries for all 6 release targets into dist/<os>_<arch>/
build-all:
	@for t in $(TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  for c in $(CMDS); do \
	    echo "$$os/$$arch $$c"; \
	    GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/$${os}_$${arch}/$$c$$ext ./cmd/$$c || exit 1; \
	  done; \
	done

## web: compile the Effect UI dashboard into web/dist (embedded by fleet-plane)
web:
	cd web && pnpm install --frozen-lockfile && pnpm build

test:
	go test -race ./...

vet:
	go vet ./...

fmt-check:
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "gofmt needed:"; echo "$$out"; exit 1; fi

check: fmt-check vet test

clean:
	rm -rf bin dist
	find web/dist -mindepth 1 ! -name .gitkeep -delete
