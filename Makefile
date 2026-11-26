SHELL := /bin/bash
GO ?= go
IMG ?= tidekeeper:dev
ENVTEST_K8S_VERSION ?= 1.37.0
LOCALBIN := $(CURDIR)/bin
TESTBIN := $(CURDIR)/testbin
CHART := charts/tidekeeper

.PHONY: help
help: ## Show this help
	@grep -E '^[a-zA-Z_-]+:.*?## ' $(MAKEFILE_LIST) | awk 'BEGIN{FS=":.*?## "}{printf "  %-16s %s\n", $$1, $$2}'

.PHONY: generate
generate: ## Regenerate deepcopy code, CRDs and RBAC, and sync the chart CRDs
	$(GO) tool controller-gen object paths=./api/...
	$(GO) tool controller-gen crd paths=./api/... output:crd:artifacts:config=config/crd/bases
	$(GO) tool controller-gen rbac:roleName=tidekeeper-manager paths=./internal/controller/... output:rbac:dir=config/rbac
	$(GO) tool controller-gen webhook paths=./internal/webhook/... output:webhook:dir=config/webhook
	cp config/crd/bases/*.yaml $(CHART)/crds/

.PHONY: fmt
fmt: ## Format Go sources
	$(GO) fmt ./...

.PHONY: vet
vet: ## Run go vet
	$(GO) vet ./...

.PHONY: lint
lint: ## Run golangci-lint
	golangci-lint run

.PHONY: tools
tools: ## Install setup-envtest and helm into ./bin (project-local)
	GOBIN=$(LOCALBIN) $(GO) install sigs.k8s.io/controller-runtime/tools/setup-envtest@latest
	GOBIN=$(LOCALBIN) $(GO) install helm.sh/helm/v3/cmd/helm@v3.22.1

.PHONY: envtest
envtest: ## Download the envtest control-plane binaries into ./testbin
	$(LOCALBIN)/setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(TESTBIN) -p path

.PHONY: test
test: ## Unit tests plus envtest suites (run `make tools envtest` once first)
	KUBEBUILDER_ASSETS="$$($(LOCALBIN)/setup-envtest use $(ENVTEST_K8S_VERSION) --bin-dir $(TESTBIN) -i -p path)" \
		$(GO) test -p 2 -race -coverpkg=./internal/...,./cmd/... -coverprofile=cover.out ./...

.PHONY: test-short
test-short: ## Tests that need no control plane (envtest suites are skipped)
	$(GO) test -p 2 -race -short ./...

.PHONY: helm
helm: ## Lint and render the chart in every webhook certificate mode
	$(LOCALBIN)/helm lint $(CHART)
	$(LOCALBIN)/helm template tidekeeper $(CHART) --kube-version 1.34.0 > /dev/null
	$(LOCALBIN)/helm template tidekeeper $(CHART) --kube-version 1.34.0 --set webhook.certManager.enabled=true > /dev/null
	$(LOCALBIN)/helm template tidekeeper $(CHART) --kube-version 1.34.0 --set webhook.enabled=false > /dev/null

.PHONY: build
build: ## Build the manager binary
	CGO_ENABLED=0 $(GO) build -trimpath -o $(LOCALBIN)/tidekeeper ./cmd/tidekeeper

.PHONY: docker-build
docker-build: ## Build the container image
	DOCKER_BUILDKIT=1 docker build -t $(IMG) .

.PHONY: clean
clean: ## Remove build outputs and envtest binaries
	rm -rf $(LOCALBIN) $(TESTBIN) cover.out
