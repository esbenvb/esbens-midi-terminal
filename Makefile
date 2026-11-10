GO ?= go

# Older Go toolchains (1.22.3 here) link pure-Go test binaries without an
# LC_UUID, which current macOS refuses to run ("dyld: missing LC_UUID"). Forcing
# the external linker fixes it; a newer Go makes this unnecessary and harmless.
TESTFLAGS ?= -race -ldflags=-linkmode=external

.PHONY: build test check sync-rtpmidi run

# On macOS, Go 1.22.3 stamps its build ID into the binary after the linker has
# signed it, which leaves an invalid signature that arm64 macOS kills on launch
# (exit 137, no message). Signing again, ad hoc, repairs it.
build:
	$(GO) build -o bin/emmterm ./cmd/emmterm
	@if [ "$$(uname)" = Darwin ]; then codesign -f -s - bin/emmterm 2>/dev/null; fi

test:
	$(GO) test $(TESTFLAGS) ./...

# What to run before committing.
check:
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "gofmt needed"; exit 1; }
	$(GO) vet ./...
	$(GO) test $(TESTFLAGS) -count=1 ./...

# Refresh the copied RTP-MIDI protocol code from the mainframe checkout.
sync-rtpmidi:
	scripts/sync-rtpmidi.sh

run: build
	bin/emmterm run
