BINARY := cliproxy-antigravity
VERSION ?= 0.7.1
DIST ?= dist
SEED_LDFLAGS = -s -w -X main.pluginID=cliproxy-antigravity-seed -X main.providerID=agy-seed -X main.pluginDisplayName=CLIProxy-Antigravity-Seed -X main.defaultMode=acp -X main.pluginVersion=$(VERSION)-seed.4
UNAME_S := $(shell uname -s)
UNAME_M := $(shell uname -m)

ifeq ($(GOOS),)
  ifeq ($(UNAME_S),Darwin)
    GOOS := darwin
    EXT := dylib
  else
    GOOS := linux
    EXT := so
  endif
else
  ifeq ($(GOOS),windows)
    EXT := dll
  else ifeq ($(GOOS),darwin)
    EXT := dylib
  else
    EXT := so
  endif
endif

ifeq ($(GOARCH),)
  ifeq ($(UNAME_M),x86_64)
    GOARCH := amd64
  else ifeq ($(UNAME_M),aarch64)
    GOARCH := arm64
  else ifeq ($(UNAME_M),arm64)
    GOARCH := arm64
  else
    GOARCH := $(shell go env GOARCH)
  endif
endif

.PHONY: seed-relay fmt test test-seed build build-seed smoke clean package

fmt:
	gofmt -w *.go scripts/*.go cmd/seed-mcp-relay/*.go

test:
	CGO_ENABLED=1 go test -v ./...

build:
	CGO_ENABLED=1 go build -buildmode=c-shared -ldflags="-X main.pluginVersion=$(VERSION)" -o $(BINARY).$(EXT) .

test-seed: seed-relay
	go test -tags seed_mcp_embed -race -ldflags="$(SEED_LDFLAGS)" -run '^(TestSeedBuildRegistration|TestAgyLoginFlow|TestMCP.*)$$' .

seed-relay:
	mkdir -p bin
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o bin/seed-mcp-relay ./cmd/seed-mcp-relay

build-seed: seed-relay
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -tags seed_mcp_embed -trimpath -buildmode=c-shared \
		-ldflags="$(SEED_LDFLAGS)" \
		-o cliproxy-antigravity-seed.$(EXT) .

smoke: build
	EXPECTED_PLUGIN_VERSION="$(VERSION)" python3 scripts/abi_smoke.py ./$(BINARY).$(EXT)

package:
	mkdir -p $(DIST)
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -buildmode=c-shared -ldflags="-s -w -X main.pluginVersion=$(VERSION)" -o $(DIST)/$(BINARY).$(EXT) .
	rm -f $(DIST)/$(BINARY).h
	go run scripts/package-release.go -library $(DIST)/$(BINARY).$(EXT) -archive $(DIST)/$(BINARY)_$(VERSION)_$(GOOS)_$(GOARCH).zip -checksum $(DIST)/$(BINARY)_$(VERSION)_$(GOOS)_$(GOARCH).zip.sha256

clean:
	rm -rf $(BINARY).so $(BINARY).dylib $(BINARY).dll $(BINARY).h cliproxy-antigravity-seed.$(EXT) cliproxy-antigravity-seed.h bin/seed-mcp-relay $(DIST)
