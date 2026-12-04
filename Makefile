BINARY := cpa-agy-relay
PLUGIN_DIR := cmd/$(BINARY)
RELAY_BINARY := internal/plugin/bin/mcp-relay
VERSION ?= 0.1.0-dev
DIST ?= dist
GOOS ?= $(shell go env GOHOSTOS)
GOARCH ?= $(shell go env GOHOSTARCH)
EXT := so
ifeq ($(GOOS),darwin)
  EXT := dylib
else ifeq ($(GOOS),windows)
  EXT := dll
endif
LIBRARY := $(BINARY).$(EXT)
ARCHIVE := $(DIST)/$(BINARY)_$(VERSION)_$(GOOS)_$(GOARCH).zip

.PHONY: build mcp-relay fmt test smoke clean package

build: mcp-relay
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -tags mcp_embed -trimpath -buildmode=c-shared \
		-ldflags="-s -w -X github.com/longafterx/cpa-agy-relay/internal/plugin.pluginVersion=$(VERSION)" -o $(LIBRARY) ./$(PLUGIN_DIR)

mcp-relay:
	mkdir -p $(dir $(RELAY_BINARY))
	CGO_ENABLED=0 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -ldflags="-s -w" -o $(RELAY_BINARY) ./cmd/mcp-relay

fmt:
	gofmt -w cmd internal scripts

test: mcp-relay
	CGO_ENABLED=1 go test -tags mcp_embed -race ./...

smoke: build
	EXPECTED_PLUGIN_VERSION="$(VERSION)" python3 scripts/abi_smoke.py ./$(LIBRARY)

package: build
	mkdir -p $(DIST)
	GOOS= GOARCH= CGO_ENABLED=0 go run scripts/package-release.go -library $(LIBRARY) -archive $(ARCHIVE) -checksum $(ARCHIVE).sha256

clean:
	rm -rf $(BINARY).so $(BINARY).dylib $(BINARY).dll $(BINARY).h $(RELAY_BINARY) $(DIST)
