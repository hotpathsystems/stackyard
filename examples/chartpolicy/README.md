# ChartPolicy presets

Ready-to-apply ChartPolicies for common custom resources. Each file holds the
ceiling ClusterRole (the most the apply identity may write: get, create, patch,
delete on that one resource) and the ChartPolicy whose CEL rules fence the kind.
The rules are the fence: stackyard knows nothing else about the kind.

| File | Kind | What the rules fence |
| --- | --- | --- |
| `external-secret.yaml` | `external-secrets.io/v1/ExternalSecret` | one ClusterSecretStore; keys under `pr-envs/<system>/`; no `sourceRef`, `find` or `templateFrom`; target is its own Secret (`creationPolicy` Owner or unset, `target.name` unset or its own name); Ready condition |
| `traefik-ingressroute.yaml` | `traefik.io/v1alpha1/IngressRoute` | match is exactly ``Host(`<previewHost>`)`` plus an optional `PathPrefix`; same-namespace services, middlewares and serversTransports; `websecure` only; no `tls` overrides |
| `agones-fleet.yaml` | `agones.dev/v1/Fleet` | `portPolicy: None`; at most 10 replicas; no host namespaces, hostPath or hostPort; images pinned by digest; no privileged containers |

## Edit before applying

- `selector.namespaces`: `[team-a]` is a placeholder for your System namespaces.
- ExternalSecret: the store name `pr-envs` and the key prefix `'pr-envs/' + system + '/'`.
- IngressRoute: the entrypoint `websecure`. It needs preview Ingress on.
- Fleet: the replica cap. `portPolicy: None` needs Agones 1.60 or later, or the
  `PortPolicyNone` feature gate on older releases.

Then `kubectl apply -f <file>`.
