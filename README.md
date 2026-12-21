<p align="center"><img src="docs/assets/banner.svg" alt="stackyard: isolated, short-lived environments for multi-repo systems on Kubernetes" width="100%"></p>

# stackyard

stackyard gives every branch or pull request its own preview environment. An **Environment** is a namespace holding the app's Helm charts, rendered at exact git commits, with images pinned by digest and any dependencies such as a PostgreSQL database provisioned for it. Environments expire on a TTL and are torn down completely, dependencies included. You drive it with plain `kubectl`.

**Status: v0.1, alpha.** The API (`stackyard.dev/v1alpha1`) may change incompatibly between releases, and there are no conversion webhooks before v1beta1. Read [docs/security.md](docs/security.md) before you point stackyard at a shared cluster.

```yaml
apiVersion: stackyard.dev/v1alpha1
kind: System
metadata: {name: shop}
spec:
  components:
    - name: checkout-api
      repo: acme/checkout          # GitHub owner/name
      chartPath: deploy/chart
      image: ghcr.io/acme/checkout
      defaultRef: main
---
apiVersion: stackyard.dev/v1alpha1
kind: Environment
metadata: {name: alice-checkout}
spec:
  systemName: shop
  ttl: 72h
  components:
    checkout-api:
      pullRequest: 123             # or commit: <40 hex>, or ref: my-branch
```

A System describes one product: its components, each a chart in a git repo plus an image. An Environment is one running instance of it, pinned to a commit per component. The [concepts](docs/concepts.md) page explains the five kinds and who owns each.

## Install

```sh
kubectl create ns stackyard-system
kubectl label ns stackyard-system pod-security.kubernetes.io/enforce=restricted
helm install stackyard oci://ghcr.io/hotpathsystems/charts/stackyard --version 0.1.0 -n stackyard-system
```

Kubernetes 1.32 or newer and Helm 3.8 or newer are required. [docs/install.md](docs/install.md) covers requirements, configuration, upgrade and uninstall.

## Quickstart

Needs Docker, [kind](https://kind.sigs.k8s.io), kubectl and Helm. From a checkout:

```sh
hack/quickstart.sh
```

It creates a kind cluster, builds the manager image, installs the chart with a fake GitHub that serves the examples, and brings up the `shop` example in the `shop-demo` namespace. [docs/getting-started.md](docs/getting-started.md) walks through what it creates and how to use it.

## Documentation

Start with [Getting started](docs/getting-started.md) if you want to try it, or [Concepts](docs/concepts.md) if you want the model first.

- [docs/getting-started.md](docs/getting-started.md): run the quickstart, watch an Environment come up, change a pin, tear it down, and move to real GitHub repos.
- [docs/concepts.md](docs/concepts.md): the five kinds, how refs resolve to commits and digests, the namespace model, the lifecycle and the trust model.
- [docs/install.md](docs/install.md): install, configuration by topic, upgrade, uninstall and verifying release signatures.
- [docs/writing-charts.md](docs/writing-charts.md): for app teams. The values stackyard injects, what a chart may render, and what gets refused.
- [docs/dependencies.md](docs/dependencies.md): DependencyClass and the three providers: CloudNativePG, direct PostgreSQL, and external secrets.
- [docs/chart-policy.md](docs/chart-policy.md): for platform admins. Granting RBAC and custom resources to charts, ceilings, presets and revocation.
- [docs/preview-ingress.md](docs/preview-ingress.md): preview hosts, the Ingress fence, subdomains and prefixes.
- [docs/ci.md](docs/ci.md): creating and deleting previews from CI, with a GitHub Actions example.
- [docs/operations.md](docs/operations.md): conditions and reasons, events, metrics, alerts, troubleshooting and high availability.
- [docs/reference.md](docs/reference.md): the CRD field reference, annotations, labels, and how Helm values map to manager flags.
- [docs/security.md](docs/security.md): threat model, controls and known limitations.
- [SECURITY.md](SECURITY.md): how to report a vulnerability.
- [CONTRIBUTING.md](CONTRIBUTING.md): development setup, tasks, conventions, code layout and tests.
- [examples/](examples): the example Systems used by the quickstart and stackyard's tests.

## License

Apache License 2.0. See [LICENSE](LICENSE).
