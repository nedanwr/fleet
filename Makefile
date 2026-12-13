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

# COMPONENTS picks the binaries of a release: all (default), node (a node
# fix shipped without a plane update) or plane. MIN_PLANE is the oldest
# plane that may hand out the release's node binaries (default: the release
# itself); set it for a node-only release meant for planes already out.
COMPONENTS ?= all
MIN_PLANE  ?=
RELEASE_CMDS := $(if $(filter node,$(COMPONENTS)),fleet-node,$(if $(filter plane,$(COMPONENTS)),fleet-plane,$(CMDS)))

export CGO_ENABLED := 0

.PHONY: all build build-all release release-build release-sign web test vet fmt-check check clean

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
## $$FLEET_RELEASE_KEY. Build the dashboard first ('make web') unless
## COMPONENTS=node. For COMPONENTS (node|plane|all) and MIN_PLANE see above.
## release-build and release-sign are its two halves, so CI can sign in a
## job that runs no dependency code.
release: release-build
	@$(MAKE) --no-print-directory release-sign

release-build:
	@[ -n "$(RELEASE_PUBKEY)" ] || { echo "RELEASE_PUBKEY is not set"; exit 1; }
	@case "$(COMPONENTS)" in node|plane|all) ;; *) echo "COMPONENTS must be node, plane or all"; exit 1 ;; esac
	@rm -rf dist/release && mkdir -p dist/release
	@for t in $(TARGETS); do \
	  os=$${t%/*}; arch=$${t#*/}; ext=; [ $$os = windows ] && ext=.exe; \
	  for c in $(RELEASE_CMDS); do \
	    echo "$$os/$$arch $$c"; \
	    GOOS=$$os GOARCH=$$arch go build $(GOFLAGS) -ldflags '$(LDFLAGS)' -o dist/release/$${c}_$${os}_$${arch}$$ext ./cmd/$$c || exit 1; \
	  done; \
	done

release-sign:
	go run ./cmd/fleet-release sign -dir dist/release -version $(VERSION) -component $(COMPONENTS) \
	  $(if $(MIN_PLANE),-min-plane $(MIN_PLANE)) $(if $(RELEASE_KEY),-key $(RELEASE_KEY))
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
