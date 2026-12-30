# apps/api-go Makefile — Go backend entry points.
GO ?= go
# Some shells export a stale GOROOT that disagrees with the go binary on PATH;
# go locates its own root reliably when GOROOT is unset.
GOENV ?= env -u GOROOT
SQLC ?= sqlc
OAPI_CODEGEN ?= oapi-codegen

# `go:embed` can only embed files inside this module, so the Vite output is
# copied here before building (stage 5 / T5.1). The copied directory is
# gitignored; dist/.gitkeep is the tracked placeholder that keeps the embed
# pattern valid before `make web` has ever run.
WEB_DIST ?= ../web/dist
EMBED_DIST := internal/web/dist

.PHONY: build web test vet lint gen gen-check

# Copy the built frontend into the module. The placeholder is recreated before
# copying so `git status` stays clean even when validation fails. genmeta
# refuses missing/empty/placeholder-only dists, missing assets, unmanifested or
# tampered artifacts and artifacts from an earlier build round (see
# NP_BUILD_STARTED_AT_MS / NP_BUILD_ROUND).
web:
	@test -d "$(WEB_DIST)" || { echo "WEB_DIST directory not found: $(WEB_DIST) (build the Web app first)" >&2; exit 1; }
	$(GOENV) $(GO) run ./internal/web/genmeta verify --source "$(WEB_DIST)"
	rm -rf $(EMBED_DIST)
	mkdir -p $(EMBED_DIST)
	touch $(EMBED_DIST)/.gitkeep
	cp -R "$(WEB_DIST)/." "$(EMBED_DIST)/"
	rm -f "$(EMBED_DIST)/.np-build-manifest.json"
	$(GOENV) $(GO) run ./internal/web/genmeta record --source "$(WEB_DIST)" --dest "$(EMBED_DIST)"

# Self-contained binary: the SPA and the migrations are embedded, so `bin/np`
# runs from any working directory (T5.1/T5.2). Remove the old binary first so a
# failed build can never leave a stale executable behind.
build: web
	mkdir -p bin
	rm -f bin/np
	version=$$(node -p 'require("../../package.json").version.trim()') && test -n "$$version" && \
	$(GOENV) $(GO) build -trimpath -ldflags "-s -w -X main.defaultVersion=$$version" -o bin/np ./cmd/np
	test -x bin/np

test:
	$(GOENV) $(GO) test -count=1 ./...

vet:
	$(GOENV) $(GO) vet ./...

lint:
	golangci-lint run ./...

OPENAPI_CMD = $(OAPI_CODEGEN) -config oapi-codegen.yaml

gen:
	$(SQLC) generate
	$(OPENAPI_CMD) -o api/openapi.gen.go ../../docs/openapi.yaml

gen-check:
	$(SQLC) diff
	bash -o pipefail -c '$(OPENAPI_CMD) ../../docs/openapi.yaml | cmp - api/openapi.gen.go'
