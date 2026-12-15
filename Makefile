SHELL         := /bin/bash
.SHELLFLAGS   := -euo pipefail -c
.DEFAULT_GOAL := help
MAKEFLAGS     += --no-print-directory

VERSION ?= dev
LDFLAGS := -s -w -X github.com/quenchworks/unoom/src/internal/cli.Version=$(VERSION)

.PHONY: build
build: ## Build bin/unoom
	@CGO_ENABLED=0 go build -trimpath -ldflags "$(LDFLAGS)" -o bin/unoom ./src/cmd/unoom

.PHONY: test
test: ## Run unit tests
	@go test ./...

.PHONY: lint
lint: ## gofmt check and go vet
	@test -z "$$(gofmt -l src)" || { gofmt -l src; exit 1; }
	@go vet ./...

.PHONY: vuln
vuln: ## Scan the module for known CVEs (trivy, comprehensive)
	@trivy fs --scanners vuln --detection-priority comprehensive --exit-code 1 -q .

.PHONY: check
check: lint test vuln ## Everything CI runs

.PHONY: clean
clean: ## Remove bin/
	@rm -rf bin

.PHONY: help
help: ## Show this help
	@grep -E '^[a-z-]+:.*## ' $(MAKEFILE_LIST) | awk 'BEGIN {FS = ":.*## "}; {printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}'
