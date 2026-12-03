# Contributing

**Audience:** people changing stackyard's code, tests, Helm chart or docs.

## Prerequisites

- **Go**: the version in the `go` line of [go.mod](go.mod) (currently 1.27.4). Tools such as `controller-gen` and `setup-envtest` are pinned in the `tool` block of `go.mod` and run with `go tool`.
- **Task**: runs the dev commands in [Taskfile.yml](Taskfile.yml). See [Task's installation guide](https://taskfile.dev/installation/), or install the version CI uses with Go: `go install github.com/go-task/task/v3/cmd/task@v3.54.0`.
- **gcc**: `task test` runs the race detector, which needs a C compiler.
- **Docker**: builds the manager image (`task docker-build`) and the e2e images.
- **kind**, **kubectl** and **Helm**: needed for `task e2e` and `task quickstart`. `task helm-test` needs only Go, because it installs the Helm version pinned in `go.mod`.

The first `task test` downloads the envtest assets (`kube-apiserver` and `etcd`) and needs network access. They are cached afterwards. The Kubernetes version is set by `K8S_VERSION` (default 1.37.0).

## Tasks

Run `task --list` for the list. The useful ones:

| Task | What it does |
|---|---|
| `task fmt-check` | Fails if `gofmt` would change anything. |
| `task vet` | Runs `go vet ./...`. |
| `task lint` | Runs golangci-lint (`GOLANGCI_LINT_VERSION`, default v2.15.0) with the config in `.golangci.yaml`. |
| `task test` | Runs the unit and envtest suite with `-race`. |
| `task envtest` | Prints the envtest assets path, for `KUBEBUILDER_ASSETS`. |
| `task generate` | Regenerates deepcopy code, CRDs and RBAC, and copies them into the Helm chart. See [Generated files](#generated-files). |
| `task verify-generate` | Runs `generate`, then fails if that changed anything under `api`, `config` or `deploy`. |
| `task helm-test` | Lints the chart and compares its default render with the golden file. Also runs behaviour checks on value combinations. |
| `task helm-golden` | Rewrites the chart's golden file. Use it only after an intended chart change. |
| `task build` | Builds `bin/stackyard-manager`. |
| `task docker-build` | Builds the manager image (`IMG`, default `stackyard-manager:dev`). |
| `task e2e` | Builds the images, creates the kind cluster `stackyard-e2e` if it is missing, and runs the e2e suite. The cluster stays up afterwards. |
| `task e2e-down` | Deletes the e2e kind cluster. Set `E2E_CLUSTER` to delete a different one. |
| `task quickstart` | Creates a kind cluster, installs the chart and applies `examples/shop`. |

Set variables on the command line, such as `task test K8S_VERSION=1.36.0`, or in the environment.

Common checks before a PR:

```sh
task fmt-check vet lint test helm-test
task verify-generate
```

To run a single package's tests with the envtest assets:

```sh
KUBEBUILDER_ASSETS="$(task envtest)" go test -race ./internal/render/
```

### Golden files

There are two kinds, and both are refreshed with an explicit update step:

- **Chart render.** `deploy/helm/stackyard/testdata/default.golden.yaml`. If `task helm-test` reports a diff after an intended chart change, review the diff, then run `task helm-golden` and commit the file.
- **Go render tests.** Files under `internal/render/testdata/`, such as `good.golden.yaml`. Rewrite them with `go test ./internal/render/ -update`, and review the diff before committing.

## Repository layout

| Path | Contents |
|---|---|
| `api/v1alpha1/` | The `stackyard.dev/v1alpha1` types, CEL validation markers and generated deepcopy code. |
| `cmd/stackyard-manager/` | The manager binary: flags, wiring, and the metrics and health endpoints. |
| `internal/controller/` | The Environment reconciler, the only package that wires the others together. `reasons.go` lists the condition reasons. |
| `internal/resolve/` | Turns an Environment and its System into immutable revision content (commits and digests). |
| `internal/github/` | Reads refs and fetches chart tarballs from GitHub's API. |
| `internal/registry/` | Resolves image tags to digests, with the registry allowlist and the SSRF-safe dialer. |
| `internal/render/` | Renders charts client-side with the Helm SDK and validates the output. |
| `internal/apply/` | Server-side apply as the environment's impersonated ServiceAccount, and the namespace guardrails. |
| `internal/deps/` | The dependency provider interface and shared helpers. `deps/postgres/` covers CloudNativePG and direct mode, `deps/external/` covers external classes. |
| `config/` | Sources for the chart: `crd/bases/` (generated), `rbac/` (`role.yaml` generated, the rest hand-written, `examples/` for admin Roles), and `policy/` (hand-written admission policies). |
| `deploy/helm/stackyard/` | The Helm chart, the install path. `templates/crds`, `templates/rbac` and `templates/policy` are copies of `config/`. |
| `examples/` | Sample Systems, Environments and charts: `shop`, `shop-pg`, `informer`, `custom-kinds`, `chartpolicy`, `bad` (must be refused), `github-actions`. |
| `hack/` | Scripts run by tasks and CI, such as `helm-test.sh`, `sync-chart.sh`, `quickstart.sh` and `e2e-setup.sh`. `hack/e2e/` holds cluster manifests for the e2e suite. |
| `test/e2e/` | The kind-based e2e suite (build tag `e2e`). `test/e2e/fakegithub/` serves the examples as fake commits. |
| `docs/` | User documentation. |

## Generated files

Never edit these by hand:

- `api/**/zz_generated.deepcopy.go`
- `config/crd/bases/*.yaml`
- `config/rbac/role.yaml`
- `deploy/helm/stackyard/templates/crds/`, `templates/rbac/` and `templates/policy/`

Edit the Go markers or the hand-written sources instead (`config/policy/`, the other files in `config/rbac/`, and `config/rbac/examples/`), then run `task generate`. `hack/sync-chart.sh` copies the CRDs, RBAC and policies into the chart. It also adds the `crds.install` wrapper and `helm.sh/resource-policy: keep` to the CRDs, and sets the manager's ServiceAccount name in the policies. CI runs `verify-generate`, so a stale generated file fails the build.

## Conventions

- Module `github.com/hotpathsystems/stackyard`. Go code follows the version in `go.mod`.
- Wrap errors with context: `fmt.Errorf("context: %w", err)`.
- Logging uses `log/slog`. Packages take a `*slog.Logger` and fall back to `slog.Default()`. controller-runtime logs are bridged to slog.
- Tests use the standard `testing` package, with `t.Helper()` and table-driven cases. Do not add testify or Ginkgo.
- envtest is started once per package in `TestMain`. Each test creates its own namespace with `GenerateName`.
- Code where time matters takes an injectable clock (a `func() time.Time` field), so tests can control it.
- Golden files live in `testdata/` and are refreshed with an explicit `-update` flag (see [Golden files](#golden-files)).
- Tools are pinned in the `tool` directive of `go.mod`, and run with `go tool`.
- GitHub Actions are pinned by commit SHA, and workflows default to `permissions: contents: read`.

## Commits and pull requests

- PR titles must follow [Conventional Commits](https://www.conventionalcommits.org/), for example `fix(render): reject hostPort`. The **Lint PR Title** workflow fails otherwise.
- PRs are squash-merged, so the PR title becomes the commit message on `main`.
- CI runs `fmt-check`, `vet` (plus `actionlint`), `verify-generate`, `test`, `helm-test`, the image build and `govulncheck` on each pull request. `e2e` is slow, so it runs on pushes to `main` and on pull requests labelled `e2e`. Run the first few locally before pushing.

## Releases

Maintainers cut releases from the Actions tab:

1. Open **Actions > release > Run workflow** and choose `main`.
2. Enter the version as `vX.Y.Z`, or `vX.Y.Z-pre` for a pre-release.

The workflow requires `main` and a passing CI run for that commit. It then creates the tag at that commit, builds the multi-arch (amd64 and arm64) image, pushes it to GHCR with an SBOM and provenance, and signs it with cosign. It then packages and pushes the Helm chart with `image.digest` set to that image, signs the chart, and creates the GitHub release.

A version can be used only once. If a later job fails, use **Re-run failed jobs** to finish the release. Do not use **Re-run all jobs**, because the tag already exists. Use a new version instead.
