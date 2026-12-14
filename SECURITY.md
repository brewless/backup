# Security

## Reporting a vulnerability

Please report security problems privately, not in a public issue:

- GitHub: **Security → Report a vulnerability** on this repository (a private advisory).

Say what you found, how to reproduce it, and what an attacker could do with it. We answer within three working days, keep you informed, and credit you in the advisory unless you prefer not.

## Supported versions

The latest minor release gets security fixes. Brewless pins the runner image by digest and rolls out fixed versions to every customer's job definitions.

## What the runner promises

- Backup data is encrypted by restic (AES-256-CTR + Poly1305) inside the customer's account, before it leaves the job. Brewless never receives backup data, object keys, variable values or keys. Reports hold names, sizes, times, counts and restic ids only.
- The runner key lives in the customer's Secret Manager. Brewless creates the job definition and could therefore technically read it. We say so plainly and do not call this "zero-knowledge". The recovery key is handed over once, encrypted to a key pair the customer's browser or CLI made (HPKE with the hybrid KEM X25519 + ML-KEM-768, or RSA-OAEP-256 for older clients), and is never stored by Brewless.
- Logs pass a scrubber; tests feed known secrets through every output path (threat model T-K1).
- The image runs as root, as the FUSE probe in a Scaleway Serverless Job did; the bucket adapter's FUSE mount (`rclone mount`) also needs `CAP_SYS_ADMIN`. The job is the only process in its container, never runs customer code, and has only the rights of its own identity (runner, prune or restore) in the customer's account; root in the container adds nothing to those.
- Supply chain: images and binaries are built in public CI, signed with cosign keyless, published with an SBOM (syft) and SLSA provenance, and scanned with grype (the release fails on a Critical finding). restic and rclone are checked against their projects' signed checksums and a pinned SHA-256.

The full threat model is [contract/threat-model.md](contract/threat-model.md).

## Verifying a release

```sh
cosign verify ghcr.io/brewless/brewless-backup:<version> \
  --certificate-identity-regexp '^https://github.com/brewless/backup/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com

cosign verify-blob SHA256SUMS --bundle SHA256SUMS.sigstore.json \
  --certificate-identity-regexp '^https://github.com/brewless/backup/\.github/workflows/release\.yml@refs/tags/v' \
  --certificate-oidc-issuer https://token.actions.githubusercontent.com
sha256sum -c SHA256SUMS --ignore-missing
```
