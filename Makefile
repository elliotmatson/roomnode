# Small convenience wrapper. CI and image/build.sh do the real work.
GO      ?= go
VERSION ?= $(shell git describe --tags --always --dirty 2>/dev/null || echo dev)
GOARCH  ?= $(shell $(GO) env GOARCH)
TARGET  ?= nuc

.PHONY: test vet roomnoded roomnode-helper image bundle dev-keys lint-image clean

test:
	$(GO) test ./...

vet:
	$(GO) vet ./...

roomnoded:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) $(GO) build -trimpath \
		-ldflags "-s -w -X main.version=$(VERSION)" \
		-o dist/roomnoded-linux-$(GOARCH) ./cmd/roomnoded

roomnode-helper:
	CGO_ENABLED=0 GOOS=linux GOARCH=$(GOARCH) $(GO) build -trimpath \
		-ldflags "-s -w" \
		-o dist/roomnode-helper-linux-$(GOARCH) ./cmd/roomnode-helper

# Linux only, needs mkosi and root/user namespaces (see image/README.md).
image:
	VERSION=$(VERSION) image/build.sh $(TARGET)

bundle:
	VERSION=$(VERSION) image/rauc/make-bundle.sh $(TARGET)

dev-keys:
	image/rauc/gen-dev-keys.sh

lint-image:
	image/scripts/lint.sh

clean:
	rm -rf dist image/.build image/mkosi/mkosi.output
