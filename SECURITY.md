# Security Policy

## Supported Versions

Security updates are provided for the latest `1.x` release and the `main` branch.

| Version | Supported |
|---|---|
| `1.x` / `main` | Yes |
| `< 1.0` | No |

## Reporting a Vulnerability

Please **do not** open a public GitHub issue for security vulnerabilities.

Instead, report vulnerabilities confidentially using GitHub Private Vulnerability Reporting:

- **[Report a security vulnerability](https://github.com/antonatosn/rasp-sms-agent/security/advisories/new)**

Please include:
- A clear description of the vulnerability and its potential impact
- Steps to reproduce or a minimal proof of concept
- Affected version(s) and environment details (OS, Go version, modem type if relevant)

You can expect an acknowledgment within 72 hours and updates as a fix is prepared and released.

## Verifying Release Artifacts

Every tagged release publishes `SHA256SUMS.txt`, an SPDX Software Bill of Materials (`.spdx.json`), and signed GitHub SLSA Build Provenance attestations.

Verify a downloaded binary before deploying:

```bash
# 1. Verify SHA-256 checksum
sha256sum --ignore-missing -c SHA256SUMS.txt

# 2. Verify SLSA build provenance attestation (requires GitHub CLI)
gh attestation verify rasp-sms-agent-linux-arm64 -R antonatosn/rasp-sms-agent
```
