# Preview hosts and Ingress

**Audience:** cluster administrators who turn on preview hosts for a cluster, and application teams whose charts render an Ingress so that each environment is reachable at its own URL.

By default an environment has no URL. With preview Ingress on, each environment gets one host, and a chart may route that host to its own Services.

## What a preview host is

Each environment gets the host:

```text
<16 hex characters>.<preview domain>
```

The 16 characters are the first 16 hex digits of the SHA-256 of the workload namespace name, so the host is stable for as long as the Environment exists. Deleting the Environment and creating it again gives a new host. The host is written to `status.host`, and it appears in the `Host` column of `kubectl get environment`.

stackyard sets `status.host` only when an Ingress from the chart is applied. It also labels the workload namespace with `stackyard.dev/preview-label`, which holds the same 16 characters.

The hash keeps team and environment names out of DNS. The host is still public once the wildcard record exists, so protect the app behind it as you would any public endpoint.

## Enabling preview hosts

Preview hosts need three things at the cluster level, and then the manager needs to know about them.

1. **DNS.** Point a wildcard record, `*.<preview domain>`, at your ingress controller.
2. **TLS.** Serve a certificate that covers the preview hosts from the ingress controller. A wildcard certificate for `*.<preview domain>` covers every environment. stackyard does not issue certificates.
3. **Manager settings.** Set these Helm values:

```yaml
preview:
  domain: preview.example.com
  ingressClass: nginx
  controllerNamespace: ingress-nginx
  controllerPodLabels:
    app.kubernetes.io/name: ingress-nginx
  ingressAnnotations: []
  subdomains: false
  prefixes: false
```

| Value | Meaning |
| --- | --- |
| `preview.domain` | The domain the preview hosts sit under. Empty turns preview off. |
| `preview.ingressClass` | The ingress class that every preview Ingress must name. Required when `domain` is set. |
| `preview.controllerNamespace` | The namespace where the ingress controller's pods run. Required when `domain` is set. |
| `preview.controllerPodLabels` | Labels that select the ingress controller's pods. At least one is required when `domain` is set. |
| `preview.ingressAnnotations` | The annotation keys an environment's Ingress may carry. See [Annotations](#annotations). |
| `preview.ingressAnnotationValues` | Annotation keys an Ingress may carry only with exact values. See [Pinned annotation values](#pinned-annotation-values). |
| `preview.subdomains` | Allow one extra DNS label in front of the host. See [Subdomains](#subdomains). |
| `preview.prefixes` | Allow `<prefix>-` in front of the host's first label. See [Prefixes](#prefixes). |

The manager refuses to start when `domain` is set without the class, the controller namespace and at least one controller pod label.

### Why the controller namespace and pod labels are needed

Each environment's namespace has a default-deny ingress policy. The `allow-ingress-controller` policy admits traffic only from the ingress controller's pods. A NetworkPolicy identifies pods by namespace and labels, so stackyard needs both to build it. The policy uses a single peer that matches both, so other pods in the controller's namespace get nothing. With preview off, the policy allows no ingress at all.

## Annotations

An Ingress may carry only the annotation keys listed in `preview.ingressAnnotations`. The list is exact: each entry is a full key, such as `nginx.ingress.kubernetes.io/proxy-body-size`. Any other annotation fails the render.

The manager also refuses some keys at startup, because they could take a preview Ingress off its host or inject proxy configuration. The manager fails to start if the list contains:

- any key containing `snippet`;
- `kubernetes.io/ingress.class`;
- a `traefik.*` key whose name contains `router`;
- any key whose name starts with `mirror`;
- `server-alias`, `auth-url`, `auth-tls-secret`, `proxy-ssl-secret` or `use-regex`.

The chart applies the same refusal when it renders, so `helm template` fails on such a key before the manager can crash-loop.

The allowlist is the real control. The refusal list only catches obvious mistakes.

## Pinned annotation values

Some keys are refused bare but are safe with a value you have approved, such as a Traefik middleware chain. `preview.ingressAnnotationValues` maps a key to the exact values an Ingress may carry for it:

```yaml
preview:
  ingressAnnotationValues:
    traefik.ingress.kubernetes.io/router.middlewares:
      - ns-cors@kubernetescrd,ns-strip-service-prefix@kubernetescrd
      - ns-cors@kubernetescrd,ns-strip-v1-other@kubernetescrd
```

- The Ingress's value must equal one of the listed values, after trimming leading and trailing whitespace from the Ingress's value (a YAML block scalar ends in a newline). Inner whitespace and case must match exactly. The render check and the admission policy apply the same rule.
- A pinned key may be one the startup check refuses bare. A bare dangerous key in `preview.ingressAnnotations` is still refused.
- A key may be in only one of `ingressAnnotations` and `ingressAnnotationValues`. Listing it in both is refused (by the chart at render time, and by the manager at startup).
- Pin keys must still be valid annotation keys (an optional DNS-name prefix and `/`, then a name of at most 63 characters, never containing `=`). Values may contain commas. They must be non-empty, on one line, and have no leading or trailing whitespace, including Unicode whitespace such as U+00A0. Each list needs at least one value, and the setting needs `preview.domain`. The chart rejects bad keys, empty lists and whitespace-padded values at render time, so a mistake fails `helm template` rather than the manager at startup.
- The manager receives the pins as `--preview-ingress-annotation-values` and the policy as `ingressAnnotationValues` in the `stackyard-preview` ConfigMap, both as newline-separated `key=value` lines.

## The Ingress fence

A preview Ingress must pass the same fence at two points: when stackyard renders the chart, and when the Kubernetes API server admits the object. The fence:

- `spec.ingressClassName` equals `preview.ingressClass`;
- `spec.defaultBackend` is not set, because it would catch every host;
- every rule's `host` equals the environment's preview host, or, with subdomains, one DNS label in front of it, or, with prefixes, a prefix and a hyphen in front of its first label;
- every rule's backends are Services, not other resource types;
- every path uses `pathType` `Prefix` or `Exact`;
- every path matches `^/[A-Za-z0-9._~/%-]*$`, so no regex, quoting or controller syntax reaches the ingress controller;
- every `tls` host is within the same fence;
- every annotation key is on the allowlist or carries a pinned value.

The admission policy, `stackyard-preview-ingress`, applies the fence to any user, not just the manager. With no preview domain, it refuses every Ingress in a stackyard namespace. It does not judge updates that change neither the spec nor the annotations, so labels, finalizer removal and deletion still go through.

## Using a preview host in a chart

Guard the Ingress on `.Values.stackyard.host`, and set the class from `.Values.stackyard.ingressClass`:

```yaml
{{- if .Values.stackyard.host }}
apiVersion: networking.k8s.io/v1
kind: Ingress
metadata:
  name: frontend
spec:
  ingressClassName: {{ .Values.stackyard.ingressClass | quote }}
  rules:
    - host: {{ .Values.stackyard.host | quote }}
      http:
        paths:
          - path: /
            pathType: Prefix
            backend:
              service:
                name: frontend
                port: {name: http}
{{- end }}
```

The chart needs no `tls` block for the wildcard certificate the controller serves. If your controller needs one, its hosts must be the preview host, as the fence requires.

Each environment may have up to five Ingresses by default. The platform admin can change the `count/ingresses.networking.k8s.io` quota with `envQuota.ingresses`, for example for apps that create one Ingress per game server or per replica at runtime.

## Subdomains

Some apps need a host per tenant or per instance, created at runtime by a controller in the environment's namespace. With `preview.subdomains: true`, an Ingress host may also be one DNS label in front of the preview host:

```text
<label>.<16 hex characters>.<preview domain>
```

The label must be a single RFC 1123 DNS label: lowercase letters, digits and hyphens, starting and ending with a letter or digit, 63 characters at most, no dots. Hosts with two or more labels in front, wildcards, and hosts that merely end in the domain without a dot are still refused.

This cannot reach another environment's host. A preview label never contains a dot, so a subdomain of environment A's host has two labels in front of the domain, while environment B's host has one. The two can never be equal. The admission policy enforces the same rule as the chart render.

Turn it on with:

```yaml
preview:
  subdomains: true
```

### TLS for subdomains

Each subdomain needs a certificate the ingress controller can serve. Either:

- a wildcard certificate for `*.<16 hex characters>.<preview domain>`, one per environment; or
- a certificate per host, for example from cert-manager through an annotation on the allowlist.

A wildcard certificate for `*.<preview domain>` does not cover `<label>.<preview host>`. Issuing these certificates is the cluster operator's job. stackyard fences the hosts and does not manage certificates.

### Cookies

All of an environment's hosts share the cookie scope of its preview host. A cookie set with `Domain=<preview host>` is sent to every `<label>.<preview host>` in that environment, and any of those hosts can set cookies for the others. Environments remain isolated from each other. As before, any preview host can set a cookie for the parent preview domain, and every environment receives that cookie, unless the domain is on the Public Suffix List.

### Ingresses created at runtime

Stackyard applies only the Ingresses in the chart. stackyard does not manage an Ingress a workload creates at runtime, so it is not re-rendered when preview settings change. Its owner must delete it. Until it is deleted, the admission policy refuses changes to its spec and annotations. Updates that change only labels, remove a finalizer, or delete it still go through. That is why an ingress-controller finalizer cannot stall teardown.

## Prefixes

A wildcard certificate for `*.<preview domain>` covers one label only, so [subdomain hosts](#tls-for-subdomains) need a certificate each. With `preview.prefixes: true`, an Ingress host may instead join a prefix to the preview label with a hyphen:

```text
<prefix>-<16 hex characters>.<preview domain>
```

The whole first label, `<prefix>-<16 hex characters>`, must be a single RFC 1123 DNS label: lowercase letters, digits and hyphens, starting and ending with a letter or digit, 63 characters at most. The prefix cannot be empty and cannot contain a dot. The host must end in this environment's own preview label, so `x-<another label>.<preview domain>` and `x-<label>.evil.example.com` are refused. The same rule applies to `spec.tls` hosts, in the chart render and in the admission policy.

Because these hosts have one label in front of the preview domain, the `*.<preview domain>` wildcard certificate covers them. This suits an Ingress that a workload creates at runtime, for example one per game server or pod. With preview on, a component can pass the preview host to the workload with `${stackyard.host}` in its `values` (see [Writing charts](writing-charts.md)), for example `HOST_SUFFIX: ${stackyard.host}`, and the workload builds `<prefix>-${HOST_SUFFIX}`.

Prefixes and subdomains are independent. Either, both or neither can be on. Turn it on with:

```yaml
preview:
  prefixes: true
```

Turning `prefixes` on or off re-renders the chart's Ingresses, as for subdomains. An Ingress a workload created at runtime stays under the policy until its owner deletes it (see [Ingresses created at runtime](#ingresses-created-at-runtime)).

## Changing preview settings

Changing `preview.domain`, `preview.ingressClass`, `preview.ingressAnnotations`, `preview.ingressAnnotationValues`, `preview.subdomains` or `preview.prefixes` changes the fingerprint of the settings each environment was rendered against. For each affected environment:

1. stackyard deletes the Ingresses the chart rendered, and emits a Normal event `PreviewHostChanged`.
2. It re-renders the chart with the new settings, and applies the Ingresses again.
3. `status.host` updates to the new host, or is cleared when preview is off.

Turning preview off leaves the environment's Ingresses deleted, and the namespace's network policy stops admitting controller traffic.

Turning `subdomains` or `prefixes` on or off changes the fingerprint, so environments are re-rendered in the same way. Upgrading the manager without changing these settings does not re-render environments.
