# Security policy

**Audience:** anyone who has found a possible security problem in stackyard.

## Supported versions

stackyard is alpha. Only the latest release is supported, and security fixes are made in the latest release.

## Reporting a vulnerability

Report vulnerabilities privately with GitHub private vulnerability reporting on [hotpathsystems/stackyard](https://github.com/hotpathsystems/stackyard):

1. Open the repository's **Security** tab.
2. Choose **Report a vulnerability**.
3. Describe the problem and submit the report.

Please do not open a public issue, pull request or discussion for a suspected vulnerability.

### What to include

- The stackyard version: the chart version, or the image digest you run.
- The Kubernetes version and the CNI, if the problem depends on them.
- The steps to reproduce, or a minimal manifest that shows the problem. Remove any real secrets, hostnames and tokens first.
- What an attacker could do, and who would need to be able to create or change what to do it.

### Response

We read every report. We aim to acknowledge reports and to keep you informed while we investigate, but we cannot promise fixed response or fix times while stackyard is alpha.

## Threat model

The threat model, the controls stackyard enforces and the known limitations are in [docs/security.md](docs/security.md).
