# Examples

Each directory is one "repo" for the e2e suite (`test/e2e/fakegithub` serves
`examples/<name>/` as the root of `stackyard-examples/<name>` at any commit):

- `shop/` has three charts (`frontend`, `checkout-api`, `worker`), a `System` and an `Environment`.
- `shop-pg/` has one chart whose pods read the postgres binding Secret (`stackyard.bindings.postgres`), a `System`, an `Environment` and the `DependencyClass` `pg-logical`. It needs the CloudNativePG cluster `hack/e2e/cnpg-cluster.yaml` (`hack/e2e-setup.sh` installs both) and the admin Role in `config/rbac/examples/`.
- `informer/` shows ChartPolicy: a chart that ships a ServiceAccount, ClusterRole and ClusterRoleBinding (pods read cluster-wide), a variant asking for `secrets` (refused, `ApplyForbidden`), a namespaced Role/RoleBinding variant, and the admin's `ceiling.yaml` and `policy.yaml`. The e2e suite creates Systems from `system.yaml` pointing at each chart.
- `bad/` has a chart that renders a ClusterRole; stackyard must refuse it (`Deployed=False/RenderRejected`).
- `github-actions/` is not used by the suite: two workflows for an app repo that create a PR preview Environment when the PR is labelled `preview` and delete it when the PR closes, plus the CI identity's Role.

All workloads run [agnhost](https://github.com/kubernetes/kubernetes/tree/master/test/images/agnhost)
(`registry.k8s.io/e2e-test-images/agnhost:2.53`), a small Kubernetes test image
that serves HTTP (`netexec`) or idles (`pause`). It also provides `connect`,
which the e2e suite uses to probe network isolation. Charts take their image
from the injected `{{ .Values.stackyard.image }}`; the Environments pin the
multi-arch index digest `sha256:99c6b4bb4a1e1df3f0b3752168c89358794d02258ebebc26bf21c29399011a85`.

The commit pins (`aaaa…a`, forty hex characters) are fake: the fake GitHub
accepts any commit and always serves the same tree. Against real GitHub, replace
them with real SHAs of your own chart repos.
