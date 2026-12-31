# arcane-update — run "make help" for the targets.

BIN     ?= arcane-update
PREFIX  ?= $(HOME)/.local
MANDIR  ?= $(PREFIX)/share/man
GO      ?= go
LISTEN  ?= 127.0.0.1:8080
ARGS    ?=
IMAGE   ?= arcane-update:latest

.DEFAULT_GOAL := build
.PHONY: help build test race vet fmt fmt-check check dry-run serve serve-noauth man install uninstall docker bump version dist clean

# the files that carry the version; make bump keeps them in step
VERSION_FILES := internal/version/version.go man/arcane-update.1 Dockerfile

# release archives: make dist, run by .forgejo/workflows/build-release.yml
RELEASE   := $(shell sed -n 's/^var Version = "\([^"]*\)"$$/\1/p' internal/version/version.go)
SOURCES   := go.mod go.sum $(shell find cmd internal -type f)
PLATFORMS := linux_amd64 linux_arm64 freebsd_amd64 openbsd_amd64 darwin_amd64 darwin_arm64
DIST      := $(PLATFORMS:%=dist/release/$(BIN)_$(RELEASE)_%.tar.gz)
# a static binary, without paths of the machine that built it
STATIC    := CGO_ENABLED=0 $(GO) build -trimpath -ldflags="-s -w"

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

bump: ## bump the version (code, man page, Dockerfile) and commit; VERSION=x.y.z, default next patch
	@set -e; \
	cur=$$(sed -n 's/^var Version = "\([^"]*\)"$$/\1/p' internal/version/version.go); \
	[ -n "$$cur" ] || { echo "bump: no version in internal/version/version.go"; exit 1; }; \
	new="$(VERSION)"; \
	if [ -z "$$new" ]; then new=$$(echo "$$cur" | awk -F. '{ printf "%d.%d.%d", $$1, $$2, $$3 + 1 }'); fi; \
	new=$${new#v}; \
	echo "$$new" | grep -Eq '^[0-9]+\.[0-9]+\.[0-9]+$$' || { echo "bump: VERSION=$$new isn't x.y.z"; exit 1; }; \
	[ "$$new" != "$$cur" ] || { echo "bump: already $$cur"; exit 1; }; \
	if ! git diff --quiet HEAD -- $(VERSION_FILES); then \
		echo "bump: uncommitted changes in $(VERSION_FILES); commit or stash them first"; exit 1; fi; \
	sed -i.bak "s/^var Version = \"$$cur\"$$/var Version = \"$$new\"/" internal/version/version.go; \
	sed -i.bak "s/\"arcane-update $$cur\"/\"arcane-update $$new\"/" man/arcane-update.1; \
	sed -i.bak "s/^ARG CONTAINER_VERSION=$$cur$$/ARG CONTAINER_VERSION=$$new/" Dockerfile; \
	for f in $(VERSION_FILES); do rm -f "$$f.bak"; \
		if git diff --quiet HEAD -- "$$f"; then echo "bump: $$f doesn't say $$cur; fix it by hand, nothing committed"; \
			git checkout -- $(VERSION_FILES); exit 1; fi; done; \
	git commit -q -m "chore: bump version to v$$new" -- $(VERSION_FILES); \
	echo "bumped $$cur -> $$new and committed; tag it with: git tag v$$new"

version: ## print the version in internal/version/version.go
	@echo $(RELEASE)

# dist/release holds only files to publish: the release workflow uploads all of it
dist: $(DIST) ## build release archives and checksums in dist/release/
	cd dist/release && sha256sum $(notdir $(DIST)) > $(BIN)_$(RELEASE)_checksums.txt

dist/release/$(BIN)_$(RELEASE)_%.tar.gz: $(SOURCES) README.md man/arcane-update.1
	mkdir -p dist/release dist/build/$*
	GOOS=$(word 1,$(subst _, ,$*)) GOARCH=$(word 2,$(subst _, ,$*)) $(STATIC) -o dist/build/$*/$(BIN) ./cmd/arcane-update
	cp README.md man/arcane-update.1 dist/build/$*/
	tar -C dist/build/$* -czf $@ $(BIN) README.md arcane-update.1

clean: ## remove the built binary and dist/
	rm -rf $(BIN) dist
