PLUGIN_ID := cpa-subscription-sharing
VERSION   ?= 0.1.7
GOOS      ?= $(shell go env GOOS)
GOARCH    ?= $(shell go env GOARCH)
NODE      ?= node
EXT       := $(if $(filter darwin,$(GOOS)),dylib,so)
LIB       := build/$(PLUGIN_ID).$(EXT)
ARCHIVE   := dist/$(PLUGIN_ID)_$(VERSION)_$(GOOS)_$(GOARCH).zip

# Baseline CPU targets so one artifact loads on every host of an architecture.
ifeq ($(GOARCH),amd64)
export GOAMD64 := v1
export CGO_CFLAGS := -march=x86-64
endif
ifeq ($(GOARCH),arm64)
export GOARM64 := v8.0
export CGO_CFLAGS := -march=armv8-a
endif

.PHONY: test web-test build package clean

test: web-test
	go vet ./...
	CGO_ENABLED=1 go test ./...

web-test:
	$(NODE) --test internal/sharing/web/*.test.mjs

build:
	mkdir -p build
	CGO_ENABLED=1 GOOS=$(GOOS) GOARCH=$(GOARCH) go build -trimpath -buildmode=c-shared \
		-ldflags "-s -w -X main.version=$(VERSION)" -o $(LIB) .
	rm -f build/$(PLUGIN_ID).h

package: build
	mkdir -p dist
	rm -f $(ARCHIVE)
	python3 -c 'import sys, zipfile; z = zipfile.ZipFile(sys.argv[1], "w", zipfile.ZIP_DEFLATED); i = zipfile.ZipInfo(sys.argv[3], (2020, 1, 1, 0, 0, 0)); i.external_attr = 0o100755 << 16; i.compress_type = zipfile.ZIP_DEFLATED; z.writestr(i, open(sys.argv[2], "rb").read()); z.close()' $(ARCHIVE) $(LIB) $(PLUGIN_ID).$(EXT)

clean:
	rm -rf build dist
