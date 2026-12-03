# GitHub Actions: PR previews

An app repo gets three files:

- `environment.yaml` → `.github/preview/environment.yaml`: the preview Environment, a normal manifest with `${PR}` and `${SHA}` placeholders. Edit it like any Environment (System, namespace, dependencies, TTL).
- `preview-create.yml` → `.github/workflows/`: label a PR `preview` and it applies the manifest, then waits until the PR's head commit is Ready. Every push redeploys.
- `preview-delete.yml` → `.github/workflows/`: close the PR or remove the label and it deletes the same manifest; stackyard tears everything down.

## Setup (once)

1. Create the manifest's namespace and put the `System` it names in it (an Environment only finds a System in its own namespace): `kubectl create namespace previews && kubectl -n previews apply -f ../shop/system.yaml`. Name your repo's component under `components:` exactly as the System does; a name the System lacks fails with `UnknownOverride`.
2. Apply `ci-rbac.yaml` and bind it to your CI identity.
3. Add that identity's kubeconfig as the repo secret `STACKYARD_KUBECONFIG`, or replace the "Configure cluster access" step with your cloud's OIDC login.
4. Make sure your normal CI pushes the image tag stackyard looks up: `sha-<commit>` (or whatever the manager's `--image-tag-template` says).

## Notes

- `ttl: 72h` counts from the last push (each push changes `stackyard.dev/extend`), so forgotten previews are deleted even if the delete workflow never runs. Annotate an Environment `stackyard.dev/pinned` to keep it past its TTL.
- The workflows use the manifest from the PR's head commit, so a PR that edits it previews its own change. That also means a PR can rename it onto another PR's Environment in `previews` (the Role is per namespace, not per name). Only same-repo PRs run, and their authors can already edit the workflows and use the secret, so this trusts repo writers, nothing more.
- There is no URL yet: Ingress and HTTPRoute are not allowed kinds. Reach a preview with `kubectl port-forward -n <status.namespace> svc/<chart's Service name> 8080:80`.
