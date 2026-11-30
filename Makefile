# Fleet build targets. Release builds are static (CGO_ENABLED=0) so binaries
# run on any machine without runtime dependencies.

VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
# RELEASE_PUBKEY is the base64 Ed25519 release public key built into release
# binaries, which nodes check updates against ('fleet-release keygen').
RELEASE_PUBKEY ?=
LDFLAGS := -s -w -X github.com/nedanwr/fleet/internal/version.Version=$(VERSION)
ifneq ($(RELEASE_PUBKEY),)
LDFLAGS += -X github.com/nedanwr/fleet/internal/release.PublicKey=$(RELEASE_PUBKEY)
endif
GOFLAGS := -trimpath
TARGETS := darwin/amd64 darwin/arm64 linux/amd64 linux/arm64 windows/amd64 windows/arm64
CMDS    := fleet-plane fleet-node

export CGO_ENABLED := 0

.PHONY: all build build-all release web test vet fmt-check check clean

all: check build

## build: binaries for this machine into bin/, with bin/fleet linked to the
## plane so 'bin/fleet plane …' and 'bin/fleet node …' both work
build:
	@for c in $(CMDS); do go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o bin/$$c ./cmd/$$c || exit 1; done
	@ln -sfn fleet-plane bin/fleet

## build-all: binaries for all 6 release targets into dist/<os>_<arch>/
build-all:
	@for t in $(TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  for c in $(CMDS); do \
	    echo "$$os/$$arch $$c"; \
	    GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/$${os}_$${arch}/$$c$$ext ./cmd/$$c || exit 1; \
	  done; \
	done

## release: signed binaries for all targets into dist/release/, named like
## the GitHub release assets (fleet-node_linux_amd64, ...), plus
## manifest.json, its signature and SHA256SUMS. Needs a release VERSION tag,
## RELEASE_PUBKEY, and the private key in RELEASE_KEY (a file) or
## $$FLEET_RELEASE_KEY. Build the dashboard first ('make web').
release:
	@[ -n "$(RELEASE_PUBKEY)" ] || { echo "RELEASE_PUBKEY is not set"; exit 1; }
	@rm -rf dist/release && mkdir -p dist/release
	@for t in $(TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  for c in $(CMDS); do \
	    echo "$$os/$$arch $$c"; \
	    GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/release/$${c}_$${os}_$${arch}$$ext ./cmd/$$c || exit 1; \
	  done; \
	done
	go run ./cmd/fleet-release sign -dir dist/release -version $(VERSION) $(if $(RELEASE_KEY),-key $(RELEASE_KEY))
	go run ./cmd/fleet-release verify -dir dist/release -pubkey $(RELEASE_PUBKEY)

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
