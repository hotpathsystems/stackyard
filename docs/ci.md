# PR previews from CI

**Audience:** developers and the people who own CI for an app repository. You need to be able to edit a GitHub Actions workflow and have `kubectl` access to the cluster where stackyard runs.

A preview is an `Environment` that CI creates for one pull request. It pins each component to the commit under review, waits until stackyard reports it Ready, and deletes it when the pull request closes. This page explains that flow, walks through the GitHub Actions example, and covers the trust model. For the field-level details of the objects used here, see [reference](reference.md). For the object model, see [concepts](concepts.md).

stackyard does not build images. Your normal CI must push the image for each commit, tagged `sha-<commit>` by default. stackyard looks that tag up in the registry, pins its digest, and renders the charts at the pinned commits.

## The flow

1. A developer labels a pull request `preview`.
2. The create workflow checks out the pull request's head commit and reads `.github/preview/environment.yaml` from it.
3. The workflow substitutes `${PR}` and `${SHA}` and applies the result with `kubectl apply`.
4. The workflow polls the Environment until its `Ready` condition is `True` at the current `metadata.generation`. Each push changes the commit pin, which bumps the generation, so an old `Ready` never passes for a new push.
5. The workflow writes the workload namespace (`status.namespace`) to the job summary. `status.host` holds the preview host only when previews are enabled and the chart renders an Ingress.
6. Each push repeats steps 2 to 5 for the new head commit.
7. When the pull request is closed, or its `preview` label is removed, the delete workflow deletes the same Environment. stackyard tears down the namespace and its dependencies in the cluster, and the workflow does not wait for that.

If nobody closes the pull request, the Environment's `ttl` deletes it. See [Keeping previews from piling up](#keeping-previews-from-piling-up).

## The GitHub Actions example

The files are in [`examples/github-actions/`](../examples/github-actions/). Copy them into an app repository as described in the [example README](../examples/github-actions/README.md). The example assumes a `shop` System with a `checkout-api` component, as in [`examples/shop/`](../examples/shop/).

### `environment.yaml`

Copy to `.github/preview/environment.yaml` in the app repository.

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: Environment
metadata:
  name: shop-pr-${PR}
  namespace: previews
  annotations:
    stackyard.dev/extend: "${SHA}"
spec:
  systemName: shop
  ttl: 72h
  components:
    checkout-api:
      commit: "${SHA}"
```

- `${PR}` and `${SHA}` are the only placeholders. The workflows run `envsubst '$PR $SHA'` on the file and nothing else.
- `metadata.name` includes `${PR}`, so each pull request gets its own Environment.
- `stackyard.dev/extend` is set to the commit SHA. Changing the value restarts the TTL clock, so every push extends the preview. See [the extend trick](#the-extend-annotation).
- `ttl: 72h` deletes the Environment 72 hours after the last push.
- `components.checkout-api.commit` pins the component this repository builds to the pull request's head. Other components are not listed, so they run their `System` `defaultRef`.
- Add other overrides or `dependencies` here as you need them. The component name must match a component in the `System`; an unknown name fails with `UnknownOverride`. A dependency's `className` must be a `DependencyClass` that exists (see [dependencies](dependencies.md)).

### `preview-create.yml`

Copy to `.github/workflows/preview-create.yml`.

Triggers and guards:

- It runs on `labeled`, `synchronize` and `reopened` events for pull requests.
- The job runs only when the pull request is open, carries the `preview` label, and comes from the same repository (`head.repo.full_name == github.repository`). Fork pull requests never run it.
- A `labeled` event for a label other than `preview` is skipped, so adding an unrelated label does not restart a running create.
- `permissions` is `contents: read` and `pull-requests: read`. The job reads the pull request's state and labels through the API.

Concurrency:

- The job's group is `preview-<PR number>`. A newer push, or a delete for the same pull request, cancels a create that is still waiting.
- `cancel-in-progress` is true only on a run's first attempt. A re-run waits for the running job instead of cancelling it, so re-running an old run cannot cancel the run for the current head.

Steps:

1. **Checkout** the pull request's head commit, so the manifest comes from the commit under review.
2. **Configure cluster access** writes the `STACKYARD_KUBECONFIG` secret to a temporary file and points `KUBECONFIG` at it. Replace this step with your cloud's OIDC login if you do not want a stored credential.
3. **Deploy**:
   - It re-checks the pull request through the API. A queued or re-run event carries the pull request as it was when the event fired, so the step stops if the pull request has since been closed or unlabelled, or if its head is no longer `${SHA}`. Re-running an old run therefore does not roll the preview back to an old commit.
   - It substitutes `${PR}` and `${SHA}`, then applies the manifest.
   - It waits up to 15 minutes, polling every 10 seconds, until `Ready` is `True` and its `observedGeneration` matches `metadata.generation`.
   - It writes the workload namespace to the job summary.

The wait uses this JSONPath query. You can reuse it in another CI system:

```sh
q='{.metadata.generation}/{.status.conditions[?(@.type=="Ready")].observedGeneration}/{.status.conditions[?(@.type=="Ready")].status}'
kubectl get -f environment.yaml -o jsonpath="$q"
```

The output is `generation/observedGeneration/status`. The wait is done when the first two numbers are equal and the status is `True`.

Your normal CI must push `sha-<commit>` before this workflow runs, or the Environment waits. Until the tag exists, `Resolved` is `False/ImageNotFound` and is retried every 30 seconds. After `resolutionTimeout` (15 minutes by default), the reason becomes `ResolutionTimedOut`. The workflow then fails after its 15-minute wait. See [operations](operations.md#conditions) for the reasons.

### `preview-delete.yml`

Copy to `.github/workflows/preview-delete.yml`.

- It runs on `closed` and `unlabeled` events.
- On `closed`, it deletes only if the pull request still has the `preview` label. Removing the label already deleted the Environment, so this avoids a second delete.
- On `unlabeled`, it deletes only when the label removed is `preview`.
- It uses the same concurrency group as the create workflow, so a delete cancels a create that is still waiting. As in the create workflow, a re-run waits instead of cancelling.
- Before deleting, it re-checks the pull request through the API. If the pull request is open and labelled `preview` again, for example when an old `unlabeled` run is re-run after the label was added back, it keeps the preview and exits. `permissions` is `contents: read` and `pull-requests: read` for this check.
- It runs `kubectl delete -f ... --ignore-not-found --wait=false`. If nothing was deleted, for example because the TTL already removed the Environment, it prints a warning instead of failing.

### `ci-rbac.yaml`

Apply this once, then bind the CI identity to it:

```yaml
apiVersion: rbac.authorization.k8s.io/v1
kind: Role
metadata:
  name: stackyard-preview-ci
  namespace: previews
rules:
  - apiGroups: [stackyard.dev]
    resources: [environments]
    verbs: [get, create, patch, delete]
---
apiVersion: rbac.authorization.k8s.io/v1
kind: RoleBinding
metadata:
  name: stackyard-preview-ci
  namespace: previews
roleRef:
  apiGroup: rbac.authorization.k8s.io
  kind: Role
  name: stackyard-preview-ci
subjects:
  - apiGroup: rbac.authorization.k8s.io
    kind: User
    name: github-actions-previews
```

- The identity can manage `Environment` objects in the `previews` namespace and nothing else. It has no access to Systems, Secrets, workloads or other namespaces.
- The `subjects` name is a placeholder. Replace `github-actions-previews` with the user name your cluster authenticates the CI credential as.
- Nothing here grants access to the workload namespaces. The stackyard manager applies the charts, not CI.

### Kubeconfig secret

Create a kubeconfig for the identity in `ci-rbac.yaml`, then store it as the repository secret `STACKYARD_KUBECONFIG`. Its only useful permissions are the ones in the Role. Rotate the credential the same way you would any other CI credential.

Before you copy the example, create the namespace and the System it names. An `Environment` looks up its `System` in its own namespace:

```sh
kubectl create namespace previews
kubectl -n previews apply -f system.yaml
kubectl apply -f examples/github-actions/ci-rbac.yaml
```

`system.yaml` is your own System, with `repo: <owner>/<name>` pointing at your repositories. Don't apply `examples/shop/system.yaml` here: its repo, `stackyard-examples/shop`, exists only on the quickstart's fake GitHub. Your System's component names must match the keys under `components:` in `environment.yaml`.

## Pinning by commit or by pull request

A component can be pinned three ways. Use at most one per component (see the [reference](reference.md#environment)).

| Pin | What it resolves | Use it when |
| --- | --- | --- |
| `commit: <40-hex SHA>` | Exactly that commit. Nothing is looked up on GitHub except the chart at that commit. | CI knows the commit. The preview runs the commit that triggered it. |
| `ref: <branch or tag>` | The commit the branch or tag points to when the Environment is reconciled. | You want a branch to follow without CI. |
| `pullRequest: <number>` | The head commit of the pull request when the Environment is reconciled. | The Environment is not created by CI for that pull request. |

CI should use `commit: ${SHA}`:

- The spec changes on every push, so the generation changes and the wait can tell the new commit's `Ready` from the previous one.
- The Environment stays on the commit that triggered it. A `pullRequest` pin resolves the head only when the Environment is reconciled, and a push does not change the spec. Nothing in the Environment's status would then show that the head moved.
- A `ref` or `pullRequest` pin does not give the wait a commit to check against. The workflow would have to read the head itself.

The `imageDigest` field can accompany any pin. Set it when you need to run an exact image, for example one built earlier. CI normally does not need it.

## The extend annotation

```yaml
metadata:
  annotations:
    stackyard.dev/extend: "${SHA}"
spec:
  ttl: 72h
```

The TTL clock starts at the first reconcile. A change to `spec.ttl` or to `stackyard.dev/extend` restarts it. Because the annotation holds the head SHA, each push restarts the clock, so `ttl: 72h` means 72 hours after the last push. A preview with no pushes expires, even if nobody closes the pull request.

The annotation can hold any string. Use it for anything that changes when you want the clock to restart.

## Keeping previews from piling up

- `ttl` deletes an Environment that is no longer pushed to. Keep it short enough for your cluster's capacity.
- Set `stackyard.dev/pinned: "true"` on an Environment to keep it past its TTL. Remove the annotation to let it expire.
- The cluster-wide limit `maxEnvironments` (400 by default) applies across all namespaces. Later Environments report `Resolved=False/CapacityExceeded`. See [operations](operations.md) for how to watch this.
- `ExpiringSoon` events warn before expiry. See [getting-started](getting-started.md#set-a-ttl-extend-it-or-pin-it).

## Trust model

Only pull requests from the same repository run these workflows, and stackyard refuses fork pull requests as well.

- The workflows check `head.repo.full_name == github.repository`. A fork pull request does not run them, so it never sees `STACKYARD_KUBECONFIG`.
- stackyard itself refuses a fork pull request's head with `Resolved=False/UntrustedNotSupported`, a terminal reason. See [security](security.md) for why.

Two things this does not protect against:

- A same-repository pull request can edit `environment.yaml` in its own head commit. The `Role` is per namespace, not per Environment name, so the edit can point the preview at another pull request's Environment in `previews`. Only people who can already push to the repository can do this. Treat it as trusting repository writers, nothing more.
- Anyone who can write to the repository can change the workflows and read the secret. Protect the secret the same way you protect the repository's other credentials.

## Adapting to another CI system

Nothing in the flow depends on GitHub Actions. The whole interface is:

1. Render the Environment manifest with the pull request number and head SHA.
2. `kubectl apply -f` it.
3. Wait for `metadata.generation` to equal `status.conditions[type=Ready].observedGeneration` and for its status to be `True`. The wait query above works for this.
4. On close, `kubectl delete -f` it.

Your CI needs a kubeconfig or cloud login that can manage `Environment` objects in the namespace you chose, and nothing else. Use the same `ci-rbac.yaml` for any system, and point your identity at the `Role` in it. For other template engines, the placeholders are just `PR` and `SHA`.

## Related pages

- [Getting started](getting-started.md) for a first Environment without CI.
- [Writing charts](writing-charts.md) for what the charts in your repository may render.
- [Preview ingress](preview-ingress.md) for preview hosts.
- [Operations](operations.md) for conditions, events and troubleshooting.
