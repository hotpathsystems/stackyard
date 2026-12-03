# GitHub Actions: PR previews

Files for an app repository that gets a preview Environment for each pull request. Label a pull request `preview` to create it, push to redeploy it, and close the pull request or remove the label to delete it.

- `environment.yaml` goes to `.github/preview/environment.yaml`. It is the preview Environment, with `${PR}` and `${SHA}` placeholders.
- `preview-create.yml` goes to `.github/workflows/`. It applies the manifest and waits until the head commit is Ready.
- `preview-delete.yml` goes to `.github/workflows/`. It deletes the same Environment.
- `ci-rbac.yaml` is applied once to the cluster. It grants the CI identity access to Environments in the `previews` namespace.

Setup, the trust model and how each file works are in [docs/ci.md](../../docs/ci.md). Read that page before you use these files.

When previews are enabled, the Environment's `status.host` holds the preview host. When they are not, reach a workload with `kubectl port-forward` to a Service in the namespace named by `status.namespace`.
