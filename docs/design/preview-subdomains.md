# Preview subdomains

Status: implemented, opt-in (`preview.subdomains`, default `false`). It extends the preview Ingress fence of `docs/design/v0.1.md` and `docs/security.md`.

## Problem

An environment may claim exactly one Ingress host, `<stackyard.dev/preview-label>.<preview.domain>`. Some apps need one host per instance, created at runtime by a controller inside the environment namespace: for example one Ingress per Agones GameServer, `<gameserver>.<preview host>`. The admission policy refuses those today, and nothing in the chart could render them ahead of time.

## Change

With `preview.subdomains: true`, a rule host or TLS host is also allowed if it is `<label>.<preview host>`, where `<label>` is exactly one RFC 1123 DNS label (`^[a-z0-9]([-a-z0-9]{0,61}[a-z0-9])?$`): no dot, no `*`, no uppercase, not empty, at most 63 characters. Nothing else changes: ingress class, annotation allowlist, path rules, default backend and the namespace-label checks are the same.

It is enforced in both places the fence lives:

- render validation, `PreviewInput.allows` in `internal/render/validate.go` (`validation.IsDNS1123Label` on what is left after cutting `.<preview host>`);
- the `stackyard-preview-ingress` admission policy, `config/policy/preview-ingress-vap.yaml` (`endsWith('.' + host)` plus the same regex on the prefix). This is the part that matters for runtime-created Ingresses.

Wiring: Helm value `preview.subdomains` sets the manager flag `--preview-subdomains` and the `subdomains: "true"` key of the `stackyard-preview` ConfigMap. Both are emitted only when on, and any ConfigMap value other than `"true"` is off. The manager refuses `--preview-subdomains` without `--preview-domain`.

## Why one label cannot reach another environment

Preview labels never contain a dot. `apply.PreviewLabel` (`internal/apply/namespace.go`) is the first 16 hex characters of sha256(namespace), and the admission policy's `variables.label` validation (`config/policy/preview-ingress-vap.yaml`) refuses any namespace whose `stackyard.dev/preview-label` does not match `^[0-9a-f]{16}$`. So environment B's host `<labelB>.<domain>` has one label more than the domain, while anything environment A may claim under subdomains, `<x>.<labelA>.<domain>`, has two. They can never be equal, and A's subdomains can only collide with B's if the two 64-bit labels do. A host with more than one label in front (`a.b.<host>`), a wildcard, or a suffix without the dot (`evil<host>`) stays refused.

## Lifecycle

Turning subdomains on or off changes the preview fingerprint (`status.appliedPreview`), so the manager deletes and re-renders chart Ingresses as for any other preview setting change. With subdomains off the fingerprint is the same as before this setting existed, so upgrading does not re-render environments. Turning subdomains off leaves Ingresses that a workload created at runtime in place. Only chart-rendered Ingresses are re-rendered. The manager does not own the runtime ones, so the workload's owner must delete them. Until then the admission policy refuses any change to their spec or annotations. It still allows UPDATEs that change neither, through the policy's `matchConditions`: labels, finalizer removal, deletion. So a controller finalizer (GKE Ingress sets one) cannot stall namespace or environment teardown. The same applies when the domain or class changes.

## Cookies

Every per-instance host is a subdomain of the environment's preview host, so they all share its cookie scope. A cookie set with `Domain=<preview host>` reaches every `<label>.<preview host>` in that environment, and any of those hosts can set one for the others. Isolation between environments does not change. As before, any preview host can set a cookie for the parent preview domain, which every environment's hosts receive, unless that domain is on the Public Suffix List.

## TLS

The ingress controller needs a certificate for each subdomain host: a wildcard `*.<preview host>` per environment, or a per-host certificate (for example cert-manager through an allowlisted annotation). That is the operator's concern; stackyard only fences the hosts. A cluster-wide `*.<domain>` wildcard does not cover `<label>.<preview host>`.

## Out of scope

More than one extra label, wildcard hosts, and the same widening for custom kinds (an `IngressRoute` preset's CEL rules see `previewHost` and decide for themselves).
