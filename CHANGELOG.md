# Changelog

## Unreleased

- Add the opt-in `preview.prefixes` setting (manager flag `--preview-prefixes`). An Ingress host, and a `spec.tls` host, may also be `<prefix>-<preview label>.<domain>`, so a `*.<domain>` wildcard certificate covers it. It is independent of `preview.subdomains`.
- Add the `${stackyard.host}` placeholder for a component's `values` strings. It is the environment's preview host, or an empty string when preview Ingress is off.
