K8S_VERSION ?= 1.37.0
IMG ?= stackyard-manager:dev
# CI sets ENVTEST_FLAGS=-i (installed only) after prefetching the assets.
ENVTEST_FLAGS ?=

.PHONY: test fmt-check vet generate verify-generate envtest build docker-build e2e e2e-down

# test runs with envtest assets so the CRD validation tests execute.
# First run needs network (setup-envtest downloads kube-apiserver/etcd); -race needs gcc.
test:
	KUBEBUILDER_ASSETS="$$(go tool setup-envtest use $(ENVTEST_FLAGS) -p path $(K8S_VERSION))" go test -race ./...

# envtest prints the assets path for use as KUBEBUILDER_ASSETS.
envtest:
	@go tool setup-envtest use $(ENVTEST_FLAGS) -p path $(K8S_VERSION)

fmt-check:
	test -z "$$(gofmt -l .)" || { gofmt -l .; exit 1; }

vet:
	go vet ./...

generate:
	go tool controller-gen object paths=./api/...
	go tool controller-gen crd rbac:roleName=stackyard-manager paths=./... output:crd:artifacts:config=config/crd/bases output:rbac:artifacts:config=config/rbac

verify-generate: generate
	test -z "$$(git status --porcelain -- api config)" || { git status --porcelain -- api config; exit 1; }

build:
	CGO_ENABLED=0 go build -trimpath -o bin/stackyard-manager ./cmd/stackyard-manager

docker-build:
	docker build -t $(IMG) .

# e2e builds images, (re)creates the kind cluster stackyard-e2e and runs the
# suite. The cluster is left up for inspection; `make e2e-down` removes it.
e2e:
	hack/e2e-setup.sh
	E2E_KUBECONFIG=$(CURDIR)/bin/e2e.kubeconfig go test -tags e2e ./test/e2e/... -count=1 -v -timeout 20m

e2e-down:
	hack/e2e-teardown.sh
