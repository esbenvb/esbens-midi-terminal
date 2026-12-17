GO ?= go

# The host this runs on (not the target of a cross build).
HOSTOS := $(shell $(GO) env GOOS)

# Test flags. On macOS: the race detector, plus the external linker, because
# Go 1.22.3 links pure-Go test binaries without an LC_UUID, which current macOS
# refuses to run ("dyld: missing LC_UUID"); a newer Go makes the linker flag
# unnecessary. Elsewhere the race detector needs cgo, that is a C compiler, so it
# is used only where there is one. Override as you like: make test TESTFLAGS=
ifeq ($(HOSTOS),darwin)
TESTFLAGS ?= -race -ldflags=-linkmode=external
else
TESTFLAGS ?= $(if $(and $(filter 1,$(shell $(GO) env CGO_ENABLED)),$(shell command -v "$$($(GO) env CC)" 2>/dev/null)),-race,)
endif

# On macOS the discoverer is the system's DNS-SD, behind cgo, so `make test` never
# builds the pure-Go one that Linux and Windows use (internal/discover's adaptor
# for internal/mdns), nor the matching variants of cmd/emmterm's text (the hint
# browse gives for a silent network depends on which one is in use). check runs
# those too, without cgo. The race detector works without cgo on macOS, not
# everywhere, so ask the toolchain.
PURE_RACE = $(shell CGO_ENABLED=0 $(GO) build -race -o /dev/null ./internal/discover >/dev/null 2>&1 && echo -race)

# Linux and Windows builds need no cgo, so each of these cross-compiles from
# any host. (macOS needs cgo for CoreMIDI and DNS-SD: build it on a Mac.)
# windows/arm64 is deliberately not released: its virtual-port driver does not
# exist, so a binary could only browse. It is still vetted (see vet-cross).
CROSS_TARGETS := linux/amd64 linux/arm64 windows/amd64

.PHONY: build driver test check cross vet-cross sync-rtpmidi run

# On macOS, Go 1.22.3 stamps its build ID into the binary after the linker has
# signed it, which leaves an invalid signature that arm64 macOS kills on launch
# (exit 137, no message). Signing again, ad hoc, repairs it.
build: driver
	$(GO) build -o bin/emmterm ./cmd/emmterm
	@if [ "$$(uname)" = Darwin ]; then codesign -f -s - bin/emmterm 2>/dev/null; fi

# The CoreMIDI driver (internal/cmdriver), which go:embed puts into the binary. For
# every Mac: the MIDI server is an arm64e program on Apple silicon.
DRV := internal/cmdriver
DRVBUNDLE := $(DRV)/built/emmterm.plugin
ifeq ($(HOSTOS),darwin)
driver: $(DRVBUNDLE)/Contents/MacOS/emmterm
$(DRVBUNDLE)/Contents/MacOS/emmterm: $(DRV)/plugin/driver.c $(DRV)/plugin/proto.h $(DRV)/plugin/Info.plist
	rm -rf $(DRVBUNDLE)
	mkdir -p $(DRVBUNDLE)/Contents/MacOS
	cp $(DRV)/plugin/Info.plist $(DRVBUNDLE)/Contents/
	cc -O2 -Wall -Werror -Wno-deprecated-declarations -Wno-nullability-completeness -bundle -fvisibility=hidden \
		-mmacosx-version-min=11.0 -arch arm64 -arch arm64e -arch x86_64 -o $@ $(DRV)/plugin/driver.c \
		-framework CoreMIDI -framework CoreFoundation
	codesign -f -s - $(DRVBUNDLE)
else
driver:
endif

test: driver
	$(GO) test $(TESTFLAGS) ./...

# Release binaries into dist/ for CROSS_TARGETS: Linux amd64 and arm64, Windows amd64.
cross:
	@mkdir -p dist
	@for t in $(CROSS_TARGETS); do \
		os=$${t%/*}; arch=$${t#*/}; ext=""; [ "$$os" = windows ] && ext=.exe; \
		echo "build $$t"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -o dist/emmterm-$$os-$$arch$$ext ./cmd/emmterm || exit 1; \
	done

# Static checks for every platform from one machine. This is what keeps the
# Windows and Linux code compiling when only a Mac is at hand; it cannot run it.
# windows/arm64, linux/arm and linux/386 are included to prove the "unsupported"
# stub still builds.
vet-cross:
	@for t in $(CROSS_TARGETS) windows/arm64 linux/arm linux/386; do \
		os=$${t%/*}; arch=$${t#*/}; \
		echo "vet $$t"; \
		CGO_ENABLED=0 GOOS=$$os GOARCH=$$arch $(GO) vet ./... || exit 1; \
	done

# What to run before committing.
check: driver
	@test -z "$$(gofmt -l cmd internal)" || { gofmt -l cmd internal; echo "gofmt needed"; exit 1; }
	$(GO) vet ./...
	$(MAKE) vet-cross
	$(GO) test $(TESTFLAGS) -count=1 ./...
ifeq ($(HOSTOS),darwin)
	@echo "pure-Go discovery (the Linux and Windows discoverer), without cgo"
	CGO_ENABLED=0 $(GO) test $(PURE_RACE) -count=1 ./internal/discover ./internal/mdns ./cmd/emmterm
endif

# Refresh the copied RTP-MIDI protocol code from the mainframe checkout.
sync-rtpmidi:
	scripts/sync-rtpmidi.sh

run: build
	bin/emmterm run
