# Pinned so local runs and CI lint with the same rules. v2.16.0 is the first release that reads the export data of
# Go 1.27.4, which the Encore SDK requires.
GOLANGCI_LINT_VERSION := v2.16.0
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

TEMPORAL_DB := .temporal/dev.db

.DEFAULT_GOAL := help

## help: list the available targets.
.PHONY: help
help:
	@echo 'Usage: make <target>'
	@echo ''
	@awk '/^## / { sub(/^## /, ""); i = index($$0, ": "); printf "  %-10s %s\n", substr($$0, 1, i - 1), substr($$0, i + 2) }' $(MAKEFILE_LIST)

## run: start the app with Encore (gateway on http://api.localhost:4000).
.PHONY: run
run:
	encore run

## temporal: start the local Temporal dev server (UI on http://localhost:8233), keeping state in .temporal/.
.PHONY: temporal
temporal:
	@mkdir -p $(dir $(TEMPORAL_DB))
	temporal server start-dev --db-filename $(TEMPORAL_DB)

## build: compile every package.
.PHONY: build
build:
	go build -o /dev/null ./...

## test: run the test suite with the race detector.
.PHONY: test
test:
	go test -race -count=1 ./...

## lint: run golangci-lint without changing files, as CI does.
.PHONY: lint
lint:
	$(GOLANGCI_LINT) run ./...

## lint-fix: run golangci-lint and apply its automatic fixes and formatting.
.PHONY: lint-fix
lint-fix:
	$(GOLANGCI_LINT) run --fix ./...

## vuln: scan dependencies for known vulnerabilities reachable from our code.
.PHONY: vuln
vuln:
	go tool govulncheck ./...

## tidy: tidy go.mod and fail if it changed.
.PHONY: tidy
tidy:
	go mod tidy
	git diff --exit-code -- go.mod go.sum

## check: everything CI runs.
.PHONY: check
check: tidy build lint vuln test
