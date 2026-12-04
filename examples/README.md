# Examples

**Audience:** people learning stackyard by reading and applying its examples, and contributors who run the end-to-end suite.

Each directory is a small application: one or more Helm charts, a `System` that names them, and an `Environment` that deploys it. Some add a `DependencyClass`, a `ChartPolicy` or a ceiling ClusterRole. The charts run [agnhost](https://github.com/kubernetes/kubernetes/tree/master/test/images/agnhost), a small test image.

Read [getting started](../docs/getting-started.md) first. For what each object means, see [concepts](../docs/concepts.md).

## Index

| Directory | Shows | Prerequisites | How to apply |
| --- | --- | --- | --- |
| [`shop/`](shop/) | A three-component `System` (`frontend`, `checkout-api`, `worker`) and an `Environment` that pins all three. The `frontend` chart renders an Ingress only when previews are on. | stackyard installed. Preview hosts need `preview.domain` set. | Create a namespace, then apply `system.yaml` and `environment.yaml` into it. See [Applying an example](#applying-an-example). |
| [`shop-pg/`](shop-pg/) | A `postgres` dependency. The chart reads the binding Secret through `.Values.stackyard.bindings.postgres`. Uses the `pg-logical` `DependencyClass`. | stackyard installed. A CloudNativePG cluster with `enableSuperuserAccess: true` and the admin Role. `hack/e2e-setup.sh` creates both. | Apply `class.yaml` (cluster-scoped), then `system.yaml` and `environment.yaml` into a namespace. |
| [`informer/`](informer/) | `ChartPolicy` for RBAC. A chart renders a ServiceAccount, ClusterRole and ClusterRoleBinding, and a namespaced Role variant. A variant that asks for `secrets` is refused with `ApplyForbidden`. | stackyard installed. Apply `ceiling.yaml` first. Edit `policy.yaml` so `selector.namespaces` matches the namespace of the `System`. | Apply `ceiling.yaml`, then `policy.yaml`, then `system.yaml` and `environment.yaml`. |
| [`custom-kinds/`](custom-kinds/) | `customKinds`: an ExternalSecret and a Traefik IngressRoute, each in an allowed variant and a refused variant. | stackyard installed. Presets from [`chartpolicy/`](chartpolicy/) for the two kinds, with `selector.namespaces` edited. The ExternalSecret preset needs a `ClusterSecretStore` named `pr-envs`. The IngressRoute preset needs preview Ingress on. | Apply the presets, then `system.yaml` and `environment.yaml`. `system.yaml` defines only the `secret-ok` System; stackyard's tests create one System per chart. |
| [`chartpolicy/`](chartpolicy/) | Ready-to-edit `ChartPolicy` presets with their ceiling ClusterRoles: ExternalSecret, Traefik IngressRoute and Agones Fleet. See its [README](chartpolicy/README.md). | Depends on the kind. Agones 1.60 or later for the Fleet preset. | Edit `selector.namespaces` and the other marked fields, then `kubectl apply -f <file>`. |
| [`bad/`](bad/) | A negative test. The chart renders a ClusterRole with no `ChartPolicy` allowing it, so stackyard refuses it: the Environment ends with `Deployed=False/RenderRejected`. The `bad-ingress` chart in the same directory is an Ingress with previews off, refused the same way. stackyard's tests use it; `system.yaml` does not. | stackyard installed. | Apply `system.yaml` and `environment.yaml`, then check `kubectl -n <namespace> get environment bad -o yaml`. |
| [`github-actions/`](github-actions/) | Workflows and RBAC for PR previews from CI. | A repository with a cluster the workflows can reach. | Not applied directly. See [its README](github-actions/README.md) and [docs/ci.md](../docs/ci.md). |

## Fake GitHub and real GitHub

The examples are written for the end-to-end suite, which serves each directory from a fake GitHub:

- The suite serves `examples/<name>/` as the root of the repository `stackyard-examples/<name>`. A `System` in an example points at `repo: stackyard-examples/<name>`.
- The fake GitHub accepts any 40-character commit and always serves the same tree. The commit pins in the examples are `aaaa…a` (40 `a` characters) for that reason.
- The suite's fake GitHub serves only these examples. The repository `stackyard-examples/<name>` does not exist on github.com, so an example cannot deploy against real GitHub as it is.

To use an example against real GitHub:

1. Push the `charts/` directory to the root of a repository you own. The `chartPath` values (`charts/<name>`) then match.
2. In `system.yaml`, change `repo` to your repository and `defaultRef` to a branch that exists.
3. In `environment.yaml`, replace each `commit` with a real 40-character SHA from that repository. Use `ref` instead if you want a branch to be followed.
4. Make sure an image exists for each commit: stackyard looks up the `sha-<commit>` tag. Alternatively, set `imageDigest` on each component to a digest you have.
5. If the repository is private, give the manager read access with a GitHub App (`github.app`) or `github.tokenSecret`. See [install](../docs/install.md).

The workloads still run agnhost from `registry.k8s.io`. The examples pin it by digest: `registry.k8s.io/e2e-test-images/agnhost:2.53`, the multi-arch index `sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85`. Charts take their image from `{{ .Values.stackyard.image }}`, so you do not have to change the charts when the image changes.

## Applying an example

The examples do not set a namespace, so choose one with `-n`. The commands below show the pattern for `shop`. They work only where the `stackyard-examples/shop` repository is served, which means the quickstart's fake GitHub. For a real GitHub, follow the steps in [Fake GitHub and real GitHub](#fake-github-and-real-github) first.

```sh
kubectl create namespace examples
kubectl -n examples apply -f examples/shop/system.yaml -f examples/shop/environment.yaml
kubectl -n examples get environment alice-shop
```

A `System` must be in the same namespace as the `Environment` that uses it. Check the result with the conditions in [operations](../docs/operations.md#conditions).

Cluster-scoped objects (`DependencyClass`, `ChartPolicy` and ceiling ClusterRoles) are not namespaced. Apply them without `-n`.

Most examples set `ttl: 72h`, so their Environments expire on their own. Delete one early with `kubectl -n examples delete environment alice-shop`.
