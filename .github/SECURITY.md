# Security Policy

## Supported versions

Security fixes go into the latest release only. Please upgrade to it before reporting a problem, if you can.

## Verifying images

Each release image is signed with cosign and carries a signed SLSA build provenance attestation, both issued keyless to the publish workflow of this repository. Images up to `v9.3.3` are not signed. Replace `<version>` with the tag you run:

```sh
cosign verify docker.io/fayrus/registrator:<version> \
  --certificate-identity https://github.com/fayrus/registrator/.github/workflows/publish.yml@refs/heads/main \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

gh attestation verify oci://docker.io/fayrus/registrator:<version> \
  --repo fayrus/registrator \
  --signer-workflow fayrus/registrator/.github/workflows/publish.yml
```

## Reporting a vulnerability

Please do not report vulnerabilities in public issues or pull requests.

Report them privately through [GitHub](https://github.com/fayrus/registrator/security/advisories/new), or by email to info@fayr.us if you cannot use GitHub.

Please include:

- The Registrator version, the registry backend, and how it is deployed.
- What an attacker could do, and what they would need to do it.
- The steps to reproduce the problem, with your configuration sanitized.

Never send real secret values, tokens, or credentials, even in a private report. Replace them with placeholders.

We will review your report and keep you informed as we work on it. We do not offer a guaranteed response time or a bug bounty. Please give us time to release a fix before you share details publicly.
