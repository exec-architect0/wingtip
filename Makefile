GO      ?= go
BIN     ?= wingtip
TAG     ?=
LDFLAGS := -s -w -X github.com/exec-architect0/wingtip/internal/version.Build=$(BUILD_VER)

BUILD_VER ?= 0.0.0-dev

.PHONY: build build-gtk build-desktop test test-race test-e2e vet lint clean install

build:            ## headless flavor: CGO_ENABLED=0, fully static
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)$(TAG) ./cmd/wingtip

build-gtk:         ## GUI flavor: GTK4 chat via purego dlopen, still CGO_ENABLED=0
	CGO_ENABLED=0 $(GO) build -tags gtk -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)-gtk ./cmd/wingtip

build-desktop:    ## desktop flavor: portal ScreenCast (cgo) + GTK4 chat
	CGO_ENABLED=1 CGO_CFLAGS_ALLOW="-fno-strict-overflow" CGO_CXXFLAGS_ALLOW="-fno-strict-overflow" \
		$(GO) build -tags "desktop gtk" -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)-desktop ./cmd/wingtip

test:
	$(GO) test ./... 

test-race:
	$(GO) test -race ./...

test-e2e:         ## X11 e2e under Xvfb + D-Bus mock portal + mock model server
	xvfb-run -a dbus-run-session -- $(GO) test -p 1 -count=1 -tags e2e ./internal/... 

vet:
	$(GO) vet ./...

lint: vet
	$(GO) run honnef.co/go/tools/cmd/staticcheck@latest ./...

clean:
	rm -f $(BIN) $(BIN)-desktop $(BIN)-gtk $(BIN)-* coverage.out

install: build
	install -m755 $(BIN) $(HOME)/.local/bin/$(BIN)
