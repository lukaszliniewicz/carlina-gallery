GO ?= go
NPM ?= npm
PYTHON ?= python3
STATICCHECK_VERSION := v0.8.2
GOVULNCHECK_VERSION := v1.11.0
GO_PACKAGES ?= ./cmd/... ./internal/... ./db/...
DEV_PYTHON_FILES := scripts/dev.py scripts/dev_seed.py scripts/test_dev.py scripts/build_provenance.py scripts/test_dev_build_provenance.py scripts/make_places.py scripts/make_search_model.py
VERSION ?= dev
BUILD_TIME ?= $(shell date -u +%Y-%m-%dT%H:%M:%SZ)
LDFLAGS := -s -w -X main.version=$(VERSION) -X main.buildTime=$(BUILD_TIME)

.PHONY: all fmt test vet web-install web-check web-test web-build audit check build linux-amd64 clean

all: check build

fmt:
	$(GO) fmt $(GO_PACKAGES)

.PHONY: fmt-check go-static go-vuln web-static web-lint web-graph python-check
fmt-check:
	test -z "$$(gofmt -l cmd internal db)"

go-static:
	$(GO) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) $(GO_PACKAGES)
	$(GO) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) -tags=integration $(GO_PACKAGES)
	$(GO) run honnef.co/go/tools/cmd/staticcheck@$(STATICCHECK_VERSION) -tags=integration,scale $(GO_PACKAGES)

go-vuln:
	$(GO) run golang.org/x/vuln/cmd/govulncheck@$(GOVULNCHECK_VERSION) $(GO_PACKAGES)

python-check:
	$(PYTHON) -m ruff check --config ruff.toml $(DEV_PYTHON_FILES)
	$(PYTHON) -m ruff format --check --config ruff.toml $(DEV_PYTHON_FILES)
	$(PYTHON) -m mypy --strict --disable-error-code=import-not-found --python-version 3.12 $(DEV_PYTHON_FILES)
	$(PYTHON) -m unittest discover -s scripts -p 'test_dev*.py'

test:
	$(GO) test -race $(GO_PACKAGES)

# All Go tests, with a throwaway PostgreSQL server in Docker.
.PHONY: test-db
test-db:
	./scripts/test-db.sh $(TEST_FLAGS) $(GO_PACKAGES)

vet:
	$(GO) vet $(GO_PACKAGES)

web-install:
	cd web && $(NPM) ci

web-check:
	cd web && $(NPM) run check

web-lint:
	cd web && $(NPM) run lint

web-graph:
	cd web && $(NPM) run check:graph

web-static:
	cd web && $(NPM) run check:static

web-test:
	cd web && $(NPM) test

web-build:
	cd web && $(NPM) run build

audit: go-vuln
	cd web && $(NPM) audit --audit-level=critical

check: fmt-check vet go-static python-check test web-static web-test

# Capture source identity after prerequisites and publish only an unchanged build.
define BUILD_EXECUTABLE
@set -eu; \
	provenance="$$($(PYTHON) scripts/build_provenance.py --fields)"; \
	set -- $$provenance; \
	if [ "$$#" -ne 2 ]; then printf '%s\n' 'Source provenance is unavailable.' >&2; exit 1; fi; \
	revision=$$1; \
	pending="$(1).next.$$$$"; \
	trap 'rm -f -- "$$pending"' 0; \
	trap 'exit 1' HUP INT TERM; \
	$(2) $(GO) build -trimpath -buildvcs=false -ldflags "$(LDFLAGS) -X main.commit=$$revision" -o "$$pending" ./cmd/galleryd; \
	after="$$($(PYTHON) scripts/build_provenance.py --fields)"; \
	if [ "$$after" != "$$provenance" ]; then printf '%s\n' 'Source provenance changed during build.' >&2; exit 1; fi; \
	mv -f -- "$$pending" "$(1)"
endef

build: web-build
	mkdir -p bin
	$(call BUILD_EXECUTABLE,bin/galleryd,)

linux-amd64: web-build
	mkdir -p dist/linux-amd64
	$(call BUILD_EXECUTABLE,dist/linux-amd64/galleryd,CGO_ENABLED=0 GOOS=linux GOARCH=amd64)
	cp -R web/build dist/linux-amd64/web

clean:
	rm -rf bin dist web/build web/.svelte-kit

# The two images as people get them. This starts them:
#   GALLERY_VERSION=dev docker compose up --detach
.PHONY: images
images:
	docker build --tag ghcr.io/lukaszliniewicz/carlina-gallery:dev .
	docker build --file docker/database.Dockerfile --tag ghcr.io/lukaszliniewicz/carlina-gallery-database:dev .

# Disposable development environment.
.PHONY: dev-up dev-status dev-stop dev-reset dev-seed dev-smoke dev-test dev-web
dev-up:
	python3 scripts/dev.py up

dev-status:
	python3 scripts/dev.py status

dev-stop:
	python3 scripts/dev.py stop

dev-reset:
	python3 scripts/dev.py reset --yes

dev-test:
	python3 -m unittest discover -s scripts -p 'test_dev*.py'

# PHOTOS=100000 adds a whole invented library.
dev-seed:
	python3 scripts/dev_seed.py $(if $(PHOTOS),--photos $(PHOTOS))

dev-web:
	$(NPM) --prefix web run build

dev-smoke:
	python3 scripts/dev.py status
	cd dev && npm ci && npm exec -- playwright test
