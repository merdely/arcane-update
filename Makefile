# arcane-update — run "make help" for the targets.

BIN     ?= arcane-update
PREFIX  ?= $(HOME)/.local
MANDIR  ?= $(PREFIX)/share/man
GO      ?= go
LISTEN  ?= 127.0.0.1:8080
ARGS    ?=
IMAGE   ?= arcane-update:latest

.DEFAULT_GOAL := build
.PHONY: help build test race vet fmt fmt-check check dry-run serve serve-noauth man install uninstall docker clean

help: ## list targets
	@awk 'BEGIN {FS = ":.*## "} /^[a-z-]+:.*## / {printf "  %-13s %s\n", $$1, $$2}' $(MAKEFILE_LIST)

build: ## build ./$(BIN)
	$(GO) build -trimpath -o $(BIN) ./cmd/arcane-update

test: ## run the tests
	$(GO) test ./...

race: ## run the tests with the race detector
	$(GO) test -race ./...

vet: ## go vet
	$(GO) vet ./...

fmt: ## gofmt every file in place
	gofmt -w .

fmt-check: ## fail if any file needs gofmt
	@out=$$(gofmt -l .); if [ -n "$$out" ]; then echo "needs gofmt:"; echo "$$out"; exit 1; fi

check: fmt-check vet race ## everything CI should run

dry-run: build ## find updates and show the plan, change nothing (ARGS="-a jupiter" …)
	./$(BIN) -n $(ARGS)

serve: build ## web UI behind forward-auth (set ARCANE_UPDATE_ALLOW_* etc.; ARGS for flags)
	./$(BIN) serve --listen $(LISTEN) $(ARGS)

serve-noauth: build ## web UI with NO authentication on $(LISTEN), for testing
	./$(BIN) serve --no-auth --no-auth-user "$${USER:-tester}" --listen $(LISTEN) $(ARGS)

man: ## read the man page
	man ./man/arcane-update.1

install: build ## install to $(PREFIX)/bin and the man page to $(MANDIR)/man1
	install -d $(DESTDIR)$(PREFIX)/bin $(DESTDIR)$(MANDIR)/man1
	install -m 0755 $(BIN) $(DESTDIR)$(PREFIX)/bin/$(BIN)
	install -m 0644 man/arcane-update.1 $(DESTDIR)$(MANDIR)/man1/arcane-update.1

uninstall: ## remove what install installed
	rm -f $(DESTDIR)$(PREFIX)/bin/$(BIN) $(DESTDIR)$(MANDIR)/man1/arcane-update.1

docker: ## build the container image $(IMAGE)
	docker build -t $(IMAGE) .

clean: ## remove the built binary
	rm -f $(BIN)
