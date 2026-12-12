# Pinned so local runs and CI lint with the same rules. v2.16.0 is the first release that reads the export data of
# Go 1.27.4, which the Encore SDK requires.
GOLANGCI_LINT_VERSION := v2.16.0
GOLANGCI_LINT := go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION)

# Pinned for the same reason: local runs and CI must format, lint and generate identically.
BUF_VERSION := v1.55.1
BUF := go run github.com/bufbuild/buf/cmd/buf@$(BUF_VERSION)

# What proto-breaking compares against; CI points it at the remote main branch.
BREAKING_AGAINST ?= .git#branch=main

TEMPORAL_DB := .temporal/dev.db

.DEFAULT_GOAL := help

## help: list the available targets.
.PHONY: help
help:
	@echo 'Usage: make <target>'
	@echo ''
	@awk '/^## / { sub(/^## /, ""); i = index($$0, ": "); printf "  %-16s %s\n", substr($$0, 1, i - 1), substr($$0, i + 2) }' $(MAKEFILE_LIST)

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

## proto: regenerate Go code from the protos into gen/go.
.PHONY: proto
proto:
	rm -rf gen/go
	$(BUF) generate

## proto-lint: lint the protos and check their formatting.
.PHONY: proto-lint
proto-lint:
	$(BUF) lint
	$(BUF) format --diff --exit-code

## proto-breaking: fail on wire- or source-incompatible proto changes against main.
.PHONY: proto-breaking
proto-breaking:
	$(BUF) breaking --against '$(BREAKING_AGAINST)'

## proto-deps: re-export the third-party protos Encore imports into third_party/proto.
.PHONY: proto-deps
proto-deps:
	rm -rf third_party/proto
	$(BUF) export buf.build/googleapis/googleapis \
		--path google/api/annotations.proto --path google/api/http.proto --path google/type/money.proto \
		-o third_party/proto
	$(BUF) export buf.build/bufbuild/protovalidate --path buf/validate/validate.proto -o third_party/proto

## generate: regenerate everything generated: protobuf code, third-party protos and mocks.
.PHONY: generate
generate: proto proto-deps
	go generate ./...

## generated-check: fail if generated files differ from what the sources produce.
.PHONY: generated-check
generated-check: generate
	git add -N gen third_party
	git diff --exit-code -- gen third_party '*_test.go'

## check: everything CI runs.
.PHONY: check
check: tidy build proto-lint lint vuln test generated-check
