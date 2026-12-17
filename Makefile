SHELL         := /bin/bash
.SHELLFLAGS   := -euo pipefail -c
.DEFAULT_GOAL := help
.DELETE_ON_ERROR:
MAKEFLAGS     += --warn-undefined-variables --no-print-directory

VERSION ?= $(shell git describe --tags --exact-match 2>/dev/null | sed s/^v// || echo dev)
REPO    ?= unoom
IMAGE   := $(REPO):$(VERSION)
NS      ?= unoom-system
CHART   := charts/unoom
KIND    ?= unoom
BIN     := $(CURDIR)/bin/unoom
LDFLAGS := -s -w -X github.com/quenchworks/unoom/src/internal/cli.Version=$(VERSION)
GO      := CGO_ENABLED=0 go
HELM_ARGS ?=

##@ Develop

.PHONY: build
build: ## Build bin/unoom
	@$(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $(BIN) ./src/cmd/unoom
	@echo "built $(BIN) ($(VERSION))"

.PHONY: test
test: ## Run unit tests
	@$(GO) test ./...

.PHONY: lint
lint: ## gofmt check and go vet
	@out=$$(gofmt -l src); [[ -z "$$out" ]] || { echo "gofmt needed:"; echo "$$out"; exit 1; }
	@$(GO) vet ./...

.PHONY: tidy
tidy: ## go mod tidy
	@$(GO) mod tidy

.PHONY: vuln
vuln: ## Scan the module for known CVEs (trivy, comprehensive)
	@trivy fs --scanners vuln --detection-priority comprehensive --exit-code 1 .

.PHONY: check
check: lint test vuln chart-lint ## Everything CI runs

##@ Image and cluster

.PHONY: image
image: ## Build the container image
	@docker build --build-arg VERSION=$(VERSION) -t $(IMAGE) .

.PHONY: kind-up
kind-up: image ## Create a kind cluster and load the image
	@kind get clusters | grep -qx $(KIND) || kind create cluster --name $(KIND)
	@kind load docker-image $(IMAGE) --name $(KIND)

.PHONY: chart-deps
chart-deps:
	@helm dependency build $(CHART) >/dev/null

.PHONY: chart-lint
chart-lint: chart-deps ## helm lint the chart
	@helm lint $(CHART) --strict

.PHONY: deploy
deploy: chart-deps ## helm install the chart into the current kind context, using IMAGE
	@ctx=$$(kubectl config current-context); [[ "$$ctx" == kind-* || "$${FORCE:-}" == 1 ]] || { echo "context $$ctx is not kind-*; FORCE=1 to deploy anyway"; exit 1; }
	@helm upgrade --install unoom $(CHART) -n $(NS) --create-namespace --wait --timeout 3m \
	  --set image.repository=$(REPO) --set image.tag=$(VERSION) $(HELM_ARGS)

.PHONY: e2e
e2e: HELM_ARGS := -f $(CHART)/ci/e2e-values.yaml
e2e: build kind-up deploy ## kind end-to-end: OOM kill a pod, wait for its report and the limit raise
	@helm test unoom -n $(NS) --timeout 3m --logs
	@kubectl apply -f examples/oom-deployment.yaml
	@hack/e2e.sh

.PHONY: kind-down
kind-down: ## Delete the kind cluster
	@kind delete cluster --name $(KIND)

PLATFORMS := linux/amd64 linux/arm64 darwin/amd64 darwin/arm64

.PHONY: dist
dist: chart-deps ## Release artifacts in dist/: a tarball per platform, the packaged chart, checksums
	@for p in $(PLATFORMS); do \
	  os=$${p%/*}; arch=$${p#*/}; out=dist/build/$${os}_$${arch}; \
	  mkdir -p $$out; \
	  GOOS=$$os GOARCH=$$arch $(GO) build -trimpath -ldflags "$(LDFLAGS)" -o $$out/unoom ./src/cmd/unoom; \
	  tar -czf dist/unoom_$(VERSION)_$${os}_$${arch}.tar.gz -C $$out unoom -C $(CURDIR) LICENSE README.md; \
	done
	@# the release chart pulls the catalog image of this version, not the "dev" tag in values.yaml
	@mkdir -p dist/build/chart && cp -r $(CHART) dist/build/chart/
	@sed -i 's/^  tag: "dev"/  tag: "$(VERSION)"/' dist/build/chart/unoom/values.yaml
	@grep -q '^  tag: "$(VERSION)"' dist/build/chart/unoom/values.yaml
	@helm package dist/build/chart/unoom --version $(VERSION) --app-version $(VERSION) -d dist >/dev/null
	@cp $(CHART)/dashboards/unoom.json dist/unoom-dashboard_$(VERSION).json
	@cd dist && sha256sum unoom*$(VERSION)* > checksums.txt
	@cat dist/checksums.txt

.PHONY: assets
assets: ## Regenerate the README diagrams (.github/assets, needs the drawio CLI)
	@cd .github/assets && python3 build.py && for f in architecture flow policy; do drawio -x -f svg -b 16 -o $$f.svg $$f.drawio >/dev/null; done
	@echo "wrote .github/assets/{architecture,flow,policy}.svg"

.PHONY: next-version
next-version: ## Print the next release version (MAJOR.MINOR.YYYYMMDDNN)
	@hack/next-version.sh

.PHONY: clean
clean: ## Remove bin/
	@rm -rf $(CURDIR)/bin

##@ Help

.PHONY: help
help: ## Show this help
	@awk 'BEGIN {FS = ":.*##"} /^##@/ {printf "\n%s\n", substr($$0, 5)} /^[a-zA-Z0-9_-]+:.*##/ {printf "  \033[36m%-10s\033[0m %s\n", $$1, $$2}' $(MAKEFILE_LIST)
