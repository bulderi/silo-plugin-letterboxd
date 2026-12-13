.PHONY: build build-all clean lint test

BINARY=plugin
PLATFORMS ?= $(shell jq -r '.supported_platforms[] | "\(.os)/\(.arch)"' manifest.json)
# The version comes from manifest.json, so a local build reports the same
# version a release of this commit would.
VERSION ?= $(shell jq -r '.version // empty' manifest.json)
LDFLAGS=-s -w -X main.version=$(VERSION)

build:
	@test -n "$(VERSION)" || { echo "VERSION is empty (is jq installed?)" >&2; exit 1; }
	CGO_ENABLED=0 go build -trimpath -ldflags="$(LDFLAGS)" -o $(BINARY) .

test:
	go test -race ./...

lint:
	golangci-lint run ./...

clean:
	rm -rf $(BINARY) dist

build-all:
	@test -n "$(PLATFORMS)" || { echo "PLATFORMS is empty (is jq installed?)" >&2; exit 1; }
	@test -n "$(VERSION)" || { echo "VERSION is empty (is jq installed?)" >&2; exit 1; }
	@mkdir -p dist
	@set -e; for platform in $(PLATFORMS); do \
		GOOS=$${platform%%/*} GOARCH=$${platform##*/} CGO_ENABLED=0 \
		go build -trimpath -ldflags="$(LDFLAGS)" -o dist/$(BINARY)-$${platform%%/*}-$${platform##*/} .; \
	done
