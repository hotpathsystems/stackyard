K8S_VERSION ?= 1.37.0
GOLANGCI_LINT_VERSION ?= v2.15.0
IMG ?= stackyard-manager:dev
# CI sets ENVTEST_FLAGS=-i (installed only) after prefetching the assets.
ENVTEST_FLAGS ?=

.PHONY: help test fmt-check vet lint generate verify-generate envtest build docker-build helm-test helm-golden quickstart e2e e2e-down

help: ## list targets
	@grep -hE '^[a-z0-9-]+:.*## ' $(MAKEFILE_LIST) | awk -F':.*## ' '{printf "  %-16s %s\n", $$1, $$2}'

# test runs with envtest assets so the CRD validation tests execute.
# First run needs network (setup-envtest downloads kube-apiserver/etcd); -race needs gcc.
test: ## unit and envtest suite (-race)
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use $(ENVTEST_FLAGS) -p path $(K8S_VERSION))" go test -race ./...

# envtest prints the assets path for use as KUBEBUILDER_ASSETS.
envtest:
	@go tool setup-envtest use $(ENVTEST_FLAGS) -p path $(K8S_VERSION)

fmt-check: ## fail if gofmt would change anything
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }

vet: ## go vet
	go vet ./...

lint: ## golangci-lint (config: .golangci.yaml)
	go run github.com/golangci/golangci-lint/v2/cmd/golangci-lint@$(GOLANGCI_LINT_VERSION) run

generate: ## deepcopy, CRDs, RBAC, and their copy into the Helm chart
	go tool controller-gen object paths=./api/...
	go tool controller-gen crd rbac:roleName=stackyard-manager paths=./... output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac
	hack/sync-chart.sh

verify-generate: generate ## fail if generated files are stale
	test -z "$$(git status --porcelain -- api config deploy)" || { git status --porcelain -- api config deploy; exit 1; }

build: ## build bin/stackyard-manager
	CGO_ENABLED=0 go build -trimpath -o bin/stackyard-manager ./cmd/stackyard-manager

docker-build: ## build the manager image
	docker build -t $(IMG) .

# helm-test lints the chart, compares the default render with its golden file
# and checks value combinations. helm-golden refreshes the golden file.
helm-test: ## lint and render-test the Helm chart
	hack/helm-test.sh

helm-golden: ## refresh the chart's golden render
	hack/helm-test.sh -update

quickstart: ## kind cluster + chart + examples/shop (see docs/getting-started.md)
	hack/quickstart.sh

# e2e builds images, (re)creates the kind cluster stackyard-e2e and runs the
# suite. The cluster is left up for inspection; `make e2e-down` removes it.
e2e: ## kind e2e suite (cluster stays up; see e2e-down)
	hack/e2e-setup.sh
	E2E_KUBECONFIG=$(CURDIR)/bin/e2e.kubeconfig go test -tags e2e ./test/e2e/... -count=1 -v -timeout 20m

e2e-down: ## delete the e2e kind cluster
	kind delete cluster --name $(or $(E2E_CLUSTER),stackyard-e2e)
	rm -f bin/e2e.kubeconfig
