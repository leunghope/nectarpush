# apps/api-go Makefile — Go backend entry points.
GO ?= go
# Native tests need only Go and Web assets. Dual-backend checks set nodeinterop.
GO_TAGS ?=
SQLC ?= sqlc
OAPI_CODEGEN ?= oapi-codegen

# `go:embed` can only embed files inside this module, so the Vite output is
# copied here before building (stage 5 / T5.1). The copied directory is
# gitignored; dist/.gitkeep is the tracked placeholder that keeps the embed
# pattern valid before `make web` has ever run.
WEB_DIST ?= ../web/dist
EMBED_DIST := internal/web/dist

.PHONY: build web test vet lint gen gen-check

# Copy the built frontend into the module. `touch` restores the tracked
# placeholder that `rm -rf` removed, so `git status` stays clean after a build.
web:
	rm -rf $(EMBED_DIST)
	mkdir -p $(EMBED_DIST)
	cp -R $(WEB_DIST)/. $(EMBED_DIST)/
	touch $(EMBED_DIST)/.gitkeep
	$(GO) run ./internal/web/genmeta $(EMBED_DIST)

# Self-contained binary: the SPA and the migrations are embedded, so `bin/np`
# runs from any working directory (T5.1/T5.2).
build: web
	mkdir -p bin
	version=$$(node -p 'require("../../package.json").version.trim()') && test -n "$$version" && \
	$(GO) build -trimpath -ldflags "-s -w -X main.defaultVersion=$$version" -o bin/np ./cmd/np

test:
	$(GO) test -tags="$(GO_TAGS)" -count=1 ./...

vet:
	$(GO) vet -tags="$(GO_TAGS)" ./...

lint:
	golangci-lint run $(if $(GO_TAGS),--build-tags=$(GO_TAGS)) ./...

OPENAPI_CMD = $(OAPI_CODEGEN) -config oapi-codegen.yaml

gen:
	$(SQLC) generate
	$(OPENAPI_CMD) -o api/openapi.gen.go ../../docs/openapi.yaml

gen-check:
	$(SQLC) diff
	bash -o pipefail -c '$(OPENAPI_CMD) ../../docs/openapi.yaml | cmp - api/openapi.gen.go'
