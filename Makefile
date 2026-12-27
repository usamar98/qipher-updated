VERSION ?= $(shell git describe --always --dirty 2>/dev/null || date +%Y%m%d)
DIST    := dist/sandbox-platform-$(VERSION)
GOFLAGS := -trimpath -ldflags=-s

.PHONY: build test e2e dist templates fc-images clean

## build: static binaries in .build/
build:
	CGO_ENABLED=0 go build $(GOFLAGS) -o .build/envd ./cmd/envd
	CGO_ENABLED=0 go build $(GOFLAGS) -o .build/sandboxd ./cmd/sandboxd

## test: Go unit tests + the gVisor integration test (skipped if runsc/templates are missing)
test:
	go vet ./...
	go test -race -count=1 ./...

## templates: build all sandbox templates into var/templates
templates:
	for t in templates/*/; do scripts/build-template.sh $$(basename $$t); done

## fc-images: Firecracker disk images (rootfs.ext4) for all templates; needs `make build templates`
fc-images: build
	for t in templates/*/; do scripts/build-fc-image.sh $$(basename $$t); done

## e2e: start a local sandboxd (gVisor, rootless) and run the Python SDK tests against it
e2e: build
	./scripts/dev-e2e.sh

## dist: release tarball to copy to the server and install with deploy/install.sh
dist: build
	rm -rf $(DIST) && mkdir -p $(DIST)/bin
	cp .build/envd .build/sandboxd $(DIST)/bin/
	cp -r templates scripts deploy sdk README.md $(DIST)/
	tar -C dist --exclude=__pycache__ -czf $(DIST).tar.gz $(notdir $(DIST))
	@echo "release: $(DIST).tar.gz"

clean:
	rm -rf .build dist
