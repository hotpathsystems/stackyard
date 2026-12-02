# GitHub Actions: PR previews

Two workflows for an app repo:

- `preview-create.yml`: label a PR `preview` → an Environment `<system>-pr-<number>` running the PR's head commit for this repo's component (others run the System default). Every push redeploys.
- `preview-delete.yml`: close the PR or remove the label → the Environment is deleted and stackyard tears everything down.

## Setup (once)

1. Create a `previews` namespace with a `System` in it (see `../shop/system.yaml`).
2. Apply `ci-rbac.yaml` and bind it to your CI identity. It only grants Environment access in `previews`.
3. Add the kubeconfig for that identity as the repo secret `STACKYARD_KUBECONFIG`, or replace the "Configure cluster access" step with your cloud's OIDC login.
4. Copy both workflows to `.github/workflows/` and set `NAMESPACE`, `SYSTEM` and `COMPONENT`.
5. Make sure your normal CI pushes the image tag stackyard looks up: `sha-<commit>` (or whatever the manager's `--image-tag-template` says).

## Notes

- `ttl: 72h` deletes forgotten previews even if the delete workflow never runs.
- Fork PRs are skipped; stackyard v0.1 refuses them too.
- There is no URL yet: Ingress/HTTPRoute are not allowed kinds, so reach a preview with `kubectl port-forward -n <status.namespace> svc/<name> 8080:80`.
- The fake GitHub used by `make e2e` serves every directory here as a repo; this one has no charts and is not used by the suite.
