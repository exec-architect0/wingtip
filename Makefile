GO      ?= go
BIN     ?= wingtip
TAG     ?=
LDFLAGS := -s -w -X github.com/exec-architect0/wingtip/internal/version.Build=$(BUILD_VER)

BUILD_VER ?= 0.0.0-dev

.PHONY: build build-gtk test test-e2e lint vet clean install

build:            ## headless flavor: CGO_ENABLED=0, fully static
	CGO_ENABLED=0 $(GO) build -trimpath -ldflags '$(LDFLAGS)' -o $(BIN)$(TAG) ./cmd/wingtip

build-gtk:        ## chat-window flavor: links system GTK4 (needs libgtk-4-dev)
	$(GO) build -trimpath -tags gtk -ldflags '$(LDFLAGS)' -o $(BIN)-gtk$(TAG) ./cmd/wingtip

test:
	$(GO) test ./... 

test-race:
	$(GO) test -race ./...

test-e2e:         ## X11 e2e under Xvfb + D-Bus mock portal + mock model server
	xvfb-run -a dbus-run-session -- $(GO) test -count=1 -tags e2e ./internal/... 

vet:
	$(GO) vet ./...

lint: vet
	$(GO) run honnef.co/go/tools/cmd/staticcheck@latest ./...

clean:
	rm -f $(BIN) $(BIN)-gtk $(BIN)-* coverage.out

install: build
	install -m755 $(BIN) $(HOME)/.local/bin/$(BIN)
